package spannerfront

// SPANNER_SYS.DISTRIBUTION_PERCENTILE(distribution, n FLOAT64), "which
// returns the estimated nth percentile", and SPANNER_SYS.DISTRIBUTION_AGG,
// "an aggregate function that merges multiple distribution values across
// rows into a single distribution of the same type" (#2388; query-
// statistics, re-read 2026-12-02). The engine has neither, so the front
// writes each call as the expression that computes it, on the
// distribution's STRUCT (GoogleSQL) or its JSON string (either dialect).
//
// The percentile is the value at rank n/100 of the count, interpolated
// linearly in the bucket that holds it (the underflow bucket from 0 to the
// scale; the overflow bucket at its lower bound), as Cloud Monitoring
// estimates a distribution's percentiles. UNVERIFIED (docs re-read
// 2026-12-02 <https://docs.cloud.google.com/monitoring/charts/charting-distribution-metrics>):
// Google gives no formula for SPANNER_SYS.DISTRIBUTION_PERCENTILE.
//
// GoogleSQL takes either type. The front cannot see an argument's type, so
// it takes an argument that names a _JSON_STRING column or is a string
// literal as a JSON string, and any other as a STRUCT; when the engine
// refuses the query for that guess, it tries the other once
// (distributionRetry).

import (
	"fmt"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// bucketIndexes is "0, 1, ..., distBuckets+1".
func bucketIndexes() string {
	parts := make([]string, distBuckets+2)
	for i := range parts {
		parts[i] = fmt.Sprint(i)
	}
	return strings.Join(parts, ", ")
}

// distCall is one call in a query: its function and arguments' text.
type distCall struct {
	fn         string // distribution_percentile or distribution_agg
	start, end int    // the call's span in the query, "SPANNER_SYS" to ")"
	args       []string
}

// findDistCalls are the calls in sql, outermost first.
func findDistCalls(sql string, pg bool) []distCall {
	toks, err := lexSQL(sql, pg)
	if err != nil {
		return nil
	}
	var out []distCall
	for i := 0; i+3 < len(toks); i++ {
		if toks[i].kind != tkIdent || !strings.EqualFold(toks[i].text, "spanner_sys") || toks[i+1].text != "." || toks[i+1].kind != tkPunct {
			continue
		}
		fn := strings.ToLower(toks[i+2].text)
		if (fn != "distribution_percentile" && fn != "distribution_agg") || toks[i+3].kind != tkPunct || toks[i+3].text != "(" {
			continue
		}
		depth, argStart := 0, toks[i+3].end
		var args []string
		j := i + 3
		for ; j < len(toks); j++ {
			t := toks[j]
			if t.kind != tkPunct {
				continue
			}
			switch t.text {
			case "(", "[":
				depth++
			case ")", "]":
				depth--
			case ",":
				if depth == 1 {
					args = append(args, strings.TrimSpace(sql[argStart:t.start]))
					argStart = t.end
				}
			}
			if depth == 0 {
				args = append(args, strings.TrimSpace(sql[argStart:t.start]))
				break
			}
		}
		if j >= len(toks) {
			return out
		}
		out = append(out, distCall{fn: fn, start: toks[i].start, end: toks[j].end, args: args})
		i = j
	}
	return out
}

// jsonArg says whether a GoogleSQL argument is taken as a JSON string.
func jsonArg(arg string) bool {
	l := strings.ToLower(arg)
	return strings.Contains(l, "json_string") || strings.HasPrefix(l, "'") || strings.HasPrefix(l, `"`)
}

// distributionFunctions is sql with every SPANNER_SYS distribution call
// written as its expression; flip takes each GoogleSQL argument as the
// other type than jsonArg guesses.
func distributionFunctions(sql string, pg bool) (string, bool, error) {
	return distributionFunctionsFlip(sql, pg, false)
}

func distributionFunctionsFlip(sql string, pg, flip bool) (string, bool, error) {
	calls := findDistCalls(sql, pg)
	if len(calls) == 0 {
		return sql, false, nil
	}
	var b strings.Builder
	last := 0
	for _, c := range calls {
		// The percentile of an aggregate is not written in place: the
		// engine takes no aggregate inside the subquery that computes it.
		// Google's examples aggregate in a subquery and take the
		// percentile outside, which is answered.
		if c.fn == "distribution_percentile" && len(c.args) > 0 {
			for _, in := range findDistCalls(c.args[0], pg) {
				if in.fn == "distribution_agg" {
					return "", false, status.Error(codes.Unimplemented, "SPANNER_SYS.DISTRIBUTION_PERCENTILE of SPANNER_SYS.DISTRIBUTION_AGG in the same SELECT is not supported locally; aggregate in a subquery and take the percentile of its column, as Google's examples do")
				}
			}
		}
		// an argument may hold a call of its own
		for i, a := range c.args {
			if inner, ok, err := distributionFunctionsFlip(a, pg, flip); err != nil {
				return "", false, err
			} else if ok {
				c.args[i] = inner
			}
		}
		var expr string
		switch {
		case c.fn == "distribution_percentile" && len(c.args) != 2:
			return "", false, errDistArgs("DISTRIBUTION_PERCENTILE", 2, len(c.args))
		case c.fn == "distribution_agg" && len(c.args) != 1:
			return "", false, errDistArgs("DISTRIBUTION_AGG", 1, len(c.args))
		case pg && c.fn == "distribution_percentile":
			expr = pgPercentile(c.args[0], c.args[1])
		case pg:
			expr = jsonAgg(c.args[0], true)
		default:
			asJSON := jsonArg(c.args[0]) != flip
			if c.fn == "distribution_percentile" {
				d := "(" + c.args[0] + ")"
				if asJSON {
					d = structOfJSON(c.args[0])
				}
				expr = percentile(d, c.args[1])
			} else if asJSON {
				expr = jsonAgg(c.args[0], false)
			} else {
				expr = structAgg(c.args[0])
			}
		}
		b.WriteString(sql[last:c.start])
		b.WriteString(expr)
		last = c.end
	}
	b.WriteString(sql[last:])
	return b.String(), true, nil
}

// percentile is GoogleSQL's percentile of the STRUCT d.
func percentile(d, n string) string {
	return "(SELECT (SELECT CASE WHEN _cb_i = 0 THEN _cb_d.SCALE * _cb_f" +
		" WHEN _cb_i > _cb_d.NUM_FINITE_BUCKETS THEN _cb_d.SCALE * POW(_cb_d.GROWTH_FACTOR, _cb_d.NUM_FINITE_BUCKETS)" +
		" ELSE _cb_d.SCALE * POW(_cb_d.GROWTH_FACTOR, _cb_i - 1) + (_cb_d.SCALE * POW(_cb_d.GROWTH_FACTOR, _cb_i) - _cb_d.SCALE * POW(_cb_d.GROWTH_FACTOR, _cb_i - 1)) * _cb_f END" +
		" FROM (SELECT _cb_i, IFNULL(SAFE_DIVIDE(_cb_r - (_cb_cum - _cb_c), _cb_c), 0) AS _cb_f FROM (SELECT _cb_i, _cb_c," +
		" (SELECT SUM(_cb_c2) FROM UNNEST(_cb_d.BUCKET_COUNTS) AS _cb_c2 WITH OFFSET AS _cb_j WHERE _cb_j <= _cb_i) AS _cb_cum" +
		" FROM UNNEST(_cb_d.BUCKET_COUNTS) AS _cb_c WITH OFFSET AS _cb_i) WHERE _cb_c > 0 AND _cb_cum >= _cb_r ORDER BY _cb_i LIMIT 1))" +
		" FROM (SELECT _cb_d, GREATEST(LEAST(_cb_n, 100), 0) / 100 * _cb_d.COUNT AS _cb_r FROM (SELECT " + d + " AS _cb_d, CAST((" + n + ") AS FLOAT64) AS _cb_n))" +
		" WHERE _cb_d IS NOT NULL AND _cb_d.COUNT > 0)"
}

// structOfJSON is GoogleSQL's STRUCT of a distribution's JSON string.
func structOfJSON(j string) string {
	return "(SELECT AS STRUCT CAST(JSON_VALUE(_cb_j, '$.COUNT') AS INT64) AS COUNT, CAST(JSON_VALUE(_cb_j, '$.MEAN') AS FLOAT64) AS MEAN," +
		" CAST(JSON_VALUE(_cb_j, '$.SUM_OF_SQUARED_DEVIATION') AS FLOAT64) AS SUM_OF_SQUARED_DEVIATION," +
		" CAST(JSON_VALUE(_cb_j, '$.NUM_FINITE_BUCKETS') AS INT64) AS NUM_FINITE_BUCKETS, CAST(JSON_VALUE(_cb_j, '$.GROWTH_FACTOR') AS FLOAT64) AS GROWTH_FACTOR," +
		" CAST(JSON_VALUE(_cb_j, '$.SCALE') AS FLOAT64) AS SCALE," +
		" ARRAY(SELECT CAST(_cb_x AS INT64) FROM UNNEST(JSON_VALUE_ARRAY(_cb_j, '$.BUCKET_COUNTS')) AS _cb_x WITH OFFSET AS _cb_o ORDER BY _cb_o) AS BUCKET_COUNTS" +
		" FROM (SELECT CAST((" + j + ") AS STRING) AS _cb_j) WHERE _cb_j IS NOT NULL)"
}

// pgPercentile is PostgreSQL's percentile of a JSON string.
func pgPercentile(j, n string) string {
	idx := "unnest(ARRAY[" + bucketIndexes() + "])"
	bucket := func(i string) string { return "CAST(_cb_j -> 'BUCKET_COUNTS' ->> CAST(" + i + " AS bigint) AS bigint)" }
	return "(SELECT (SELECT CASE WHEN _cb_i = 0 THEN _cb_s * _cb_f WHEN _cb_i > _cb_nb THEN _cb_s * power(_cb_g, _cb_nb)" +
		" ELSE _cb_s * power(_cb_g, _cb_i - 1) + (_cb_s * power(_cb_g, _cb_i) - _cb_s * power(_cb_g, _cb_i - 1)) * _cb_f END" +
		" FROM (SELECT _cb_i, CASE WHEN _cb_c = 0 THEN 0 ELSE (_cb_r - (_cb_cum - _cb_c)) / _cb_c END AS _cb_f FROM (SELECT _cb_i, _cb_c," +
		" (SELECT SUM(" + bucket("_cb_k") + ") FROM " + idx + " AS _cb_k WHERE _cb_k <= _cb_i) AS _cb_cum" +
		" FROM (SELECT _cb_i, " + bucket("_cb_i") + " AS _cb_c FROM " + idx + " AS _cb_i) AS _cb_b1) AS _cb_b2" +
		" WHERE _cb_c > 0 AND _cb_cum >= _cb_r ORDER BY _cb_i LIMIT 1) AS _cb_b3)" +
		" FROM (SELECT _cb_j, CAST(_cb_j ->> 'COUNT' AS double precision) * GREATEST(LEAST(_cb_n, 100), 0) / 100 AS _cb_r," +
		" CAST(_cb_j ->> 'SCALE' AS double precision) AS _cb_s, CAST(_cb_j ->> 'GROWTH_FACTOR' AS double precision) AS _cb_g," +
		" CAST(_cb_j ->> 'NUM_FINITE_BUCKETS' AS bigint) AS _cb_nb" +
		" FROM (SELECT CAST((" + j + ") AS jsonb) AS _cb_j, CAST((" + n + ") AS double precision) AS _cb_n) AS _cb_a0) AS _cb_a1" +
		" WHERE _cb_j IS NOT NULL AND CAST(_cb_j ->> 'COUNT' AS bigint) > 0)"
}

// structAgg is GoogleSQL's DISTRIBUTION_AGG of STRUCTs.
func structAgg(arg string) string {
	x := "(" + arg + ")"
	cnt, mean := x+".COUNT", x+".MEAN"
	var buckets []string
	for i := 0; i < distBuckets+2; i++ {
		buckets = append(buckets, fmt.Sprintf("IFNULL(SUM(%s.BUCKET_COUNTS[SAFE_OFFSET(%d)]), 0)", x, i))
	}
	return "IF(COUNT(" + cnt + ") = 0, NULL, STRUCT<" + distFields + ">(SUM(" + cnt + ")," +
		" IFNULL(SAFE_DIVIDE(SUM(" + cnt + " * " + mean + "), SUM(" + cnt + ")), 0)," +
		" SUM(" + x + ".SUM_OF_SQUARED_DEVIATION) + SUM(" + cnt + " * " + mean + " * " + mean + ") - IFNULL(SAFE_DIVIDE(POW(SUM(" + cnt + " * " + mean + "), 2), SUM(" + cnt + ")), 0)," +
		" MAX(" + x + ".NUM_FINITE_BUCKETS), MAX(" + x + ".GROWTH_FACTOR), MAX(" + x + ".SCALE), [" + strings.Join(buckets, ", ") + "]))"
}

// jsonAgg is DISTRIBUTION_AGG of JSON strings, a JSON string, in either
// dialect.
func jsonAgg(arg string, pg bool) string {
	field := func(name, typ string) string {
		if pg {
			return "CAST(CAST((" + arg + ") AS jsonb) ->> '" + name + "' AS " + typ + ")"
		}
		return "CAST(JSON_VALUE((" + arg + "), '$." + name + "') AS " + typ + ")"
	}
	bucket := func(i int) string {
		if pg {
			return fmt.Sprintf("CAST(CAST((%s) AS jsonb) -> 'BUCKET_COUNTS' ->> %d AS bigint)", arg, i)
		}
		return fmt.Sprintf("CAST(JSON_VALUE((%s), '$.BUCKET_COUNTS[%d]') AS INT64)", arg, i)
	}
	i64, f64, str := "INT64", "FLOAT64", "STRING"
	if pg {
		i64, f64, str = "bigint", "double precision", "character varying"
	}
	text := func(e string) string { return "CAST(" + e + " AS " + str + ")" }
	cnt, mean := field("COUNT", i64), field("MEAN", f64)
	sumCnt := "SUM(" + cnt + ")"
	div := func(a, b string) string { return "CASE WHEN " + b + " = 0 THEN 0 ELSE " + a + " / " + b + " END" }
	parts := []string{"'{\"COUNT\":'", text(sumCnt),
		"',\"MEAN\":'", text(div("SUM("+cnt+" * "+mean+")", sumCnt)),
		"',\"SUM_OF_SQUARED_DEVIATION\":'", text("SUM(" + field("SUM_OF_SQUARED_DEVIATION", f64) + ") + SUM(" + cnt + " * " + mean + " * " + mean + ") - " +
			div("SUM("+cnt+" * "+mean+") * SUM("+cnt+" * "+mean+")", sumCnt)),
		"',\"NUM_FINITE_BUCKETS\":'", text("MAX(" + field("NUM_FINITE_BUCKETS", i64) + ")"),
		"',\"GROWTH_FACTOR\":'", text("MAX(" + field("GROWTH_FACTOR", f64) + ")"),
		"',\"SCALE\":'", text("MAX(" + field("SCALE", f64) + ")"),
		"',\"BUCKET_COUNTS\":['"}
	for i := 0; i < distBuckets+2; i++ {
		if i > 0 {
			parts = append(parts, "','")
		}
		parts = append(parts, text("COALESCE(SUM("+bucket(i)+"), 0)"))
	}
	parts = append(parts, "']}'")
	// a function call, not a chain of ||, which the engine nests past its
	// limit of 75
	body := "CONCAT(" + strings.Join(parts, ", ") + ")"
	return "(CASE WHEN COUNT(" + cnt + ") = 0 THEN NULL ELSE " + body + " END)"
}

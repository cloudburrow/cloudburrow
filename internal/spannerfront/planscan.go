package spannerfront

import "strconv"

// Scans as Spanner draws them (#2029). Google's leaf operators page
// (query-operators-leaf, read 2026-11-30) says "A filter scan operator
// always appears on top of a table or index scan", that "Spanner tightly
// couples scans with Filter Scan and considers them a single operator", and
// lists the Seek condition among the Scan's properties and the Residual
// condition among the Filter scan's. Plans Spanner returned for PROFILE
// (unmodified captures, published with apstndb/spanner-plan-viewer's and
// apstndb/spannerplan's test data, Apache-2.0) show the same: every Table
// or Index Scan sits under a Filter Scan whose metadata has
// seekable_key_size, the number of key columns the seek bounds (0 for
// none); the "Seek Condition" child link is the Scan's, the "Residual
// Condition" the Filter Scan's; and the Scan's executionStats carry the
// coupled operator's counts: rows (after the residual), scanned_rows (the
// rows the seek read) and filtered_rows (the difference).
//
// The builders put both conditions on the Filter Scan, and leave it out
// when there is neither; coupleScans moves the Seek Condition to the Scan,
// puts a Filter Scan over every bare Table or Index Scan, and moves the
// counts. It runs once over a finished plan (planNodes) and changes nothing
// on a second run.

// coupleScans gives every Table and Index Scan under o Spanner's shape.
func coupleScans(o *planOp, seen map[*planOp]bool) {
	if o == nil || seen[o] {
		return
	}
	seen[o] = true
	for i := range o.kids {
		l := &o.kids[i]
		if l.rel != nil {
			if isTableOrIndexScan(l.rel) && o.name != "Filter Scan" {
				s := l.rel
				fs := op("Filter Scan", map[string]string{"seekable_key_size": "0"}, rel(s, ""))
				fs.rows, fs.execs = s.rows, s.execs
				seen[fs] = true
				l.rel = fs
			}
			coupleScans(l.rel, seen)
		}
		if l.sc != nil {
			coupleScalar(l.sc, seen)
		}
	}
	if o.name != "Filter Scan" {
		return
	}
	s := o.firstRel()
	if !isTableOrIndexScan(s) {
		return
	}
	var keep []planLink
	for _, l := range o.kids {
		if l.rel == nil && l.typ == "Seek Condition" {
			s.kids = append(s.kids, l)
			continue
		}
		keep = append(keep, l)
	}
	o.kids = keep
	if _, ok := o.meta["seekable_key_size"]; !ok {
		o.meta["seekable_key_size"] = "0"
	}
	if !s.coupled {
		// the scan's own count is the rows its seek read; the coupled
		// operator returns the Filter Scan's
		s.coupled = true
		s.scanned = s.rows
		if o.rows != "" {
			s.rows = o.rows
		}
	}
	o.filtered = false
}

func coupleScalar(sc *planScalar, seen map[*planOp]bool) {
	for i := range sc.kids {
		if sc.kids[i].rel != nil {
			coupleScans(sc.kids[i].rel, seen)
		}
		if sc.kids[i].sc != nil {
			coupleScalar(sc.kids[i].sc, seen)
		}
	}
}

func isTableOrIndexScan(o *planOp) bool {
	if o == nil || o.name != "Scan" {
		return false
	}
	t := o.meta["scan_type"]
	return t == "TableScan" || t == "IndexScan"
}

// seekableKeySize is the number of key columns conditions bound: the
// equalities on a prefix of the key (n of them, from seek), and a range on
// the next column when there is one.
func seekableKeySize(conds []*cond, n, keyLen int) string {
	size := n
	if len(conds) > n && n < keyLen {
		size++
	}
	return strconv.Itoa(size)
}

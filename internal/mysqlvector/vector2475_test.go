package mysqlvector

import (
	"bytes"
	"strings"
	"sync/atomic"
	"testing"
)

// TestVectorTriggerPlan2475 (#2475): the MUTATIONS triggers follow the
// vector indexes: an index without its triggers gets them, a trigger no
// index has (its index dropped, or its column renamed) is dropped, and
// triggers that match are left alone.
func TestVectorTriggerPlan2475(t *testing.T) {
	names := vectorTriggerNames("books", "embedding")
	if len(names) != 3 || !strings.HasPrefix(names[0], vectorTriggerPrefix) || !strings.HasSuffix(names[2], "_d") {
		t.Fatalf("vectorTriggerNames = %q", names)
	}
	if other := vectorTriggerNames("books", "emb"); other[0] == names[0] {
		t.Errorf("the triggers of an index on another column have the same names: %q", other)
	}
	books := vectorIndexed{"vec", "books", "embedding"}
	have := func(db string, ns []string) []vectorTrigger {
		var out []vectorTrigger
		for _, n := range ns {
			out = append(out, vectorTrigger{db, n})
		}
		return out
	}
	// Up to date: nothing to do.
	if got := vectorTriggerPlan([]vectorIndexed{books}, have("vec", names)); len(got) != 0 {
		t.Errorf("plan with every trigger = %q", got)
	}
	// An index made before the triggers, or bypassing the connector.
	got := vectorTriggerPlan([]vectorIndexed{books}, nil)
	if len(got) != 3 || !strings.HasPrefix(got[0], "CREATE TRIGGER IF NOT EXISTS `vec`.`"+names[0]+"`") {
		t.Errorf("plan with no triggers = %q", got)
	}
	// One of three missing: all three are made again (IF NOT EXISTS).
	if got := vectorTriggerPlan([]vectorIndexed{books}, have("vec", names[:2])); len(got) != 3 {
		t.Errorf("plan with two of three triggers = %q", got)
	}
	// The index dropped: its triggers go.
	got = vectorTriggerPlan(nil, have("vec", names))
	if len(got) != 3 || got[0] != "DROP TRIGGER IF EXISTS `vec`.`"+names[0]+"`" {
		t.Errorf("plan after DROP INDEX = %q", got)
	}
	// The column renamed: the old triggers go first, then the new ones.
	got = vectorTriggerPlan([]vectorIndexed{{"vec", "books", "emb"}}, have("vec", names))
	if len(got) != 6 || !strings.HasPrefix(got[0], "DROP TRIGGER") || !strings.HasPrefix(got[5], "CREATE TRIGGER") ||
		!strings.Contains(got[3], "NEW.`emb` IS NULL") {
		t.Errorf("plan after a column rename = %q", got)
	}
	// The same table name in another schema is another index.
	if got := vectorTriggerPlan([]vectorIndexed{books}, have("other", names)); len(got) != 6 {
		t.Errorf("plan with another schema's triggers = %q", got)
	}
}

// TestVectorTriggersArm2475 (#2475): a DROP INDEX or an ALTER TABLE arms
// the reply copy, so its OK syncs the triggers; other statements do not.
func TestVectorTriggersArm2475(t *testing.T) {
	for q, want := range map[string]bool{
		"DROP INDEX books_idx ON books":                        true,
		"  /* c */ drop index `i` on t":                        true,
		"ALTER TABLE books DROP INDEX books_idx":               true,
		"alter table books rename column embedding to emb":     true,
		"ALTER TABLE books ADD COLUMN x INT":                   true,
		"DROP TABLE books":                                     false,
		"SELECT 'ALTER TABLE t DROP INDEX i'":                  false,
		"-- ALTER TABLE t DROP INDEX i\nSELECT 1":              false,
		"INSERT INTO t VALUES (1)":                             false,
		"CALL mysql.cloudsql_vector_create_index('t', 'e', 1)": true,
	} {
		if got := armsVectorTriggers(q); got != want {
			t.Errorf("armsVectorTriggers(%q) = %v, want %v", q, got, want)
		}
		armed := new(atomic.Bool)
		var up, client bytes.Buffer
		in := bytes.NewBuffer(myPacket(0, append([]byte{myComQuery}, q...)))
		_ = copyVectorCommandsArmed(&up, in, &client, 0, armed)
		if armed.Load() != want {
			t.Errorf("%q armed the reply copy: %v, want %v", q, armed.Load(), want)
		}
	}
}

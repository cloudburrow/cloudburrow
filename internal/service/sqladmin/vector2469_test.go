package sqladmin

import (
	"bytes"
	"io"
	"strings"
	"sync/atomic"
	"testing"
)

// TestApproxDistanceWarning2469 (#2469): the connector asks the server to
// push the KNN fallback's warning in a query, and never in a data change,
// whose strict sql_mode would make the warning an error.
func TestApproxDistanceWarning2469(t *testing.T) {
	for q, warn := range map[string]bool{
		"SELECT approx_distance(e, q, 'distance_measure=cosine') d FROM t ORDER BY d LIMIT 5":                    true,
		"  /* c */ (SELECT approx_distance(e, q, 'distance_measure=cosine') FROM t LIMIT 1)":                     true,
		"WITH x AS (SELECT 1) SELECT approx_distance(e, q, 'distance_measure=cosine') FROM t LIMIT 1":            true,
		"INSERT INTO r SELECT id, approx_distance(e, q, 'distance_measure=cosine') FROM t LIMIT 1":               false,
		"UPDATE t SET d = approx_distance(e, q, 'distance_measure=cosine') LIMIT 1":                              false,
		"CREATE TABLE r AS SELECT approx_distance(e, q, 'distance_measure=cosine') FROM t LIMIT 1":               false,
		"selected_view_is_not_a_keyword; SELECT approx_distance(e, q, 'distance_measure=cosine') FROM t LIMIT 1": false,
	} {
		got, changed, err := RewriteVectorSQL(q)
		if err != nil || !changed {
			t.Fatalf("RewriteVectorSQL(%q) = %q, %v, %v", q, got, changed, err)
		}
		want := ", 1), 0) <> 0"
		if warn {
			want = ", 1), 1) <> 0"
		}
		if !strings.Contains(got, want) {
			t.Errorf("RewriteVectorSQL(%q) = %q; want warn %v", q, got, warn)
		}
	}
}

// TestVectorTriggerSQL2470 (#2470): the MUTATIONS triggers count a row
// the index sees, per row, after each change, quoting every name.
func TestVectorTriggerSQL2470(t *testing.T) {
	got := vectorTriggerSQL("my`db", "bo'oks", "emb")
	if len(got) != 3 {
		t.Fatalf("vectorTriggerSQL = %q", got)
	}
	for i, want := range []string{
		"AFTER INSERT ON `my``db`.`bo'oks` FOR EACH ROW DO IF(NEW.`emb` IS NULL, 0, cloudsql_vector_counter('m', 'my`db.bo''oks', 1))",
		"AFTER UPDATE ON `my``db`.`bo'oks` FOR EACH ROW DO IF(OLD.`emb` <=> NEW.`emb`, 0, cloudsql_vector_counter('m', 'my`db.bo''oks', 1))",
		"AFTER DELETE ON `my``db`.`bo'oks` FOR EACH ROW DO IF(OLD.`emb` IS NULL, 0, cloudsql_vector_counter('m', 'my`db.bo''oks', 1))",
	} {
		if !strings.HasPrefix(got[i], "CREATE TRIGGER IF NOT EXISTS `my``db`.`cloudsql_vector_mutations_") || !strings.HasSuffix(got[i], want) {
			t.Errorf("trigger %d = %q; want it to end %q", i, got[i], want)
		}
	}
}

// TestVectorIndexRepliesArm2470 (#2470): a CREATE VECTOR INDEX arms the
// reply copy, whose OK runs the trigger hook before the client sees it;
// an error, or any other statement, runs nothing.
func TestVectorIndexRepliesArm2470(t *testing.T) {
	armed := new(atomic.Bool)
	var up, client bytes.Buffer
	in := bytes.NewBuffer(myPacket(0, append([]byte{myComQuery}, "CREATE VECTOR INDEX i ON t(e) DISTANCE_MEASURE = COSINE"...)))
	if err := copyVectorCommandsArmed(&up, in, &client, 0, armed); err != io.EOF {
		t.Fatalf("copyVectorCommandsArmed: %v", err)
	}
	if !armed.Load() || !strings.Contains(up.String(), "CALL mysql.cloudsql_vector_create_index(") {
		t.Fatalf("armed %v, sent %q", armed.Load(), up.String())
	}
	ran := 0
	var out bytes.Buffer
	ok := myPacket(1, []byte{0x00, 0, 0, 2, 0, 0, 0})
	if err := copyVectorReplies(&out, bytes.NewReader(ok), 0, armed, func() { ran++ }); err != io.EOF {
		t.Fatalf("copyVectorReplies: %v", err)
	}
	if ran != 1 || armed.Load() || !bytes.Equal(out.Bytes(), ok) {
		t.Errorf("OK: ran %d, armed %v, out %x", ran, armed.Load(), out.Bytes())
	}
	armed.Store(true)
	out.Reset()
	errPkt := myPacket(1, append([]byte{0xff, 0x51, 0x04, '#'}, "HY000x"...))
	_ = copyVectorReplies(&out, bytes.NewReader(append(errPkt, ok...)), 0, armed, func() { ran++ })
	if ran != 1 || armed.Load() || out.Len() != len(errPkt)+len(ok) {
		t.Errorf("ERR: ran %d, armed %v, out %d bytes", ran, armed.Load(), out.Len())
	}
	up.Reset()
	in = bytes.NewBuffer(myPacket(0, append([]byte{myComQuery}, "INSERT INTO t VALUES (1)"...)))
	_ = copyVectorCommandsArmed(&up, in, &client, 0, armed)
	if armed.Load() {
		t.Error("an INSERT armed the reply copy")
	}
}

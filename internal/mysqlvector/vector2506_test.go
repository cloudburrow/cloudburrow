package mysqlvector

import (
	"bytes"
	"io"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

// TestVectorRenamePlan2506 (#2506): a vector index's metadata follows its
// InnoDB INDEX_ID to the table's new name (another schema's too), a swap
// moves each index onto the other's name, an index renamed in place
// keeps its table, and an index without an id, or with a stale one, has
// its id recorded.
func TestVectorRenamePlan2506(t *testing.T) {
	k := func(db, tbl, index string, id uint64) vectorKeyed { return vectorKeyed{db, tbl, index, id} }
	books := k("vec", "books", "books_idx", 7)
	cases := []struct {
		name       string
		rows, live []vectorKeyed
		moves      []vectorMove
		ids        []vectorKeyed
	}{
		{"unchanged", []vectorKeyed{books}, []vectorKeyed{books}, nil, nil},
		{"RENAME TABLE books TO b2", []vectorKeyed{books}, []vectorKeyed{k("vec", "b2", "books_idx", 7)},
			[]vectorMove{{books, k("vec", "b2", "books_idx", 7)}}, nil},
		{"into another schema", []vectorKeyed{books}, []vectorKeyed{k("other", "books", "books_idx", 7)},
			[]vectorMove{{books, k("other", "books", "books_idx", 7)}}, nil},
		{"RENAME INDEX", []vectorKeyed{books}, []vectorKeyed{k("vec", "books", "i2", 7)},
			[]vectorMove{{books, k("vec", "books", "i2", 7)}}, nil},
		{"swap", []vectorKeyed{books, k("vec", "films", "films_idx", 9)},
			[]vectorKeyed{k("vec", "films", "books_idx", 7), k("vec", "books", "films_idx", 9)},
			[]vectorMove{{books, k("vec", "films", "books_idx", 7)}, {k("vec", "films", "films_idx", 9), k("vec", "books", "films_idx", 9)}}, nil},
		{"onto a dropped index's stale row", []vectorKeyed{books, k("vec", "b2", "old_idx", 3)}, []vectorKeyed{k("vec", "b2", "books_idx", 7)},
			[]vectorMove{{books, k("vec", "b2", "books_idx", 7)}}, nil},
		{"made before #2506", []vectorKeyed{k("vec", "books", "books_idx", 0)}, []vectorKeyed{books}, nil, []vectorKeyed{books}},
		{"dropped and made again", []vectorKeyed{k("vec", "books", "books_idx", 4)}, []vectorKeyed{books}, nil, []vectorKeyed{books}},
		{"table dropped", []vectorKeyed{books}, nil, nil, nil},
		{"no id, renamed before it was recorded", []vectorKeyed{k("vec", "books", "books_idx", 0)}, []vectorKeyed{k("vec", "b2", "books_idx", 7)}, nil, nil},
	}
	for _, c := range cases {
		moves, ids := vectorRenamePlan(c.rows, c.live)
		if !reflect.DeepEqual(moves, c.moves) || !reflect.DeepEqual(ids, c.ids) {
			t.Errorf("%s: moves %+v ids %+v; want %+v and %+v", c.name, moves, ids, c.moves, c.ids)
		}
	}
}

// TestVectorRenameStatements2506 (#2506): RENAME TABLE and ALTER TABLE
// ... RENAME [TO|AS] rename a table; RENAME COLUMN, INDEX or KEY, and
// the word in a string or comment, do not. Each arms the reply copy.
func TestVectorRenameStatements2506(t *testing.T) {
	for q, want := range map[string]bool{
		"RENAME TABLE books TO b2":                             true,
		"rename tables a to t, b to a, t to b":                 true,
		"  /* c */ RENAME TABLE vec.books TO other.books":      true,
		"ALTER TABLE books RENAME TO b2":                       true,
		"alter table books rename b2":                          true,
		"ALTER TABLE books ADD COLUMN x INT, RENAME AS b2":     true,
		"ALTER TABLE books RENAME COLUMN a TO b":               false,
		"ALTER TABLE books RENAME INDEX i TO j":                false,
		"ALTER TABLE books RENAME KEY i TO j":                  false,
		"ALTER TABLE books COMMENT 'rename me'":                false,
		"ALTER TABLE `rename` ADD COLUMN x INT":                false,
		"SELECT 'RENAME TABLE a TO b'":                         false,
		"-- RENAME TABLE a TO b\nSELECT 1":                     false,
		"DROP TABLE books":                                     false,
		"CALL mysql.cloudsql_vector_create_index('t', 'e', 1)": false,
	} {
		if got := isVectorRename(q); got != want {
			t.Errorf("isVectorRename(%q) = %v, want %v", q, got, want)
		}
		if want && !armsVectorTriggers(q) {
			t.Errorf("%q does not arm the reply copy", q)
		}
	}
}

// TestVectorRenameDrops2506 (#2506): before a rename, the MUTATIONS
// triggers of the tables it names (bare, quoted or qualified, in any
// case) are dropped, so mysqld can move a table into another schema;
// other tables' triggers stay.
func TestVectorRenameDrops2506(t *testing.T) {
	existing := []vectorTrigger{{"vec", "cloudsql_vector_mutations_1_i"}, {"vec", "cloudsql_vector_mutations_2_i"}, {"my`db", "cloudsql_vector_mutations_3_i"}}
	table := []string{"books", "films", "We`ird"}
	got := vectorRenameDrops("RENAME TABLE vec.BOOKS TO other.books, `my``db`.`We``ird` TO x /* films */", existing, table)
	want := []string{"DROP TRIGGER IF EXISTS `vec`.`cloudsql_vector_mutations_1_i`", "DROP TRIGGER IF EXISTS `my``db`.`cloudsql_vector_mutations_3_i`"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("vectorRenameDrops = %q, want %q", got, want)
	}
	if got := sqlIdentifiers("ALTER TABLE `a``b`.c RENAME TO 'x' d"); !reflect.DeepEqual(got, []string{"ALTER", "TABLE", "a`b", "c", "RENAME", "TO", "d"}) {
		t.Errorf("sqlIdentifiers = %q", got)
	}
}

// TestVectorRenameReplies2506 (#2506): a rename runs the drop hook before
// it is sent, and its reply syncs the triggers whether it is OK or an
// error (the triggers were dropped either way); an ALTER TABLE that does
// not rename still syncs on OK only.
func TestVectorRenameReplies2506(t *testing.T) {
	ok := myPacket(1, []byte{0x00, 0, 0, 2, 0, 0, 0})
	errPkt := myPacket(1, append([]byte{0xff, 0x9b, 0x05, '#'}, "HY000Trigger in wrong schema"...))
	for _, c := range []struct {
		q               string
		reply           []byte
		dropped, synced bool
	}{
		{"RENAME TABLE books TO b2", ok, true, true},
		{"RENAME TABLE books TO b2", errPkt, true, true},
		{"ALTER TABLE books RENAME TO b2", errPkt, true, true},
		{"ALTER TABLE books DROP INDEX i", ok, false, true},
		{"ALTER TABLE books DROP INDEX i", errPkt, false, false},
		{"SELECT 1", ok, false, false},
	} {
		armed, always := new(atomic.Bool), new(atomic.Bool)
		var dropped []string
		var up, client bytes.Buffer
		in := bytes.NewBuffer(myPacket(0, append([]byte{myComQuery}, c.q...)))
		if err := copyVectorCommandsHooked(&up, in, &client, 0, armed, always, func(q string) { dropped = append(dropped, q) }); err != io.EOF {
			t.Fatalf("copyVectorCommandsHooked: %v", err)
		}
		if (len(dropped) == 1 && dropped[0] == c.q) != c.dropped {
			t.Errorf("%q: drop hook ran with %q", c.q, dropped)
		}
		synced := false
		var out bytes.Buffer
		_ = copyVectorRepliesHooked(&out, bytes.NewReader(c.reply), 0, armed, always, func() { synced = true })
		if synced != c.synced || armed.Load() || always.Load() || !bytes.Equal(out.Bytes(), c.reply) {
			t.Errorf("%q reply %x: synced %v (want %v), armed %v, always %v", c.q, c.reply[4], synced, c.synced, armed.Load(), always.Load())
		}
		if !strings.Contains(up.String(), c.q) {
			t.Errorf("%q was not sent unchanged: %q", c.q, up.String())
		}
	}
}

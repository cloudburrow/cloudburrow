package alloydb

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/pgwire"
)

// TestPoolerClientsMatchSignIns (#2386): a pooled sign-in is matched to
// the newest SHOW CLIENTS row of its user and database that is no other
// client's (a row there before, another match's, another user's or
// database's, a server's, are not), and forgotten when it ends.
func TestPoolerClientsMatchSignIns(t *testing.T) {
	var mu sync.Mutex
	rows := []map[string]string{
		{"type": "C", "user": "alice", "database": "postgres", "id": "3"},
		{"type": "C", "user": "bob", "database": "postgres", "id": "4"},
	}
	p := &poolerClients{read: func(_ context.Context, pooler string) ([]map[string]string, error) {
		mu.Lock()
		defer mu.Unlock()
		return append([]map[string]string{}, rows...), nil
	}}
	add := func(r map[string]string) { mu.Lock(); rows = append(rows, r); mu.Unlock() }
	from := func(s string) net.Addr { a, _ := net.ResolveTCPAddr("tcp", s); return a }

	// What was there before this server's first match is no client's.
	first := p.track("pooler:1", startupFor("bob", "postgres"), from("192.0.2.1:1000"))
	add(map[string]string{"type": "C", "user": "bob", "database": "postgres", "id": "5"})
	first.match()
	if h, port, ok := p.addrOf("pooler:1", "5"); !ok || h != "192.0.2.1" || port != "1000" {
		t.Fatalf("bob's id 5: %s %s %v; want 192.0.2.1 1000", h, port, ok)
	}

	a := p.track("pooler:1", startupFor("alice", "postgres"), from("192.0.2.2:2000"))
	add(map[string]string{"type": "C", "user": "alice", "database": "postgres", "id": "6"})
	add(map[string]string{"type": "S", "user": "alice", "database": "postgres", "id": "9"})
	a.match()
	if _, _, ok := p.addrOf("pooler:1", "3"); ok {
		t.Error("alice's id 3, there before, was matched")
	}
	if h, _, ok := p.addrOf("pooler:1", "6"); !ok || h != "192.0.2.2" {
		t.Errorf("alice's id 6: %s %v; want 192.0.2.2", h, ok)
	}
	b := p.track("pooler:1", startupFor("alice", ""), from("192.0.2.3:3000"))
	if b.db != "alice" {
		t.Errorf("a startup with no database is matched to database %q, want its user's", b.db)
	}
	b2 := p.track("pooler:1", startupFor("alice", "postgres"), nil)
	if b2 != nil {
		t.Error("a sign-in with no address was tracked")
	}
	b.done()
	a.done()
	if _, _, ok := p.addrOf("pooler:1", "6"); ok {
		t.Error("alice's id 6 is still matched after its connection ended")
	}

	// One user's sign-ins to one database through one pooler take turns.
	c1 := p.track("pooler:1", startupFor("carol", "app"), from("192.0.2.4:4000"))
	got := make(chan *clientMatch)
	go func() { got <- p.track("pooler:1", startupFor("carol", "app"), from("192.0.2.5:5000")) }()
	select {
	case <-got:
		t.Fatal("a second sign-in of carol to app did not wait its turn")
	case <-time.After(100 * time.Millisecond):
	}
	other := p.track("pooler:2", startupFor("carol", "app"), from("192.0.2.6:6000"))
	if other == nil {
		t.Fatal("another pooler's sign-in waited")
	}
	other.done()
	c1.match()
	select {
	case c2 := <-got:
		c2.done()
	case <-time.After(5 * time.Second):
		t.Fatal("the turn did not pass on after the match")
	}
	c1.done()
}

// TestPoolerClientsWatchHoldsReadyForQuery (#2386): the pooler's first
// ReadyForQuery reaches the client once the sign-in is matched, and every
// message passes unchanged.
func TestPoolerClientsWatchHoldsReadyForQuery(t *testing.T) {
	matched := make(chan struct{})
	p := &poolerClients{read: func(context.Context, string) ([]map[string]string, error) {
		close(matched)
		return []map[string]string{{"type": "C", "user": "alice", "database": "postgres", "id": "1"}}, nil
	}}
	from, _ := net.ResolveTCPAddr("tcp", "192.0.2.7:7000")
	m := p.track("pooler:1", startupFor("alice", "postgres"), from)
	var in bytes.Buffer
	in.Write(pgwire.Auth(0, nil))
	in.Write(pgwire.Msg('K', make([]byte, 8)))
	in.Write(pgwire.Msg('Z', []byte{'I'}))
	in.Write(pgwire.Msg('C', []byte("SELECT 1\x00")))
	want := append([]byte{}, in.Bytes()...)
	r := bufio.NewReader(m.watch(&in))
	var out bytes.Buffer
	for {
		typ, body, err := pgwire.ReadMsg(r)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if typ == 'Z' {
			select {
			case <-matched:
			default:
				t.Fatal("ReadyForQuery reached the client before the match")
			}
			if _, _, ok := p.addrOf("pooler:1", "1"); !ok {
				t.Fatal("ReadyForQuery reached the client before the match was recorded")
			}
		}
		out.Write(pgwire.Msg(typ, body))
	}
	if !bytes.Equal(out.Bytes(), want) {
		t.Errorf("watched answers %q, want %q", out.Bytes(), want)
	}
	m.done()
}

package portrange

import (
	"errors"
	"math/rand/v2"
	"net"
	"strconv"
	"testing"
)

// freeBlock finds n consecutive ports none of which is in use now, below
// the OS's ephemeral ranges (Linux from 32768, macOS from 49152).
func freeBlock(t *testing.T, n int) Range {
	t.Helper()
	for range 200 {
		lo := 20000 + rand.IntN(11000)
		ok := true
		for p := lo; p < lo+n && ok; p++ {
			l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(p))
			if err != nil {
				ok = false
				continue
			}
			_ = l.Close()
		}
		if ok {
			return Range{lo, lo + n - 1}
		}
	}
	t.Fatal("no free block of ports")
	return Range{}
}

func port(t *testing.T, ln net.Listener) int {
	t.Helper()
	return ln.Addr().(*net.TCPAddr).Port
}

// Every port handed out is in the range and never a fixed one, and none is
// handed out twice while in use (#2376).
func TestAllocationsStayInTheRange(t *testing.T) {
	t.Cleanup(Reset)
	r := freeBlock(t, 8)
	Configure(r, []int{r.Lo, r.Lo + 3})
	seen := map[int]bool{}
	var lns []net.Listener
	for range 4 {
		ln, err := Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		lns = append(lns, ln)
		seen[port(t, ln)] = true
	}
	for range 2 {
		p, err := Pick("127.0.0.1")
		if err != nil {
			t.Fatal(err)
		}
		if seen[p] {
			t.Fatalf("Pick handed out %d, a listener's", p)
		}
		seen[p] = true
	}
	for p := range seen {
		if !r.Contains(p) || p == r.Lo || p == r.Lo+3 {
			t.Errorf("handed out %d; want one of %s, not a fixed port", p, r)
		}
	}
	// Six of eight, two fixed: the range is full.
	if _, err := Pick("127.0.0.1"); !errors.Is(err, ErrExhausted) {
		t.Fatalf("Pick with the range full = %v, want ErrExhausted", err)
	}
	// A closed listener's port comes back.
	p := port(t, lns[0])
	_ = lns[0].Close()
	q, err := Pick("127.0.0.1")
	if err != nil || q != p {
		t.Fatalf("Pick after closing %d = %d, %v", p, q, err)
	}
	for _, ln := range lns[1:] {
		_ = ln.Close()
	}
}

// A port another process holds is passed over, not handed out.
func TestAPortHeldElsewhereIsSkipped(t *testing.T) {
	t.Cleanup(Reset)
	r := freeBlock(t, 3)
	other, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(r.Lo))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	Configure(r, nil)
	ln, err := Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if p := port(t, ln); p == r.Lo || !r.Contains(p) {
		t.Fatalf("Listen took %d with %d held elsewhere; want another port of %s", p, r.Lo, r)
	}
}

// A fixed address is bound as asked, range or not, and UDP is confined
// like TCP.
func TestFixedAddressesAndUDP(t *testing.T) {
	t.Cleanup(Reset)
	r := freeBlock(t, 4)
	Configure(r, nil)
	fixed := freeBlock(t, 1).Lo
	ln, err := Listen("tcp", "127.0.0.1:"+strconv.Itoa(fixed))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if port(t, ln) != fixed {
		t.Fatalf("Listen on %d bound %d", fixed, port(t, ln))
	}
	pc, err := ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	if p := pc.LocalAddr().(*net.UDPAddr).Port; !r.Contains(p) {
		t.Fatalf("ListenPacket bound %d, outside %s", p, r)
	}
}

// Without a range the OS chooses, and Pick still never repeats itself.
func TestUnconfiguredIsTheOSChoice(t *testing.T) {
	Reset()
	seen := map[int]bool{}
	for range 200 {
		p, err := Pick("127.0.0.1")
		if err != nil {
			t.Fatal(err)
		}
		if seen[p] {
			t.Fatalf("Pick handed out %d twice", p)
		}
		seen[p] = true
	}
	if _, ok := Current(); ok {
		t.Fatal("a range is configured")
	}
}

func TestParse(t *testing.T) {
	for in, want := range map[string]Range{"20000-20999": {20000, 20999}, " 9000 - 9099 ": {9000, 9099}, "5-5": {5, 5}} {
		if got, err := Parse(in); err != nil || got != want {
			t.Errorf("Parse(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"", "9000", "9099-9000", "0-10", "1-70000", "a-b"} {
		if _, err := Parse(in); err == nil {
			t.Errorf("Parse(%q) succeeded", in)
		}
	}
}

// A port a resource keeps across restarts comes from the top of the range,
// so the next `up`, whose own ports come from the bottom, has not handed
// it out by the time it restores the resource; and a restored port is
// claimed, and handed to nothing else.
func TestKeptPortsComeFromTheTop(t *testing.T) {
	t.Cleanup(Reset)
	r := freeBlock(t, 6)
	Configure(r, nil)
	kept, ln, err := ReserveKept("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	if kept != r.Hi {
		t.Fatalf("ReserveKept = %d, want the top of %s", kept, r)
	}
	low, err := Pick("127.0.0.1")
	if err != nil || low != r.Lo {
		t.Fatalf("Pick = %d, %v; want the bottom of %s", low, err, r)
	}
	_ = ln.Close()

	// The next `up`: the resource's port is claimed as it is restored.
	Reset()
	Configure(r, nil)
	if !Claim(kept) {
		t.Fatalf("Claim(%d) = false", kept)
	}
	if Claim(kept) {
		t.Fatalf("Claim(%d) twice = true", kept)
	}
	for range r.Size() - 1 {
		p, err := Pick("127.0.0.1")
		if err != nil {
			t.Fatal(err)
		}
		if p == kept {
			t.Fatalf("Pick handed out the claimed %d", kept)
		}
	}
	Free(kept)
	if p, err := Pick("127.0.0.1"); err != nil || p != kept {
		t.Fatalf("Pick after Free(%d) = %d, %v", kept, p, err)
	}
}

// ListenKept takes the port a resource had before when it is free, else
// one from the top of the range; Usage shows what is handed out, and a
// closed listener's port is gone from it (#2376).
func TestListenKeptAndUsage(t *testing.T) {
	t.Cleanup(Reset)
	r := freeBlock(t, 6)
	Configure(r, []int{r.Lo})
	ln, err := ListenKept("127.0.0.1", r.Lo+2)
	if err != nil {
		t.Fatal(err)
	}
	if port(t, ln) != r.Lo+2 {
		t.Errorf("ListenKept(%d) bound %d", r.Lo+2, port(t, ln))
	}
	u := Usage()
	if u.Range != r.String() || u.Size != 6 || u.Fixed != 1 || len(u.InUse) != 1 || u.InUse[0] != r.Lo+2 || u.Free != 4 {
		t.Errorf("Usage = %+v", u)
	}
	// The port is in use: another ListenKept for it takes the top.
	ln2, err := ListenKept("127.0.0.1", r.Lo+2)
	if err != nil {
		t.Fatal(err)
	}
	if port(t, ln2) != r.Hi {
		t.Errorf("ListenKept of a port in use bound %d; want the top, %d", port(t, ln2), r.Hi)
	}
	// A fixed port is never taken back.
	ln3, err := ListenKept("127.0.0.1", r.Lo)
	if err != nil {
		t.Fatal(err)
	}
	if port(t, ln3) == r.Lo {
		t.Error("ListenKept took a fixed port")
	}
	for _, l := range []net.Listener{ln, ln2, ln3} {
		_ = l.Close()
	}
	if u := Usage(); len(u.InUse) != 0 || u.Free != 5 {
		t.Errorf("after Close, Usage = %+v; want nothing in use", u)
	}
	Reset()
	if u := Usage(); u.Range != "" || len(u.InUse) != 0 {
		t.Errorf("unconfigured, Usage = %+v", u)
	}
}

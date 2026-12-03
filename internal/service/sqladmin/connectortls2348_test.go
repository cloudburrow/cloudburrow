package sqladmin

import (
	"encoding/binary"
	"testing"
)

// TestMyGreetingWithoutSSL clears CLIENT_SSL from a MySQL server's
// greeting, as the connector forwards it (#2348): Connector/J under the
// Java connector then signs in without asking for TLS inside the
// connector's.
func TestMyGreetingWithoutSSL(t *testing.T) {
	g := []byte{10}
	g = append(g, "8.4.6\x00"...)
	g = append(g, 1, 0, 0, 0)                       // connection id
	g = append(g, "abcdefgh"...)                    // nonce, part 1
	g = append(g, 0)                                // filler
	g = binary.LittleEndian.AppendUint16(g, 0xffff) // capabilities, lower
	g = append(g, 0xff, 0, 0)                       // charset, status
	g = binary.LittleEndian.AppendUint16(g, 0x00ff) // capabilities, upper
	g = append(g, 21)
	g = append(g, make([]byte, 10)...)
	g = append(g, "ijklmnopqrst\x00"...)
	g = append(g, "caching_sha2_password\x00"...)
	out := myGreetingWithoutSSL(g)
	at := 1 + len("8.4.6\x00") + 4 + 8 + 1
	if c := binary.LittleEndian.Uint16(out[at:]); c != 0xffff&^uint16(myClientSSL) {
		t.Fatalf("capabilities %#x", c)
	}
	if binary.LittleEndian.Uint16(g[at:]) != 0xffff {
		t.Fatal("the greeting was changed in place")
	}
	if hs, ok := parseMyHandshake(out); !ok || hs.plugin != "caching_sha2_password" || string(hs.nonce) != "abcdefghijklmnopqrst" {
		t.Fatalf("parse after: %+v %v", hs, ok)
	}
	for _, bad := range [][]byte{nil, {9, 'x'}, {10, 'x'}} {
		if got := myGreetingWithoutSSL(bad); string(got) != string(bad) {
			t.Errorf("%q changed to %q", bad, got)
		}
	}
}

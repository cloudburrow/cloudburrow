//go:build linux

package main

import (
	"encoding/binary"
	"net/netip"
	"testing"
)

// TestParseRefusedNamesDestinationProtocolAndSource2756: the filter
// table's refusals, as NFLOG copies their headers, become a line naming
// where the packet was going, by what protocol, and its source.
func TestParseRefusedNamesDestinationProtocolAndSource2756(t *testing.T) {
	v4 := func(proto byte, src, dst string, l4 []byte) []byte {
		p := make([]byte, 20)
		p[0] = 0x45
		p[9] = proto
		copy(p[12:16], netip.MustParseAddr(src).AsSlice())
		copy(p[16:20], netip.MustParseAddr(dst).AsSlice())
		return append(p, l4...)
	}
	ports := func(src, dst uint16) []byte {
		b := binary.BigEndian.AppendUint16(nil, src)
		return binary.BigEndian.AppendUint16(b, dst)
	}
	v6 := make([]byte, 40)
	v6[0] = 0x60
	v6[6] = 6
	copy(v6[8:24], netip.MustParseAddr("fd00::5").AsSlice())
	copy(v6[24:40], netip.MustParseAddr("2607:f8b0::1").AsSlice())
	v6 = append(v6, ports(40000, 443)...)
	for _, c := range []struct {
		name string
		pkt  []byte
		want string
	}{
		{"tcp", v4(6, "10.244.0.5", "142.250.80.10", ports(51234, 443)), "refused-tcp 142.250.80.10:443 packets 3 from 10.244.0.5"},
		{"udp", v4(17, "172.18.0.2", "1.1.1.1", ports(40000, 123)), "refused-udp 1.1.1.1:123 packets 3 from 172.18.0.2"},
		{"icmp", v4(1, "10.244.0.7", "8.8.8.8", []byte{8, 0}), "refused-icmp 8.8.8.8 type 8 packets 3 from 10.244.0.7"},
		{"gre", v4(47, "10.244.0.3", "203.0.113.9", nil), "refused-proto-47 203.0.113.9 packets 3 from 10.244.0.3"},
		{"tcp, IPv6", v6, "refused-tcp [2607:f8b0::1]:443 packets 3 from fd00::5"},
	} {
		r, _, ok := parseRefused(c.pkt)
		if !ok {
			t.Errorf("%s: not parsed", c.name)
			continue
		}
		if got := refusedLine(r, 3); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	if _, _, ok := parseRefused([]byte{0x45, 0}); ok {
		t.Error("a truncated packet was parsed")
	}
}

// TestNFLOGPayloadsAreThePacketMessages2756: the payload attribute of each
// NFLOG packet message in a read, and nothing of the others.
func TestNFLOGPayloadsAreThePacketMessages2756(t *testing.T) {
	msg := func(typ uint16, attrs ...[]byte) []byte {
		body := []byte{2, 0, 0x09, 0x56}
		for _, a := range attrs {
			body = append(body, a...)
		}
		m := make([]byte, 16)
		binary.NativeEndian.PutUint32(m[0:], uint32(16+len(body)))
		binary.NativeEndian.PutUint16(m[4:], typ)
		return append(m, body...)
	}
	read := append(msg(nfnlSubsysULOG<<8|nfulnlMsgPacket, attr(10, []byte("CBKBF\x00")), attr(nfulaPayload, []byte{1, 2, 3})),
		msg(nfnlSubsysULOG<<8|nfulnlMsgConfig, attr(nfulaPayload, []byte{9}))...)
	read = append(read, msg(nfnlSubsysULOG<<8|nfulnlMsgPacket, attr(nfulaPayload, []byte{4, 5, 6, 7, 8}))...)
	got := nflogPayloads(read)
	if len(got) != 2 || string(got[0]) != "\x01\x02\x03" || string(got[1]) != "\x04\x05\x06\x07\x08" {
		t.Fatalf("payloads %v", got)
	}
}

// TestRefusalNamesTheRelayedName2756: an address the sink's relay answered
// for a name is refused under that name.
func TestRefusalNamesTheRelayedName2756(t *testing.T) {
	// An answer to "host.docker.internal" A: 203.0.113.77, its owner a
	// pointer to the question.
	resp := []byte{0, 1, 0x81, 0x80, 0, 1, 0, 1, 0, 0, 0, 0}
	resp = append(resp, 4, 'h', 'o', 's', 't', 6, 'd', 'o', 'c', 'k', 'e', 'r', 8, 'i', 'n', 't', 'e', 'r', 'n', 'a', 'l', 0, 0, 1, 0, 1)
	resp = append(resp, 0xc0, 12, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4, 203, 0, 113, 77)
	noteRelayed(resp)
	got := refusedLine(refusal{proto: "tcp", dst: "203.0.113.77:443", src: "10.244.0.9"}, 1)
	if want := "refused-tcp 203.0.113.77:443 packets 1 dns host.docker.internal from 10.244.0.9"; got != want {
		t.Fatalf("%q, want %q", got, want)
	}
}

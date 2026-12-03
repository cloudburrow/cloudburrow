package ipsec

import (
	"encoding/binary"
	"errors"
)

// nextHeaderIPv4 is ESP's Next Header for a tunnel-mode IPv4 packet
// (RFC 4303 §2.6, IP protocol 4).
const nextHeaderIPv4 = 4

// replayWindow is the anti-replay window size (RFC 4303 §3.4.3).
const replayWindow = 64

var (
	errReplay     = errors.New("replayed or too old sequence number")
	errESPPadding = errors.New("bad ESP padding")
)

// espSA is one direction of a CHILD SA: ESP in tunnel mode, 32-bit
// sequence numbers (no ESN), AES-GCM (RFC 4106) or AES-CBC with
// HMAC-SHA2-256-128 (RFC 4868).
type espSA struct {
	spi uint32
	c   *cryptor

	// seq is the last sequence number sent (outbound).
	seq uint32

	// top and window are the anti-replay state (inbound): the highest
	// sequence number authenticated so far, and a bitmap of the 64 below
	// and including it (bit 0 is top).
	top    uint32
	window uint64
}

func newESPSA(spi uint32, p espProposal, encKey, integKey []byte) (*espSA, error) {
	c, err := newCryptor(p.encr, encKey, integKey)
	if err != nil {
		return nil, err
	}
	return &espSA{spi: spi, c: c}, nil
}

// seal wraps an inner IPv4 packet into an ESP packet (RFC 4303 §2):
// SPI | sequence | IV | encrypted(payload | padding | pad length | next
// header) | ICV. ok is false when the sequence number space is used up
// and the SA must be replaced (§3.3.3: it must not cycle).
func (s *espSA) seal(inner []byte) (pkt []byte, ok bool) {
	if s.seq == ^uint32(0) {
		return nil, false
	}
	s.seq++
	hdr := make([]byte, 8, 8+s.c.ivLen()+len(inner)+s.c.blockLen()+2+s.c.icvLen())
	binary.BigEndian.PutUint32(hdr, s.spi)
	binary.BigEndian.PutUint32(hdr[4:], s.seq)
	bl := s.c.blockLen()
	padLen := (bl - (len(inner)+2)%bl) % bl
	pt := make([]byte, 0, len(inner)+padLen+2)
	pt = append(pt, inner...)
	for i := 1; i <= padLen; i++ {
		// The default monotonic padding (RFC 4303 §2.4).
		pt = append(pt, byte(i))
	}
	pt = append(pt, byte(padLen), nextHeaderIPv4)
	var iv []byte
	if s.c.aead != nil {
		// RFC 4106 §3.1: the IV must not repeat under one key; the
		// sequence number never does within an SA.
		iv = binary.BigEndian.AppendUint64(nil, uint64(s.seq))
	} else {
		iv = randBytes(s.c.ivLen())
	}
	return s.c.seal(hdr, iv, pt), true
}

// replayOK reports whether seq is new and within the window, before the
// packet is authenticated (§3.4.3).
func (s *espSA) replayOK(seq uint32) bool {
	if seq == 0 {
		return false
	}
	if seq > s.top {
		return true
	}
	d := s.top - seq
	return d < replayWindow && s.window&(1<<d) == 0
}

// replayMark records an authenticated sequence number.
func (s *espSA) replayMark(seq uint32) {
	if seq > s.top {
		d := seq - s.top
		if d >= replayWindow {
			s.window = 1
		} else {
			s.window = s.window<<d | 1
		}
		s.top = seq
		return
	}
	s.window |= 1 << (s.top - seq)
}

// open checks and decrypts an ESP packet of this SA, returning the inner
// packet.
func (s *espSA) open(pkt []byte) ([]byte, error) {
	if len(pkt) < 8 {
		return nil, errMalformed
	}
	seq := binary.BigEndian.Uint32(pkt[4:])
	if !s.replayOK(seq) {
		return nil, errReplay
	}
	pt, err := s.c.open(pkt, 8)
	if err != nil {
		return nil, err
	}
	if len(pt) < 2 {
		return nil, errESPPadding
	}
	padLen, next := int(pt[len(pt)-2]), pt[len(pt)-1]
	if padLen+2 > len(pt) {
		return nil, errESPPadding
	}
	s.replayMark(seq)
	if next != nextHeaderIPv4 {
		// A dummy packet (next header 59, §2.6) or a protocol this tunnel
		// does not carry: authenticated, but nothing to deliver.
		return nil, nil
	}
	return pt[:len(pt)-2-padLen], nil
}

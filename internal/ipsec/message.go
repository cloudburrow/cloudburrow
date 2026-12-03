package ipsec

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// Exchange types (RFC 7296 §3.1).
const (
	exchIKESAInit     = 34
	exchIKEAuth       = 35
	exchCreateChildSA = 36
	exchInformational = 37
)

// Header flags (RFC 7296 §3.1).
const (
	flagInitiator = 0x08
	flagResponse  = 0x20
)

// Payload types (RFC 7296 §3.2).
const (
	plNone   = 0
	plSA     = 33
	plKE     = 34
	plIDi    = 35
	plIDr    = 36
	plAUTH   = 39
	plNonce  = 40
	plNotify = 41
	plDelete = 42
	plTSi    = 44
	plTSr    = 45
	plSK     = 46
)

// Protocol IDs (RFC 7296 §3.3.1).
const (
	protoIKE = 1
	protoESP = 3
)

// Transform types (RFC 7296 §3.3.2).
const (
	trENCR  = 1
	trPRF   = 2
	trINTEG = 3
	trDH    = 4
	trESN   = 5
)

// Notify message types (RFC 7296 §3.10.1).
const (
	nUnsupportedCriticalPayload = 1
	nInvalidSyntax              = 7
	nNoProposalChosen           = 14
	nInvalidKEPayload           = 17
	nAuthenticationFailed       = 24
	nNoAdditionalSAs            = 35
	nTSUnacceptable             = 38
	nInitialContact             = 16384
	nNATDetectionSourceIP       = 16388
	nNATDetectionDestinationIP  = 16389
	nCookie                     = 16390
)

var notifyNames = map[uint16]string{
	nUnsupportedCriticalPayload: "UNSUPPORTED_CRITICAL_PAYLOAD",
	4:                           "INVALID_IKE_SPI",
	5:                           "INVALID_MAJOR_VERSION",
	nInvalidSyntax:              "INVALID_SYNTAX",
	9:                           "INVALID_MESSAGE_ID",
	11:                          "INVALID_SPI",
	nNoProposalChosen:           "NO_PROPOSAL_CHOSEN",
	nInvalidKEPayload:           "INVALID_KE_PAYLOAD",
	nAuthenticationFailed:       "AUTHENTICATION_FAILED",
	34:                          "SINGLE_PAIR_REQUIRED",
	nNoAdditionalSAs:            "NO_ADDITIONAL_SAS",
	36:                          "INTERNAL_ADDRESS_FAILURE",
	37:                          "FAILED_CP_REQUIRED",
	nTSUnacceptable:             "TS_UNACCEPTABLE",
	39:                          "INVALID_SELECTORS",
	43:                          "TEMPORARY_FAILURE",
	44:                          "CHILD_SA_NOT_FOUND",
}

func notifyName(t uint16) string {
	if s, ok := notifyNames[t]; ok {
		return s
	}
	return fmt.Sprintf("notify %d", t)
}

const (
	idIPv4Addr       = 1  // ID_IPV4_ADDR (RFC 7296 §3.5)
	authSharedKeyMIC = 2  // Shared Key Message Integrity Code (§3.8)
	tsIPv4AddrRange  = 7  // TS_IPV4_ADDR_RANGE (§3.13.1)
	headerLen        = 28 // the IKE header (§3.1)
)

var errMalformed = errors.New("malformed IKE message")

func u32(b []byte) uint32       { return binary.BigEndian.Uint32(b) }
func putU32(b []byte, v uint32) { binary.BigEndian.PutUint32(b, v) }

// header is the fixed IKE header.
type header struct {
	spiI, spiR uint64
	next       byte
	version    byte
	exch       byte
	flags      byte
	id         uint32
	length     uint32
}

func (h header) response() bool  { return h.flags&flagResponse != 0 }
func (h header) initiator() bool { return h.flags&flagInitiator != 0 }

func parseHeader(b []byte) (header, error) {
	if len(b) < headerLen {
		return header{}, errMalformed
	}
	h := header{
		spiI:    binary.BigEndian.Uint64(b[0:]),
		spiR:    binary.BigEndian.Uint64(b[8:]),
		next:    b[16],
		version: b[17],
		exch:    b[18],
		flags:   b[19],
		id:      u32(b[20:]),
		length:  u32(b[24:]),
	}
	if int(h.length) != len(b) {
		return header{}, errMalformed
	}
	return h, nil
}

func (h header) appendTo(b []byte) []byte {
	b = binary.BigEndian.AppendUint64(b, h.spiI)
	b = binary.BigEndian.AppendUint64(b, h.spiR)
	b = append(b, h.next, 0x20, h.exch, h.flags)
	b = binary.BigEndian.AppendUint32(b, h.id)
	return binary.BigEndian.AppendUint32(b, h.length)
}

// payload is one payload of a message: its type and body (what follows
// the generic payload header, §3.2).
type payload struct {
	typ      byte
	critical bool
	body     []byte
}

// encodePayloads chains payloads, returning the first one's type.
func encodePayloads(ps []payload) (first byte, b []byte) {
	for i, p := range ps {
		next := byte(plNone)
		if i+1 < len(ps) {
			next = ps[i+1].typ
		}
		flags := byte(0)
		if p.critical {
			flags = 0x80
		}
		b = append(b, next, flags)
		b = binary.BigEndian.AppendUint16(b, uint16(4+len(p.body)))
		b = append(b, p.body...)
	}
	if len(ps) == 0 {
		return plNone, b
	}
	return ps[0].typ, b
}

// parsePayloads walks a payload chain. An SK payload ends the chain (it
// must be the last payload, §3.14); its offset in b is returned so that
// the caller can authenticate the bytes in front of it.
func parsePayloads(first byte, b []byte) (ps []payload, skOff int, err error) {
	skOff = -1
	next, off := first, 0
	for next != plNone {
		if len(b)-off < 4 {
			return nil, -1, errMalformed
		}
		n := int(binary.BigEndian.Uint16(b[off+2:]))
		if n < 4 || off+n > len(b) {
			return nil, -1, errMalformed
		}
		p := payload{typ: next, critical: b[off+1]&0x80 != 0, body: b[off+4 : off+n]}
		if next == plSK {
			// The SK header's next payload is the first inner payload's
			// type; keep it in front of the body.
			p.body = b[off : off+n]
			ps = append(ps, p)
			if off+n != len(b) {
				return nil, -1, errMalformed
			}
			return ps, off, nil
		}
		ps = append(ps, p)
		next = b[off]
		off += n
	}
	if off != len(b) {
		return nil, -1, errMalformed
	}
	return ps, -1, nil
}

// find returns the first payload of type t.
func find(ps []payload, t byte) *payload {
	for i := range ps {
		if ps[i].typ == t {
			return &ps[i]
		}
	}
	return nil
}

// transform is one transform of a proposal; keyBits is the Key Length
// attribute (0 when absent).
type transform struct {
	typ     byte
	id      uint16
	keyBits uint16
}

// saProposal is one proposal substructure of an SA payload (§3.3.1).
type saProposal struct {
	num        byte
	proto      byte
	spi        []byte
	transforms []transform
}

func encodeSA(props []saProposal) []byte {
	var b []byte
	for i, p := range props {
		last := byte(0)
		if i+1 < len(props) {
			last = 2
		}
		var tb []byte
		for j, t := range p.transforms {
			tl := byte(0)
			if j+1 < len(p.transforms) {
				tl = 3
			}
			n := 8
			if t.keyBits != 0 {
				n += 4
			}
			tb = append(tb, tl, 0)
			tb = binary.BigEndian.AppendUint16(tb, uint16(n))
			tb = append(tb, t.typ, 0)
			tb = binary.BigEndian.AppendUint16(tb, t.id)
			if t.keyBits != 0 {
				// Key Length attribute, TV format (§3.3.5).
				tb = append(tb, 0x80, 14)
				tb = binary.BigEndian.AppendUint16(tb, t.keyBits)
			}
		}
		b = append(b, last, 0)
		b = binary.BigEndian.AppendUint16(b, uint16(8+len(p.spi)+len(tb)))
		b = append(b, p.num, p.proto, byte(len(p.spi)), byte(len(p.transforms)))
		b = append(b, p.spi...)
		b = append(b, tb...)
	}
	return b
}

func parseSA(b []byte) ([]saProposal, error) {
	var props []saProposal
	for len(b) > 0 {
		if len(b) < 8 {
			return nil, errMalformed
		}
		n := int(binary.BigEndian.Uint16(b[2:]))
		if n < 8 || n > len(b) {
			return nil, errMalformed
		}
		p := saProposal{num: b[4], proto: b[5]}
		spiLen, nt := int(b[6]), int(b[7])
		if 8+spiLen > n {
			return nil, errMalformed
		}
		p.spi = b[8 : 8+spiLen]
		tb := b[8+spiLen : n]
		for i := 0; i < nt; i++ {
			if len(tb) < 8 {
				return nil, errMalformed
			}
			tn := int(binary.BigEndian.Uint16(tb[2:]))
			if tn < 8 || tn > len(tb) {
				return nil, errMalformed
			}
			t := transform{typ: tb[4], id: binary.BigEndian.Uint16(tb[6:])}
			attrs := tb[8:tn]
			for len(attrs) >= 4 {
				typ := binary.BigEndian.Uint16(attrs)
				if typ&0x8000 != 0 {
					if typ&0x7fff == 14 {
						t.keyBits = binary.BigEndian.Uint16(attrs[2:])
					}
					attrs = attrs[4:]
					continue
				}
				// A TLV attribute: none are defined for IKEv2; skip it.
				al := int(binary.BigEndian.Uint16(attrs[2:]))
				if 4+al > len(attrs) {
					return nil, errMalformed
				}
				attrs = attrs[4+al:]
			}
			p.transforms = append(p.transforms, t)
			tb = tb[tn:]
		}
		props = append(props, p)
		last := b[0]
		b = b[n:]
		if last == 0 {
			break
		}
	}
	return props, nil
}

func ikeTransforms(p ikeProposal) []transform {
	ts := []transform{{trENCR, p.encr, uint16(p.keyLen * 8)}, {trPRF, p.prf, 0}}
	if p.integ != integNone {
		ts = append(ts, transform{trINTEG, p.integ, 0})
	}
	return append(ts, transform{trDH, p.dh, 0})
}

func espTransforms(p espProposal) []transform {
	ts := []transform{{trENCR, p.encr, uint16(p.keyLen * 8)}}
	if p.integ != integNone {
		ts = append(ts, transform{trINTEG, p.integ, 0})
	}
	return append(ts, transform{trESN, esnNone, 0})
}

// offers reports whether a received proposal offers transform t, where an
// absent INTEG transform equals INTEG NONE and an absent ESN equals "no
// extended sequence numbers".
func (p saProposal) offers(t transform) bool {
	seen := false
	for _, u := range p.transforms {
		if u.typ != t.typ {
			continue
		}
		seen = true
		if u.id == t.id && u.keyBits == t.keyBits {
			return true
		}
	}
	return !seen && (t.typ == trINTEG && t.id == integNone || t.typ == trESN && t.id == esnNone)
}

// knownTypes reports whether every transform type of p is one that ours
// fixes; a proposal that also demands, say, a DH group for ESP cannot be
// accepted by picking only some of its types.
func (p saProposal) knownTypes(ours []transform) bool {
	for _, u := range p.transforms {
		ok := false
		for _, t := range ours {
			if t.typ == u.typ {
				ok = true
				break
			}
		}
		if !ok && !(u.typ == trINTEG && u.id == integNone) {
			return false
		}
	}
	return true
}

func (p saProposal) accepts(ours []transform) bool {
	for _, t := range ours {
		if !p.offers(t) {
			return false
		}
	}
	return p.knownTypes(ours)
}

// pickIKE returns the first of the peer's proposals that one of ours
// accepts (RFC 7296 §2.7: the responder picks one of the initiator's).
func pickIKE(theirs []saProposal, ours []ikeProposal) (saProposal, ikeProposal, bool) {
	for _, p := range theirs {
		if p.proto != protoIKE {
			continue
		}
		for _, q := range ours {
			if p.accepts(ikeTransforms(q)) {
				return p, q, true
			}
		}
	}
	return saProposal{}, ikeProposal{}, false
}

func pickESP(theirs []saProposal, ours []espProposal) (saProposal, espProposal, bool) {
	for _, p := range theirs {
		if p.proto != protoESP || len(p.spi) != 4 {
			continue
		}
		for _, q := range ours {
			if p.accepts(espTransforms(q)) {
				return p, q, true
			}
		}
	}
	return saProposal{}, espProposal{}, false
}

func encodeKE(group uint16, data []byte) []byte {
	b := binary.BigEndian.AppendUint16(nil, group)
	return append(append(b, 0, 0), data...)
}

func parseKE(b []byte) (uint16, []byte, error) {
	if len(b) < 4 {
		return 0, nil, errMalformed
	}
	return binary.BigEndian.Uint16(b), b[4:], nil
}

// notify is a parsed Notify payload (§3.10).
type notify struct {
	proto byte
	spi   []byte
	typ   uint16
	data  []byte
}

func encodeNotify(n notify) []byte {
	b := []byte{n.proto, byte(len(n.spi))}
	b = binary.BigEndian.AppendUint16(b, n.typ)
	b = append(b, n.spi...)
	return append(b, n.data...)
}

func parseNotify(b []byte) (notify, error) {
	if len(b) < 4 || 4+int(b[1]) > len(b) {
		return notify{}, errMalformed
	}
	s := int(b[1])
	return notify{proto: b[0], spi: b[4 : 4+s], typ: binary.BigEndian.Uint16(b[2:]), data: b[4+s:]}, nil
}

func notifyPayload(typ uint16, data []byte) payload {
	return payload{typ: plNotify, body: encodeNotify(notify{typ: typ, data: data})}
}

// notifies returns every Notify payload of ps.
func notifies(ps []payload) []notify {
	var out []notify
	for _, p := range ps {
		if p.typ != plNotify {
			continue
		}
		if n, err := parseNotify(p.body); err == nil {
			out = append(out, n)
		}
	}
	return out
}

// errorNotify returns the first error-type notify (types below 16384,
// §3.10.1), if any.
func errorNotify(ps []payload) (notify, bool) {
	for _, n := range notifies(ps) {
		if n.typ < 16384 {
			return n, true
		}
	}
	return notify{}, false
}

func encodeID(addr [4]byte) []byte { return append([]byte{idIPv4Addr, 0, 0, 0}, addr[:]...) }

func encodeTS(rs []tsRange) []byte {
	b := []byte{byte(len(rs)), 0, 0, 0}
	for _, r := range rs {
		b = append(b, tsIPv4AddrRange, 0, 0, 16, 0, 0, 0xff, 0xff)
		b = binary.BigEndian.AppendUint32(b, r.start)
		b = binary.BigEndian.AppendUint32(b, r.end)
	}
	return b
}

// parseTSPayload reads a TSi or TSr body. Only whole-protocol, all-port
// IPv4 ranges are accepted: a selector narrowed to a protocol or port can
// never equal the configured CIDRs, so it is reported as such.
func parseTSPayload(b []byte) ([]tsRange, error) {
	if len(b) < 4 {
		return nil, errMalformed
	}
	n := int(b[0])
	b = b[4:]
	var out []tsRange
	for i := 0; i < n; i++ {
		if len(b) < 4 {
			return nil, errMalformed
		}
		l := int(binary.BigEndian.Uint16(b[2:]))
		if l < 8 || l > len(b) {
			return nil, errMalformed
		}
		if b[0] != tsIPv4AddrRange || l != 16 || b[1] != 0 || binary.BigEndian.Uint16(b[4:]) != 0 || binary.BigEndian.Uint16(b[6:]) != 0xffff {
			return nil, errors.New("unsupported traffic selector")
		}
		out = append(out, tsRange{u32(b[8:]), u32(b[12:])})
		b = b[l:]
	}
	return out, nil
}

func encodeDelete(proto byte, spis [][]byte) []byte {
	size := 0
	if len(spis) > 0 {
		size = len(spis[0])
	}
	b := []byte{proto, byte(size)}
	b = binary.BigEndian.AppendUint16(b, uint16(len(spis)))
	for _, s := range spis {
		b = append(b, s...)
	}
	return b
}

type deletion struct {
	proto byte
	spis  [][]byte
}

func parseDelete(b []byte) (deletion, error) {
	if len(b) < 4 {
		return deletion{}, errMalformed
	}
	d := deletion{proto: b[0]}
	size, n := int(b[1]), int(binary.BigEndian.Uint16(b[2:]))
	if len(b) != 4+size*n {
		return deletion{}, errMalformed
	}
	for i := 0; i < n; i++ {
		d.spis = append(d.spis, b[4+i*size:4+(i+1)*size])
	}
	return d, nil
}

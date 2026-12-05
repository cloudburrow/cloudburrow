package ipsec

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"time"
)

// startIKE begins a new IKE SA for an initiator tunnel with IKE_SA_INIT
// (RFC 7296 §1.2). group is the DH group of the KE payload; 0 means the
// first proposal's. asNext makes the SA the replacement of the tunnel's
// established one.
func (d *Daemon) startIKE(t *tunnel, now time.Time, group uint16, asNext bool) {
	if group == 0 {
		group = t.set.ike[0].dh
	}
	dh, err := newDHKey(group)
	if err != nil {
		d.setStatus(t, StatusNegotiationFailure, err.Error())
		t.nextAttempt = now.Add(d.tm.retry)
		return
	}
	sa := &ikeSA{
		t:         t,
		initiator: true,
		spiI:      d.newSPI(),
		dhGroup:   group,
		dh:        dh,
		ni:        randBytes(32),
		sock:      sockIKE,
		peer:      t.set.remote,
		created:   now,
		lastRecv:  now,
		asNext:    asNext,
	}
	if t.set.remote.Port == d.nattPort {
		// A peer reached on its NAT-T port directly: IKE starts there,
		// with the non-ESP marker (RFC 7296 §2.23).
		sa.sock = sockNATT
	}
	var props []saProposal
	for i, p := range t.set.ike {
		props = append(props, saProposal{num: byte(i + 1), proto: protoIKE, transforms: ikeTransforms(p)})
	}
	sa.initPl = []payload{
		{typ: plSA, body: encodeSA(props)},
		{typ: plKE, body: encodeKE(group, dh.public())},
		{typ: plNonce, body: sa.ni},
		notifyPayload(nNATDetectionSourceIP, natHash(sa.spiI, 0, d.localAddr(sa.sock, t))),
		notifyPayload(nNATDetectionDestinationIP, natHash(sa.spiI, 0, sa.peer)),
	}
	sa.msg1 = plainMessage(sa.spiI, 0, exchIKESAInit, flagInitiator, 0, sa.initPl)
	d.sas[sa.spiI] = sa
	if asNext {
		t.next = sa
	} else {
		t.sa = sa
	}
	t.nextAttempt = now.Add(d.tm.retry)
	d.sendRequest(sa, sa.msg1, reqInit, now)
}

// localAddr is this end's address for the NAT detection hash: the
// socket's address when it is bound to one, else the tunnel's local ID.
func (d *Daemon) localAddr(kind sockKind, t *tunnel) *net.UDPAddr {
	a := d.socketAddr(kind)
	if a == nil {
		return &net.UDPAddr{IP: net.IP(t.set.localID[:]), Port: d.ikePort}
	}
	if a.IP == nil || a.IP.IsUnspecified() {
		return &net.UDPAddr{IP: net.IP(t.set.localID[:]), Port: a.Port}
	}
	return a
}

// socketAddr is the local address of a socket, nil when it is not UDP.
func (d *Daemon) socketAddr(kind sockKind) *net.UDPAddr {
	c := d.ike
	if kind == sockNATT {
		c = d.natt
	}
	a, _ := c.LocalAddr().(*net.UDPAddr)
	return a
}

// natHash is a NAT_DETECTION_*_IP notification's data: SHA-1(SPIi | SPIr
// | IP | Port) (RFC 7296 §2.23). This daemon always encapsulates, so the
// hashes are sent for the peer's benefit and not checked.
func natHash(spiI, spiR uint64, a *net.UDPAddr) []byte {
	h := sha1.New()
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], spiI)
	h.Write(b[:])
	binary.BigEndian.PutUint64(b[:], spiR)
	h.Write(b[:])
	if a != nil {
		if ip4 := a.IP.To4(); ip4 != nil {
			h.Write(ip4)
		} else {
			h.Write(a.IP)
		}
		h.Write([]byte{byte(a.Port >> 8), byte(a.Port)})
	}
	return h.Sum(nil)
}

// plainMessage builds an unencrypted message (IKE_SA_INIT).
func plainMessage(spiI, spiR uint64, exch, flags byte, id uint32, ps []payload) []byte {
	first, body := encodePayloads(ps)
	h := header{spiI: spiI, spiR: spiR, next: first, exch: exch, flags: flags, id: id, length: uint32(headerLen + len(body))}
	return append(h.appendTo(nil), body...)
}

// encrypt builds a message whose payloads travel in an SK payload
// (RFC 7296 §3.14; RFC 5282 for AES-GCM).
func (d *Daemon) encrypt(sa *ikeSA, exch byte, id uint32, response bool, ps []payload) []byte {
	first, inner := encodePayloads(ps)
	c := sa.out
	bl := c.blockLen()
	padLen := (bl - (len(inner)+1)%bl) % bl
	pt := make([]byte, 0, len(inner)+padLen+1)
	pt = append(pt, inner...)
	pt = append(pt, make([]byte, padLen)...)
	pt = append(pt, byte(padLen))
	var iv []byte
	if c.aead != nil {
		// RFC 5282 §3.1: the IV must not repeat under one key; a counter
		// guarantees that.
		sa.ivCount++
		iv = binary.BigEndian.AppendUint64(nil, sa.ivCount)
	} else {
		iv = randBytes(c.ivLen())
	}
	skLen := 4 + len(iv) + len(pt) + c.icvLen()
	flags := byte(0)
	if sa.initiator {
		flags |= flagInitiator
	}
	if response {
		flags |= flagResponse
	}
	h := header{spiI: sa.spiI, spiR: sa.spiR, next: plSK, exch: exch, flags: flags, id: id, length: uint32(headerLen + skLen)}
	dst := h.appendTo(make([]byte, 0, headerLen+skLen))
	dst = append(dst, first, 0, byte(skLen>>8), byte(skLen))
	return c.seal(dst, iv, pt)
}

// decrypt authenticates and opens a message's SK payload, which starts at
// skOff in the payload area, returning the inner payloads.
func (d *Daemon) decrypt(sa *ikeSA, raw []byte, skOff int) ([]payload, error) {
	if skOff < 0 || sa.in == nil {
		return nil, errors.New("no SK payload")
	}
	abs := headerLen + skOff
	pt, err := sa.in.open(raw, abs+4)
	if err != nil {
		return nil, err
	}
	if len(pt) < 1 || int(pt[len(pt)-1])+1 > len(pt) {
		return nil, errMalformed
	}
	inner := pt[:len(pt)-1-int(pt[len(pt)-1])]
	ps, sk, err := parsePayloads(raw[abs], inner)
	if err != nil {
		return nil, err
	}
	if sk >= 0 {
		return nil, errMalformed
	}
	return ps, nil
}

// deriveKeys computes SKEYSEED and the SK_* keys (RFC 7296 §2.14).
func (d *Daemon) deriveKeys(sa *ikeSA, shared []byte) error {
	prf, err := prfFor(sa.prop.prf)
	if err != nil {
		return err
	}
	sa.prf = prf
	nonces := append(append([]byte(nil), sa.ni...), sa.nr...)
	skeyseed := prf.sum(nonces, shared)
	seed := append([]byte(nil), nonces...)
	seed = binary.BigEndian.AppendUint64(seed, sa.spiI)
	seed = binary.BigEndian.AppendUint64(seed, sa.spiR)
	el, il := encrKeyLen(sa.prop.encr, sa.prop.keyLen), integKeyLen(sa.prop.integ)
	km := prf.plus(skeyseed, seed, 3*prf.size+2*il+2*el)
	take := func(n int) []byte {
		k := km[:n]
		km = km[n:]
		return k
	}
	sa.skD = take(prf.size)
	ai, ar := take(il), take(il)
	ei, er := take(el), take(el)
	sa.skPi, sa.skPr = take(prf.size), take(prf.size)
	ci, err := newCryptor(sa.prop.encr, ei, ai)
	if err != nil {
		return err
	}
	cr, err := newCryptor(sa.prop.encr, er, ar)
	if err != nil {
		return err
	}
	if sa.initiator {
		sa.out, sa.in = ci, cr
	} else {
		sa.out, sa.in = cr, ci
	}
	return nil
}

// authData is the AUTH payload data for a pre-shared key (RFC 7296
// §2.15): prf(prf(Shared Secret, "Key Pad for IKEv2"), <SignedOctets>),
// where the signed octets are the signer's IKE_SA_INIT message, the
// other side's nonce and prf(SK_p, the signer's ID payload body).
func authData(sa *ikeSA, psk string, ofInitiator bool, idBody []byte) []byte {
	var octets []byte
	if ofInitiator {
		octets = append(append(append(octets, sa.msg1...), sa.nr...), sa.prf.sum(sa.skPi, idBody)...)
	} else {
		octets = append(append(append(octets, sa.msg2...), sa.ni...), sa.prf.sum(sa.skPr, idBody)...)
	}
	return sa.prf.sum(sa.prf.sum([]byte(psk), []byte("Key Pad for IKEv2")), octets)
}

func authPayload(data []byte) payload {
	return payload{typ: plAUTH, body: append([]byte{authSharedKeyMIC, 0, 0, 0}, data...)}
}

func verifyAuth(p *payload, want []byte) bool {
	return p != nil && len(p.body) > 4 && p.body[0] == authSharedKeyMIC && hmac.Equal(p.body[4:], want)
}

// idIs reports whether an ID payload body is ID_IPV4_ADDR addr.
func idIs(body []byte, addr [4]byte) bool {
	return len(body) == 8 && body[0] == idIPv4Addr && [4]byte(body[4:8]) == addr
}

func idString(body []byte) string {
	if len(body) == 8 && body[0] == idIPv4Addr {
		return net.IP(body[4:8]).String()
	}
	if len(body) >= 4 {
		return fmt.Sprintf("ID type %d %q", body[0], body[4:])
	}
	return "an empty ID"
}

// makeChild derives a CHILD SA's keys: KEYMAT = prf+(SK_d, Ni | Nr), the
// initiator-to-responder keys first, each direction's encryption key
// before its integrity key (RFC 7296 §2.17).
func (d *Daemon) makeChild(sa *ikeSA, p espProposal, inSPI, outSPI uint32, now time.Time) (*child, error) {
	el, il := encrKeyLen(p.encr, p.keyLen), integKeyLen(p.integ)
	km := sa.prf.plus(sa.skD, append(append([]byte(nil), sa.ni...), sa.nr...), 2*(el+il))
	i2r, r2i := km[:el+il], km[el+il:]
	inKeys, outKeys := r2i, i2r
	if !sa.initiator {
		inKeys, outKeys = i2r, r2i
	}
	in, err := newESPSA(inSPI, p, inKeys[:el], inKeys[el:])
	if err != nil {
		return nil, err
	}
	out, err := newESPSA(outSPI, p, outKeys[:el], outKeys[el:])
	if err != nil {
		return nil, err
	}
	return &child{prop: p, in: in, out: out, created: now}, nil
}

// ikeMessage handles one IKE message.
func (d *Daemon) ikeMessage(kind sockKind, raw []byte, addr *net.UDPAddr) {
	h, err := parseHeader(raw)
	if err != nil || h.version>>4 != 2 {
		return
	}
	ps, skOff, err := parsePayloads(h.next, raw[headerLen:])
	if err != nil {
		if !h.response() && h.exch == exchIKESAInit {
			d.send(kind, d.rx, addr, plainMessage(h.spiI, 0, exchIKESAInit, flagResponse, h.id, []payload{notifyPayload(nInvalidSyntax, nil)}))
		}
		return
	}
	now := d.now()
	if h.exch == exchIKESAInit {
		if h.response() {
			if sa := d.sas[h.spiI]; sa != nil && sa.initiator && sa.state == stInitSent && !h.initiator() {
				d.initResponse(sa, h, ps, raw, addr, now)
			}
		} else if h.initiator() {
			d.initRequest(kind, addr, h, ps, raw, now)
		}
		return
	}
	local := h.spiI
	if h.initiator() {
		local = h.spiR
	}
	sa := d.sas[local]
	if sa == nil || sa.initiator == h.initiator() || sa.spiI != h.spiI || sa.spiR != h.spiR || sa.in == nil {
		return
	}
	if h.response() {
		d.saResponse(sa, kind, addr, h, raw, skOff, now)
	} else {
		d.saRequest(sa, kind, addr, h, raw, skOff, now)
	}
}

// initRequest answers an IKE_SA_INIT request as the responder.
func (d *Daemon) initRequest(kind sockKind, addr *net.UDPAddr, h header, ps []payload, raw []byte, now time.Time) {
	if h.spiR != 0 || h.id != 0 {
		return
	}
	key := halfOpenKey{h.spiI, addr.String()}
	if sa := d.halfOpen[key]; sa != nil {
		// A retransmission: answer it with the same response.
		d.send(kind, d.rx, addr, sa.msg2)
		return
	}
	refuse := func(n uint16, data []byte) {
		d.send(kind, d.rx, addr, plainMessage(h.spiI, 0, exchIKESAInit, flagResponse, 0, []payload{notifyPayload(n, data)}))
	}
	sap, kep, np := find(ps, plSA), find(ps, plKE), find(ps, plNonce)
	if sap == nil || kep == nil || np == nil || len(np.body) < 16 || len(np.body) > 256 {
		refuse(nInvalidSyntax, nil)
		return
	}
	props, err := parseSA(sap.body)
	if err != nil {
		refuse(nInvalidSyntax, nil)
		return
	}
	// The tunnel is not known before IKE_AUTH carries the IDs, so the
	// proposals of every tunnel are acceptable here; IKE_AUTH then checks
	// the chosen one against the identified tunnel's list.
	var own []ikeProposal
	for _, t := range d.sortedTunnels() {
		for _, p := range t.set.ike {
			dup := false
			for _, q := range own {
				dup = dup || q.same(p)
			}
			if !dup {
				own = append(own, p)
			}
		}
	}
	chosen, q, ok := pickIKE(props, own)
	if !ok {
		d.logf("IKE_SA_INIT from %s: no acceptable proposal", addr)
		refuse(nNoProposalChosen, nil)
		d.markBySource(addr, StatusNegotiationFailure, "IKE_SA_INIT: no proposal chosen (no common IKE proposal)")
		return
	}
	group, ke, err := parseKE(kep.body)
	if err != nil {
		refuse(nInvalidSyntax, nil)
		return
	}
	if group != q.dh {
		// RFC 7296 §1.2: name the group the chosen proposal needs, and
		// the initiator retries with it.
		refuse(nInvalidKEPayload, []byte{byte(q.dh >> 8), byte(q.dh)})
		return
	}
	if len(ke) != dhPublicLen(group) {
		refuse(nInvalidSyntax, nil)
		return
	}
	dh, err := newDHKey(group)
	if err != nil {
		refuse(nNoProposalChosen, nil)
		return
	}
	shared, err := dh.shared(ke)
	if err != nil {
		refuse(nInvalidSyntax, nil)
		return
	}
	sa := &ikeSA{
		spiI:       h.spiI,
		spiR:       d.newSPI(),
		state:      stInitDone,
		prop:       q,
		dhGroup:    group,
		ni:         append([]byte(nil), np.body...),
		nr:         randBytes(32),
		sock:       kind,
		peer:       addr,
		local:      d.rx,
		peerNextID: 1,
		created:    now,
		lastRecv:   now,
		expireAt:   now.Add(d.tm.grace),
		halfOpen:   key,
	}
	if err := d.deriveKeys(sa, shared); err != nil {
		refuse(nNoProposalChosen, nil)
		return
	}
	reply := []payload{
		{typ: plSA, body: encodeSA([]saProposal{{num: chosen.num, proto: protoIKE, transforms: ikeTransforms(q)}})},
		{typ: plKE, body: encodeKE(group, dh.public())},
		{typ: plNonce, body: sa.nr},
		notifyPayload(nNATDetectionSourceIP, natHash(sa.spiI, sa.spiR, d.socketAddr(kind))),
		notifyPayload(nNATDetectionDestinationIP, natHash(sa.spiI, sa.spiR, addr)),
	}
	sa.msg1 = raw
	sa.msg2 = plainMessage(sa.spiI, sa.spiR, exchIKESAInit, flagResponse, 0, reply)
	d.sas[sa.spiR] = sa
	d.halfOpen[key] = sa
	d.send(kind, d.rx, addr, sa.msg2)
}

// markBySource marks the tunnel an unauthenticated IKE_SA_INIT most
// likely came for, when exactly one tunnel's peer address or ID is the
// sender's address.
func (d *Daemon) markBySource(addr *net.UDPAddr, status, detail string) {
	var match *tunnel
	for _, t := range d.tunnels {
		ip := addr.IP.To4()
		if ip == nil {
			continue
		}
		if (t.set.remote != nil && t.set.remote.IP.Equal(ip)) || [4]byte(ip) == t.set.remoteID {
			if match != nil {
				return
			}
			match = t
		}
	}
	if match != nil && (match.sa == nil || match.sa.state != stEstablished) {
		d.setStatus(match, status, detail)
	}
}

// failAttempt ends an initiator's negotiation with a status, and retries
// after the retry interval.
func (d *Daemon) failAttempt(sa *ikeSA, status, detail string, now time.Time) {
	t := sa.t
	wasNext := t.next == sa
	d.removeSA(sa)
	if wasNext {
		d.logf("tunnel %s: reauthentication failed: %s", t.cfg.Name, detail)
		t.nextRekey = now.Add(d.tm.retry)
		return
	}
	d.setStatus(t, status, detail)
	t.nextAttempt = now.Add(d.tm.retry)
}

// initResponse handles the responder's IKE_SA_INIT answer and sends
// IKE_AUTH.
func (d *Daemon) initResponse(sa *ikeSA, h header, ps []payload, raw []byte, addr *net.UDPAddr, now time.Time) {
	t := sa.t
	if sa.req == nil || h.id != 0 {
		return
	}
	for _, n := range notifies(ps) {
		if n.typ == nCookie && len(n.data) >= 1 && len(n.data) <= 64 {
			// RFC 7296 §2.6: resend IKE_SA_INIT with the cookie first.
			pl := append([]payload{notifyPayload(nCookie, append([]byte(nil), n.data...))}, sa.initPl...)
			sa.msg1 = plainMessage(sa.spiI, 0, exchIKESAInit, flagInitiator, 0, pl)
			d.sendRequest(sa, sa.msg1, reqInit, now)
			return
		}
	}
	if n, ok := errorNotify(ps); ok {
		if n.typ == nInvalidKEPayload && len(n.data) == 2 {
			g := binary.BigEndian.Uint16(n.data)
			offered := false
			for _, p := range t.set.ike {
				offered = offered || p.dh == g
			}
			if offered && g != sa.dhGroup {
				d.logf("tunnel %s: peer asked for DH group %d", t.cfg.Name, g)
				asNext := sa.asNext
				d.removeSA(sa)
				d.startIKE(t, now, g, asNext)
				return
			}
		}
		d.failAttempt(sa, StatusNegotiationFailure, "IKE_SA_INIT: peer answered "+notifyName(n.typ), now)
		return
	}
	bad := func(why string) { d.failAttempt(sa, StatusNegotiationFailure, "IKE_SA_INIT: "+why, now) }
	sap, kep, np := find(ps, plSA), find(ps, plKE), find(ps, plNonce)
	if sap == nil || kep == nil || np == nil || h.spiR == 0 || len(np.body) < 16 || len(np.body) > 256 {
		bad("malformed response")
		return
	}
	props, err := parseSA(sap.body)
	if err != nil || len(props) != 1 {
		bad("malformed SA payload in the response")
		return
	}
	var prop ikeProposal
	found := false
	for _, q := range t.set.ike {
		if q.dh == sa.dhGroup && props[0].proto == protoIKE && props[0].accepts(ikeTransforms(q)) && len(props[0].transforms) == len(ikeTransforms(q)) {
			prop, found = q, true
			break
		}
	}
	if !found {
		bad("peer chose a proposal that was not offered")
		return
	}
	group, ke, err := parseKE(kep.body)
	if err != nil || group != sa.dhGroup || len(ke) != dhPublicLen(group) {
		bad("bad KE payload in the response")
		return
	}
	shared, err := sa.dh.shared(ke)
	if err != nil {
		bad("bad KE payload in the response: " + err.Error())
		return
	}
	sa.prop = prop
	sa.nr = append([]byte(nil), np.body...)
	sa.spiR = h.spiR
	sa.msg2 = raw
	if err := d.deriveKeys(sa, shared); err != nil {
		bad(err.Error())
		return
	}
	sa.dh = nil
	sa.req = nil
	sa.nextID = 1
	// NAT traversal (RFC 7296 §2.23, RFC 3948): move to the NAT-T port
	// right after IKE_SA_INIT whether or not the NAT detection hashes show
	// a NAT. Forced encapsulation keeps one code path for IKE and ESP,
	// and the Cloud VPN pods reach the on-premises router through the kind
	// node's masquerade, which is a NAT the hashes would find anyway.
	sa.sock = sockNATT
	sa.peer = &net.UDPAddr{IP: addr.IP, Port: d.nattPort}
	sa.inSPI = d.newESPSPI()

	idI := encodeID(t.set.localID)
	var espProps []saProposal
	spi := binary.BigEndian.AppendUint32(nil, sa.inSPI)
	for i, p := range t.set.esp {
		espProps = append(espProps, saProposal{num: byte(i + 1), proto: protoESP, spi: spi, transforms: espTransforms(p)})
	}
	pl := []payload{{typ: plIDi, body: idI}}
	if !sa.asNext {
		pl = append(pl, notifyPayload(nInitialContact, nil))
	}
	pl = append(pl,
		payload{typ: plIDr, body: encodeID(t.set.remoteID)},
		authPayload(authData(sa, t.cfg.PSK, true, idI)),
		payload{typ: plSA, body: encodeSA(espProps)},
		payload{typ: plTSi, body: encodeTS(t.set.localTS)},
		payload{typ: plTSr, body: encodeTS(t.set.remoteTS)},
	)
	sa.state = stAuthSent
	d.sendRequest(sa, d.encrypt(sa, exchIKEAuth, 1, false, pl), reqAuth, now)
}

// saResponse handles a response to one of our requests on an SA past
// IKE_SA_INIT.
func (d *Daemon) saResponse(sa *ikeSA, kind sockKind, addr *net.UDPAddr, h header, raw []byte, skOff int, now time.Time) {
	r := sa.req
	if r == nil || h.id != r.id {
		return
	}
	ps, err := d.decrypt(sa, raw, skOff)
	if err != nil {
		return
	}
	sa.req = nil
	sa.nextID++
	sa.lastRecv = now
	d.updatePeer(sa, kind, addr)
	switch r.kind {
	case reqAuth:
		if h.exch == exchIKEAuth {
			d.authResponse(sa, ps, now)
		}
	case reqDelete:
		d.removeSA(sa)
	}
}

// authResponse completes IKE_AUTH as the initiator.
func (d *Daemon) authResponse(sa *ikeSA, ps []payload, now time.Time) {
	t := sa.t
	if n, ok := errorNotify(ps); ok {
		status := StatusNegotiationFailure
		if n.typ == nAuthenticationFailed {
			status = StatusAuthorizationError
		}
		d.failAttempt(sa, status, "IKE_AUTH: peer answered "+notifyName(n.typ), now)
		return
	}
	idr, auth := find(ps, plIDr), find(ps, plAUTH)
	if idr == nil || auth == nil {
		d.failAttempt(sa, StatusNegotiationFailure, "IKE_AUTH: malformed response", now)
		return
	}
	if !idIs(idr.body, t.set.remoteID) {
		d.failAttempt(sa, StatusAuthorizationError, fmt.Sprintf("IKE_AUTH: peer identified as %s, expected %s", idString(idr.body), t.cfg.RemoteID), now)
		return
	}
	if !verifyAuth(auth, authData(sa, t.cfg.PSK, false, idr.body)) {
		d.failAttempt(sa, StatusAuthorizationError, "IKE_AUTH: the peer's AUTH payload did not verify (pre-shared key mismatch)", now)
		return
	}
	sap, tsi, tsr := find(ps, plSA), find(ps, plTSi), find(ps, plTSr)
	if sap == nil || tsi == nil || tsr == nil {
		d.failAttempt(sa, StatusNegotiationFailure, "IKE_AUTH: response without a CHILD SA", now)
		return
	}
	props, err := parseSA(sap.body)
	if err != nil || len(props) != 1 || props[0].proto != protoESP || len(props[0].spi) != 4 {
		d.failAttempt(sa, StatusNegotiationFailure, "IKE_AUTH: malformed SA payload in the response", now)
		return
	}
	var prop espProposal
	found := false
	for _, q := range t.set.esp {
		if props[0].accepts(espTransforms(q)) {
			prop, found = q, true
			break
		}
	}
	if !found {
		d.failAttempt(sa, StatusNegotiationFailure, "IKE_AUTH: peer chose an ESP proposal that was not offered", now)
		return
	}
	ti, err1 := parseTSPayload(tsi.body)
	tr, err2 := parseTSPayload(tsr.body)
	if err1 != nil || err2 != nil || !sameTS(ti, t.set.localTS) || !sameTS(tr, t.set.remoteTS) {
		d.failAttempt(sa, StatusNegotiationFailure, "IKE_AUTH: peer narrowed the traffic selectors", now)
		return
	}
	c, err := d.makeChild(sa, prop, sa.inSPI, u32(props[0].spi), now)
	if err != nil {
		d.failAttempt(sa, StatusNegotiationFailure, err.Error(), now)
		return
	}
	d.establish(t, sa, c, now)
}

// saRequest handles a request from the peer on an SA past IKE_SA_INIT.
func (d *Daemon) saRequest(sa *ikeSA, kind sockKind, addr *net.UDPAddr, h header, raw []byte, skOff int, now time.Time) {
	if h.id+1 == sa.peerNextID && sa.lastResp != nil {
		// A retransmission (RFC 7296 §2.1): answer it with the same
		// response, from the cache, without processing it again.
		d.send(kind, d.rx, addr, sa.lastResp)
		return
	}
	if h.id != sa.peerNextID || sa.state == stDead {
		return
	}
	ps, err := d.decrypt(sa, raw, skOff)
	if err != nil {
		return
	}
	sa.peerNextID++
	sa.lastRecv = now
	d.updatePeer(sa, kind, addr)
	respond := func(pl []payload) {
		sa.lastResp = d.encrypt(sa, h.exch, h.id, true, pl)
		d.send(kind, d.rx, addr, sa.lastResp)
	}
	switch {
	case h.exch == exchIKEAuth && sa.state == stInitDone:
		d.authRequest(sa, kind, addr, ps, respond, now)
	case h.exch == exchInformational:
		d.informational(sa, ps, respond, now)
	case h.exch == exchCreateChildSA:
		// Rekeying is done by reauthentication (see tickTunnel), so
		// additional and rekeyed CHILD SAs are refused (§1.3).
		respond([]payload{notifyPayload(nNoAdditionalSAs, nil)})
	default:
		respond([]payload{notifyPayload(nInvalidSyntax, nil)})
	}
}

// authRequest handles IKE_AUTH as the responder: it finds the tunnel by
// the IDs, checks the initiator's AUTH with that tunnel's key, and sets up
// the CHILD SA.
func (d *Daemon) authRequest(sa *ikeSA, kind sockKind, addr *net.UDPAddr, ps []payload, respond func([]payload), now time.Time) {
	kill := func() {
		// Keep the SA a while to answer retransmissions of this request.
		sa.state = stDead
		sa.expireAt = now.Add(d.tm.grace)
	}
	idi, idr, auth := find(ps, plIDi), find(ps, plIDr), find(ps, plAUTH)
	if idi == nil || auth == nil {
		respond([]payload{notifyPayload(nInvalidSyntax, nil)})
		kill()
		return
	}
	var t *tunnel
	for _, c := range d.sortedTunnels() {
		if c.set.idsOK && idIs(idi.body, c.set.remoteID) && (idr == nil || idIs(idr.body, c.set.localID)) {
			t = c
			break
		}
	}
	if t == nil {
		d.logf("IKE_AUTH from %s: no tunnel for IDi %s", addr, idString(idi.body))
		respond([]payload{notifyPayload(nAuthenticationFailed, nil)})
		kill()
		return
	}
	if !verifyAuth(auth, authData(sa, t.cfg.PSK, true, idi.body)) {
		respond([]payload{notifyPayload(nAuthenticationFailed, nil)})
		d.setStatus(t, StatusAuthorizationError, "IKE_AUTH: the peer's AUTH payload did not verify (pre-shared key mismatch)")
		kill()
		return
	}
	// The initiator is authenticated. A CHILD SA failure from here on is
	// reported next to this end's IDr and AUTH, as RFC 7296 §2.21.2 has
	// it; this daemon keeps no IKE SA without a CHILD SA, so both ends
	// then drop the IKE SA.
	idrBody := encodeID(t.set.localID)
	base := []payload{{typ: plIDr, body: idrBody}, authPayload(authData(sa, t.cfg.PSK, false, idrBody))}
	fail := func(n uint16, detail string) {
		respond(append(base, notifyPayload(n, nil)))
		if t.sa == nil || t.sa.state != stEstablished {
			d.setStatus(t, StatusNegotiationFailure, detail)
		} else {
			d.logf("tunnel %s: refused a new IKE SA: %s", t.cfg.Name, detail)
		}
		kill()
	}
	if t.set.problem != "" {
		fail(nNoProposalChosen, t.set.problem)
		return
	}
	ikeOK := false
	for _, p := range t.set.ike {
		if p.same(sa.prop) {
			ikeOK, sa.prop.name = true, p.name
			break
		}
	}
	if !ikeOK {
		fail(nNoProposalChosen, "IKE_AUTH: the IKE proposal "+sa.prop.name+" is not one of this tunnel's")
		return
	}
	sap, tsi, tsr := find(ps, plSA), find(ps, plTSi), find(ps, plTSr)
	if sap == nil || tsi == nil || tsr == nil {
		fail(nInvalidSyntax, "IKE_AUTH: the peer asked for no CHILD SA")
		return
	}
	props, err := parseSA(sap.body)
	if err != nil {
		fail(nInvalidSyntax, "IKE_AUTH: malformed SA payload")
		return
	}
	chosen, q, ok := pickESP(props, t.set.esp)
	if !ok {
		fail(nNoProposalChosen, "IKE_AUTH: no proposal chosen (no common ESP proposal)")
		return
	}
	ti, err1 := parseTSPayload(tsi.body)
	tr, err2 := parseTSPayload(tsr.body)
	if err1 != nil || err2 != nil || !sameTS(ti, t.set.remoteTS) || !sameTS(tr, t.set.localTS) {
		fail(nTSUnacceptable, "IKE_AUTH: traffic selectors do not match (TS_UNACCEPTABLE)")
		return
	}
	inSPI := d.newESPSPI()
	c, err := d.makeChild(sa, q, inSPI, u32(chosen.spi), now)
	if err != nil {
		fail(nNoProposalChosen, err.Error())
		return
	}
	spi := binary.BigEndian.AppendUint32(nil, inSPI)
	respond(append(base,
		payload{typ: plSA, body: encodeSA([]saProposal{{num: chosen.num, proto: protoESP, spi: spi, transforms: espTransforms(q)}})},
		payload{typ: plTSi, body: encodeTS(t.set.remoteTS)},
		payload{typ: plTSr, body: encodeTS(t.set.localTS)},
	))
	sa.t = t
	sa.peer, sa.sock = addr, kind
	d.establish(t, sa, c, now)
}

// establish makes an authenticated SA with its CHILD SA the tunnel's
// current one.
func (d *Daemon) establish(t *tunnel, sa *ikeSA, c *child, now time.Time) {
	sa.state = stEstablished
	sa.child = c
	sa.created = now
	sa.lastRecv = now
	sa.expireAt = time.Time{}
	sa.dh = nil
	if d.halfOpen[sa.halfOpen] == sa {
		delete(d.halfOpen, sa.halfOpen)
	}
	d.espIn[c.in.spi] = &inbound{t: t, sa: sa, esp: c.in}
	for _, prev := range []*ikeSA{t.sa, t.next} {
		if prev == nil || prev == sa {
			continue
		}
		if prev.state != stEstablished {
			// Our own attempt, superseded.
			d.removeSA(prev)
			continue
		}
		// The SA being replaced. A reauthenticating initiator deletes it
		// (§2.8.3); a responder keeps it until the peer's DELETE, or the
		// grace period when the peer restarted and will never send one,
		// so that ESP still in flight is accepted.
		if sa.initiator {
			if prev.req != nil {
				prev.nextID++
				prev.req = nil
			}
			msg := d.encrypt(prev, exchInformational, prev.nextID, false, []payload{{typ: plDelete, body: encodeDelete(protoIKE, nil)}})
			d.sendRequest(prev, msg, reqDelete, now)
		}
		prev.expireAt = now.Add(d.tm.grace)
		t.old = append(t.old, prev)
	}
	t.sa, t.next = sa, nil
	sa.asNext = false
	t.peer = sa.peer
	t.lastKeepalive = now
	t.nextRekey = time.Time{}
	d.setStatus(t, StatusEstablished, "")
	t.st.IKE, t.st.ESP = sa.prop.name, c.prop.name
}

// informational handles an INFORMATIONAL request: a liveness check
// (empty), or DELETEs (RFC 7296 §1.4.1).
func (d *Daemon) informational(sa *ikeSA, ps []payload, respond func([]payload), now time.Time) {
	var reply []payload
	for _, p := range ps {
		if p.typ != plDelete {
			continue
		}
		del, err := parseDelete(p.body)
		if err != nil {
			continue
		}
		switch del.proto {
		case protoIKE:
			respond(nil)
			d.peerDeleted(sa, "the peer deleted the IKE SA", now)
			return
		case protoESP:
			for _, s := range del.spis {
				if c := sa.child; c != nil && len(s) == 4 && u32(s) == c.out.spi {
					reply = append(reply, payload{typ: plDelete, body: encodeDelete(protoESP, [][]byte{binary.BigEndian.AppendUint32(nil, c.in.spi)})})
					if d.espIn[c.in.spi] != nil && d.espIn[c.in.spi].sa == sa {
						delete(d.espIn, c.in.spi)
					}
					sa.child = nil
					if t := sa.t; t != nil && t.sa == sa && !t.cfg.Initiator {
						d.setStatus(t, StatusFirstHandshake, "the peer deleted the CHILD SA")
					}
				}
			}
		}
	}
	respond(reply)
}

// peerDeleted ends an SA the peer deleted.
func (d *Daemon) peerDeleted(sa *ikeSA, detail string, now time.Time) {
	t := sa.t
	current := t != nil && t.sa == sa
	d.removeSA(sa)
	if !current {
		return
	}
	t.peer = nil
	if t.next != nil {
		t.sa, t.next = t.next, nil
		t.sa.asNext = false
	}
	d.setStatus(t, StatusFirstHandshake, detail)
	if t.cfg.Initiator {
		t.nextAttempt = now
	}
}

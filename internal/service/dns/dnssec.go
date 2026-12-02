package dns

import (
	"crypto"
	"crypto/rand"
	"encoding/base32"
	"encoding/hex"
	"fmt"
	"math/big"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	mdns "github.com/miekg/dns"
	dnsv1 "google.golang.org/api/dns/v1"
)

// DNSSEC on public zones (#2350, round 3), as Google documents it (read
// 2026-12-01):
//   - https://docs.cloud.google.com/dns/docs/reference/rest/v1/managedZones:
//     dnssecConfig.state off ("the zone is not signed"), on ("signed and
//     fully managed") or transfer; defaultKeySpecs and nonExistence "Can
//     only be changed while the state is OFF";
//   - https://docs.cloud.google.com/dns/docs/dnssec-advanced: the default
//     key specs (keySigning RSASHA256 2048 bits, zoneSigning RSASHA256 1024
//     bits), the algorithms and key lengths allowed (RSASHA256 and
//     RSASHA512: 2048 for the key-signing key, 1024 or 2048 for the
//     zone-signing key; ECDSAP256SHA256 256; ECDSAP384SHA384 384; "Cloud
//     DNS does not allow use of any other algorithms or parameters"), "NSEC3
//     is the default denial-of-existence type", "there is one additional
//     hash iteration (for a total of two) with a 64-bit salt" and "NSEC3
//     opt-out is disabled";
//   - https://docs.cloud.google.com/dns/docs/key-terms: "Private zones do
//     not support DNS security extensions (DNSSEC)";
//   - https://docs.cloud.google.com/dns/docs/dnssec-config: "You cannot
//     enable or disable DNSSEC for existing zones that have more than 3000
//     resource record sets";
//   - https://docs.cloud.google.com/dns/docs/records-overview: a DNSKEY
//     record set may be added only "in a public and DNSSEC-enabled zone that
//     is in the Transfer state"; a DS record set only in a public zone;
//     "ALIAS records are not compatible with DNSSEC";
//   - https://docs.cloud.google.com/dns/docs/reference/rest/v1/dnsKeys:
//     dnsKeys.get and .list, "all changes to the DNSKEYs are made by Cloud
//     DNS"; digestType chooses the digests shown for key-signing keys.
//
// The zone is signed online, as each answer is made: a record set's RRSIGs
// by the zone-signing keys, the DNSKEY set's by the key-signing keys, and
// denial of existence by minimally covering NSEC3 (or NSEC) records
// (RFC 7129 section 4), each signed too, for a query with the DO bit.
//
// Google does not document the signatures' validity, the DNSKEY and
// NSEC3PARAM TTLs or how many keys a zone gets; here: one key of each
// default spec, signatures valid from an hour before the zone's last
// change to 21 days after, re-signed daily, the DNSKEY set's TTL 300 and
// NSEC3PARAM's 0 (UNVERIFIED, re-read 2026-12-01:
// https://docs.cloud.google.com/dns/docs/dnssec-advanced).

// dnssecMaxRrsets is the zone size above which DNSSEC is neither enabled
// nor disabled.
const dnssecMaxRrsets = 3000

// dnskeyTTL and nsec3paramTTL are the TTLs of the zone's DNSKEY and
// NSEC3PARAM record sets (UNVERIFIED, re-read 2026-12-01, above).
const (
	dnskeyTTL     = 300
	nsec3paramTTL = 0
	// nsec3Iterations is "one additional hash iteration".
	nsec3Iterations = 1
	// sigValidity is how long a signature is valid (UNVERIFIED,
	// re-read 2026-12-01, above).
	sigValidity = 21 * 24 * time.Hour
)

// dnssecAlgorithm is an algorithm Cloud DNS allows and its key lengths.
type dnssecAlgorithm struct {
	alg      uint8
	ksk, zsk []int64
}

var dnssecAlgorithms = map[string]dnssecAlgorithm{
	"rsasha256":       {mdns.RSASHA256, []int64{2048}, []int64{1024, 2048}},
	"rsasha512":       {mdns.RSASHA512, []int64{2048}, []int64{1024, 2048}},
	"ecdsap256sha256": {mdns.ECDSAP256SHA256, []int64{256}, []int64{256}},
	"ecdsap384sha384": {mdns.ECDSAP384SHA384, []int64{384}, []int64{384}},
}

// defaultKeySpecs are the key specs a zone gets without its own.
func defaultKeySpecs() []*dnsv1.DnsKeySpec {
	return []*dnsv1.DnsKeySpec{
		{Kind: "dns#dnsKeySpec", KeyType: "keySigning", Algorithm: "rsasha256", KeyLength: 2048},
		{Kind: "dns#dnsKeySpec", KeyType: "zoneSigning", Algorithm: "rsasha256", KeyLength: 1024},
	}
}

// dnssecKey is one of a zone's DNSSEC keys and its private half, in the
// presentation of BIND's private key files.
type dnssecKey struct {
	Key     *dnsv1.DnsKey `json:"key"`
	Private string        `json:"private"`
}

// signed is whether z's zone is signed: DNSSEC on, or in transfer.
func signedState(state string) bool { return state == "on" || state == "transfer" }

func zoneState(mz *dnsv1.ManagedZone) string {
	if mz.DnssecConfig == nil || mz.DnssecConfig.State == "" {
		return "off"
	}
	return mz.DnssecConfig.State
}

// checkKeySpecs checks a zone's defaultKeySpecs: one key-signing and one
// zone-signing spec, each of an allowed algorithm and key length. The
// refusals' texts are UNVERIFIED (re-read 2026-12-01:
// https://docs.cloud.google.com/dns/docs/error-messages, which has none).
func checkKeySpecs(field string, specs []*dnsv1.DnsKeySpec) error {
	seen := map[string]bool{}
	for i, s := range specs {
		f := fmt.Sprintf("%s[%d]", field, i)
		if s == nil {
			return required(f)
		}
		if s.KeyType != "keySigning" && s.KeyType != "zoneSigning" {
			return invalidValue(f+".keyType", s.KeyType)
		}
		if seen[s.KeyType] {
			return invalidValue(f+".keyType", s.KeyType)
		}
		seen[s.KeyType] = true
		a, ok := dnssecAlgorithms[strings.ToLower(s.Algorithm)]
		if !ok {
			return invalidValue(f+".algorithm", s.Algorithm)
		}
		s.Algorithm = strings.ToLower(s.Algorithm)
		lengths := a.zsk
		if s.KeyType == "keySigning" {
			lengths = a.ksk
		}
		okLen := false
		for _, l := range lengths {
			okLen = okLen || l == s.KeyLength
		}
		if !okLen {
			return invalidValue(f+".keyLength", s.KeyLength)
		}
		s.Kind = "dns#dnsKeySpec"
	}
	if len(specs) > 0 && (!seen["keySigning"] || !seen["zoneSigning"]) {
		// "If you provide a spec for keySigning or zoneSigning, you must
		// also provide one for the other" (Terraform's provider; gcloud:
		// "you must provide all of them").
		return invalidValue(field, "a key-signing and a zone-signing key spec")
	}
	return nil
}

// dnssecConfig is the configuration a zone takes from in, given its
// current one (nil at create), visibility and record sets; the keys to
// make (true) or drop (false) when signing starts or stops.
func dnssecConfig(field string, in, cur *dnsv1.ManagedZoneDnsSecConfig, visibility string, z *zone) (*dnsv1.ManagedZoneDnsSecConfig, error) {
	if in == nil {
		return cur, nil
	}
	out := &dnsv1.ManagedZoneDnsSecConfig{Kind: "dns#managedZoneDnsSecConfig", State: in.State, NonExistence: in.NonExistence,
		DefaultKeySpecs: in.DefaultKeySpecs}
	curState := "off"
	if cur != nil && cur.State != "" {
		curState = cur.State
	}
	if out.State == "" {
		out.State = curState
	}
	switch out.State {
	case "off", "on", "transfer":
	default:
		return nil, invalidValue(field+".dnssecConfig.state", in.State)
	}
	if signedState(out.State) && visibility == "private" {
		// "Private zones do not support DNS security extensions (DNSSEC)";
		// the text is UNVERIFIED (re-read 2026-12-01, above).
		return nil, invalidValue(field+".dnssecConfig.state", in.State)
	}
	switch out.NonExistence {
	case "":
		if cur != nil && cur.NonExistence != "" {
			out.NonExistence = cur.NonExistence
		}
	case "nsec", "nsec3":
	default:
		return nil, invalidValue(field+".dnssecConfig.nonExistence", in.NonExistence)
	}
	if err := checkKeySpecs(field+".dnssecConfig.defaultKeySpecs", out.DefaultKeySpecs); err != nil {
		return nil, err
	}
	if len(out.DefaultKeySpecs) == 0 && cur != nil {
		out.DefaultKeySpecs = cur.DefaultKeySpecs
	}
	if cur != nil && signedState(curState) && signedState(out.State) {
		// "Can only be changed while the state is OFF."
		if in.NonExistence != "" && in.NonExistence != cur.NonExistence {
			return nil, invalidValue(field+".dnssecConfig.nonExistence", in.NonExistence)
		}
		if len(in.DefaultKeySpecs) > 0 && !sameSpecs(in.DefaultKeySpecs, cur.DefaultKeySpecs) {
			return nil, invalidValue(field+".dnssecConfig.defaultKeySpecs", "the key specs change only while DNSSEC is off")
		}
	}
	if signedState(out.State) {
		if out.NonExistence == "" {
			out.NonExistence = "nsec3"
		}
		if len(out.DefaultKeySpecs) == 0 {
			out.DefaultKeySpecs = defaultKeySpecs()
		}
	}
	if z != nil && signedState(out.State) != signedState(curState) {
		if len(z.Rrsets) > dnssecMaxRrsets {
			return nil, invalidValue(field+".dnssecConfig.state", fmt.Sprintf("%s: the zone has more than %d record sets", out.State, dnssecMaxRrsets))
		}
		if signedState(out.State) {
			for _, r := range z.Rrsets {
				if r.Type == "ALIAS" {
					// "you cannot enable DNSSEC on a zone with ALIAS records".
					return nil, invalidValue(field+".dnssecConfig.state", "DNSSEC on a zone with ALIAS records")
				}
			}
		}
	}
	return out, nil
}

func sameSpecs(a, b []*dnsv1.DnsKeySpec) bool {
	key := func(xs []*dnsv1.DnsKeySpec) string {
		var out []string
		for _, s := range xs {
			out = append(out, s.KeyType+"/"+strings.ToLower(s.Algorithm)+"/"+strconv.FormatInt(s.KeyLength, 10))
		}
		sort.Strings(out)
		return strings.Join(out, ",")
	}
	return key(a) == key(b)
}

// setKeysLocked makes z's keys when its zone is signed and has none, and
// drops them when it is not.
func (s *Server) setKeysLocked(z *zone) error {
	if !signedState(zoneState(z.Zone)) {
		z.Keys = nil
		return nil
	}
	if len(z.Keys) > 0 {
		return nil
	}
	if z.Salt == "" {
		var b [8]byte
		_, _ = rand.Read(b[:])
		z.Salt = strings.ToUpper(hex.EncodeToString(b[:]))
	}
	for _, spec := range z.Zone.DnssecConfig.DefaultKeySpecs {
		a := dnssecAlgorithms[spec.Algorithm]
		k := &mdns.DNSKEY{Hdr: mdns.RR_Header{Name: strings.ToLower(z.Zone.DnsName), Rrtype: mdns.TypeDNSKEY, Class: mdns.ClassINET, Ttl: dnskeyTTL},
			Flags: 256, Protocol: 3, Algorithm: a.alg}
		if spec.KeyType == "keySigning" {
			k.Flags = 257
		}
		priv, err := k.Generate(int(spec.KeyLength))
		if err != nil {
			return fmt.Errorf("dns: a DNSSEC key: %w", err)
		}
		dk := &dnsv1.DnsKey{Kind: "dns#dnsKey", Id: strconv.Itoa(z.NextKey), Algorithm: spec.Algorithm, KeyLength: spec.KeyLength,
			Type: spec.KeyType, IsActive: true, CreationTime: s.stamp(), PublicKey: k.PublicKey, KeyTag: int64(k.KeyTag())}
		z.NextKey++
		z.Keys = append(z.Keys, &dnssecKey{Key: dk, Private: k.PrivateKeyString(priv)})
	}
	return nil
}

// dnskeyOf is k's DNSKEY record at apex.
func dnskeyOf(apex string, k *dnsv1.DnsKey) *mdns.DNSKEY {
	a := dnssecAlgorithms[k.Algorithm]
	d := &mdns.DNSKEY{Hdr: mdns.RR_Header{Name: apex, Rrtype: mdns.TypeDNSKEY, Class: mdns.ClassINET, Ttl: dnskeyTTL},
		Flags: 256, Protocol: 3, Algorithm: a.alg, PublicKey: k.PublicKey}
	if k.Type == "keySigning" {
		d.Flags = 257
	}
	return d
}

// digestTypes are dnsKeys' digestType values and their DS digest types.
var digestTypes = map[string]uint8{"sha1": mdns.SHA1, "sha256": mdns.SHA256, "sha384": mdns.SHA384}

// parseDigestTypes is a digestType parameter, sha256 when empty: "If
// omitted, the recommended digest type is computed and displayed"
// (dnsKeys reference; Google's own example DS record is of digest type 2,
// SHA-256).
func parseDigestTypes(v string) ([]string, error) {
	if v == "" {
		return []string{"sha256"}, nil
	}
	var out []string
	for _, t := range strings.Split(v, ",") {
		t = strings.TrimSpace(strings.ToLower(t))
		if _, ok := digestTypes[t]; !ok {
			return nil, invalidValue("parameters.digestType", v)
		}
		out = append(out, t)
	}
	return out, nil
}

// keyView is k as dnsKeys answers it, with the digests of a key-signing
// key.
func keyView(apex string, k *dnsv1.DnsKey, digests []string) *dnsv1.DnsKey {
	out := *k
	out.Digests = nil
	if k.Type == "keySigning" {
		d := dnskeyOf(apex, k)
		for _, t := range digests {
			if ds := d.ToDS(digestTypes[t]); ds != nil {
				out.Digests = append(out.Digests, &dnsv1.DnsKeyDigest{Type: t, Digest: strings.ToUpper(ds.Digest)})
			}
		}
	}
	out.ForceSendFields = []string{"Description", "IsActive"}
	return &out
}

// ListDNSKeys is dnsKeys.list: the zone's keys, by ID.
func (s *Server) ListDNSKeys(project, ref, digestType string, maxResults int, pageToken string) (*dnsv1.DnsKeysListResponse, error) {
	digests, err := parseDigestTypes(digestType)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	z, err := s.zoneLocked(project, ref)
	if err != nil {
		return nil, err
	}
	var keys []string
	byKey := map[string]*dnsv1.DnsKey{}
	for _, k := range z.Keys {
		n, _ := strconv.Atoi(k.Key.Id)
		kk := fmt.Sprintf("%012d", n)
		keys = append(keys, kk)
		byKey[kk] = k.Key
	}
	sort.Strings(keys)
	page, next, err := pageOf("dnsKeys/"+project+"/"+z.Zone.Name+"/"+digestType, keys, pageToken, maxResults)
	if err != nil {
		return nil, err
	}
	out := &dnsv1.DnsKeysListResponse{Kind: "dns#dnsKeysListResponse", NextPageToken: next, DnsKeys: []*dnsv1.DnsKey{}}
	for _, k := range page {
		out.DnsKeys = append(out.DnsKeys, keyView(strings.ToLower(z.Zone.DnsName), byKey[k], digests))
	}
	return out, nil
}

// GetDNSKey is dnsKeys.get.
func (s *Server) GetDNSKey(project, ref, id, digestType string) (*dnsv1.DnsKey, error) {
	digests, err := parseDigestTypes(digestType)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	z, err := s.zoneLocked(project, ref)
	if err != nil {
		return nil, err
	}
	for _, k := range z.Keys {
		if k.Key.Id == id {
			return keyView(strings.ToLower(z.Zone.DnsName), k.Key, digests), nil
		}
	}
	return nil, notFound("parameters.dnsKeyId", id)
}

// signer signs one zone's answers.
type signer struct {
	apex                  string
	keys                  []signKey
	nsec3                 bool
	salt                  string
	inception, expiration uint32
	// cache holds the signatures made, by record set.
	cache sync.Map
}

type signKey struct {
	dnskey *mdns.DNSKEY
	priv   crypto.Signer
	ksk    bool
}

// newSigner is the signer of z, nil when it is not signed.
func newSigner(z *zone, now time.Time) *signer {
	if !signedState(zoneState(z.Zone)) || len(z.Keys) == 0 {
		return nil
	}
	apex := strings.ToLower(z.Zone.DnsName)
	sg := &signer{apex: apex, nsec3: z.Zone.DnssecConfig.NonExistence != "nsec", salt: z.Salt,
		inception: uint32(now.Add(-time.Hour).Unix()), expiration: uint32(now.Add(sigValidity).Unix())}
	for _, k := range z.Keys {
		d := dnskeyOf(apex, k.Key)
		p, err := d.NewPrivateKey(k.Private)
		if err != nil {
			continue
		}
		cs, ok := p.(crypto.Signer)
		if !ok {
			continue
		}
		sg.keys = append(sg.keys, signKey{dnskey: d, priv: cs, ksk: k.Key.Type == "keySigning"})
	}
	if len(sg.keys) == 0 {
		return nil
	}
	return sg
}

// dnskeys are the zone's DNSKEY records: its own keys'.
func (sg *signer) dnskeys() []mdns.RR {
	out := make([]mdns.RR, 0, len(sg.keys))
	for _, k := range sg.keys {
		out = append(out, mdns.Copy(k.dnskey))
	}
	return out
}

// sign is the RRSIGs of rrset, whose records share an owner and type: by
// the key-signing keys for the DNSKEY set, by the zone-signing keys
// otherwise. The owner is signOwner (a wildcard's), the RRSIGs' owner the
// records'.
func (sg *signer) sign(rrset []mdns.RR, signOwner string) []mdns.RR {
	if len(rrset) == 0 {
		return nil
	}
	owner := rrset[0].Header().Name
	set := make([]mdns.RR, len(rrset))
	parts := make([]string, len(rrset))
	for i, r := range rrset {
		set[i] = mdns.Copy(r)
		set[i].Header().Name = signOwner
		parts[i] = set[i].String()
	}
	sort.Strings(parts)
	key := strings.Join(parts, "\n")
	if v, ok := sg.cache.Load(key); ok {
		return renamed(v.([]mdns.RR), owner)
	}
	ksk := rrset[0].Header().Rrtype == mdns.TypeDNSKEY
	var out []mdns.RR
	for _, k := range sg.keys {
		if k.ksk != ksk {
			continue
		}
		sig := &mdns.RRSIG{Hdr: mdns.RR_Header{Ttl: rrset[0].Header().Ttl}, Algorithm: k.dnskey.Algorithm, KeyTag: k.dnskey.KeyTag(),
			SignerName: sg.apex, Inception: sg.inception, Expiration: sg.expiration}
		if err := sig.Sign(k.priv, set); err != nil {
			continue
		}
		out = append(out, sig)
	}
	sg.cache.Store(key, out)
	return renamed(out, owner)
}

func renamed(sigs []mdns.RR, owner string) []mdns.RR {
	out := make([]mdns.RR, len(sigs))
	for i, s := range sigs {
		out[i] = mdns.Copy(s)
		out[i].Header().Name = owner
	}
	return out
}

// hash is name's NSEC3 hash, base32hex.
func (sg *signer) hash(name string) string {
	return mdns.HashName(name, mdns.SHA1, nsec3Iterations, sg.salt)
}

var b32 = base32.HexEncoding.WithPadding(base32.NoPadding)

// hashAdd is h plus d, modulo 2^160.
func hashAdd(h string, d int64) string {
	raw, err := b32.DecodeString(strings.ToUpper(h))
	if err != nil {
		return h
	}
	n := new(big.Int).SetBytes(raw)
	n.Add(n, big.NewInt(d))
	mod := new(big.Int).Lsh(big.NewInt(1), uint(len(raw)*8))
	n.Mod(n, mod)
	out := make([]byte, len(raw))
	n.FillBytes(out)
	return b32.EncodeToString(out)
}

// typesAt are the types of name's NSEC or NSEC3 bitmap.
func (z *zoneView) typesAt(name string) []uint16 {
	set := map[uint16]bool{}
	sets := z.rrs[name]
	deleg := name != z.apex && len(sets[mdns.TypeNS]) > 0
	for t, rrs := range sets {
		if len(rrs) == 0 && z.routed[name][t] == nil {
			continue
		}
		if deleg && t != mdns.TypeNS && t != mdns.TypeDS {
			continue
		}
		set[t] = true
	}
	if len(set) > 0 && (!deleg || set[mdns.TypeDS]) {
		set[mdns.TypeRRSIG] = true
	}
	if !z.sig.nsec3 && z.nodeExists(name) {
		set[mdns.TypeNSEC] = true
		set[mdns.TypeRRSIG] = true
	}
	out := make([]uint16, 0, len(set))
	for t := range set {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// negTTL is the TTL of denial records: the SOA's minimum, or its own TTL
// when lower (RFC 4034 section 4, RFC 5155 section 3).
func (z *zoneView) negTTL() uint32 {
	if soa := z.soaNegative(); len(soa) > 0 {
		return soa[0].Header().Ttl
	}
	return 300
}

// nsec3 is an NSEC3 record of owner hash h, next hash next.
func (z *zoneView) nsec3(h, next string, types []uint16) *mdns.NSEC3 {
	return &mdns.NSEC3{Hdr: mdns.RR_Header{Name: strings.ToLower(h) + "." + z.apex, Rrtype: mdns.TypeNSEC3, Class: mdns.ClassINET, Ttl: z.negTTL()},
		Hash: mdns.SHA1, Flags: 0, Iterations: nsec3Iterations, SaltLength: uint8(len(z.sig.salt) / 2), Salt: z.sig.salt,
		HashLength: 20, NextDomain: next, TypeBitMap: types}
}

// nsec3Match is the NSEC3 record whose owner is name's hash.
func (z *zoneView) nsec3Match(name string) mdns.RR {
	h := z.sig.hash(name)
	return z.nsec3(h, hashAdd(h, 1), z.typesAt(name))
}

// nsec3Cover is an NSEC3 record that covers name's hash.
func (z *zoneView) nsec3Cover(name string) mdns.RR {
	h := z.sig.hash(name)
	return z.nsec3(hashAdd(h, -1), hashAdd(h, 1), nil)
}

// nsecAt is an NSEC record at owner covering the names up to and
// including name's first child ("\000.name"): owner's own types, and
// name between owner and next (RFC 4470's minimally covering NSEC).
func (z *zoneView) nsecAt(owner, name string) mdns.RR {
	return &mdns.NSEC{Hdr: mdns.RR_Header{Name: owner, Rrtype: mdns.TypeNSEC, Class: mdns.ClassINET, Ttl: z.negTTL()},
		NextDomain: `\000.` + name, TypeBitMap: z.typesAt(owner)}
}

// closestEncloser is the closest existing ancestor of name in the zone,
// and the next closer name, one label longer.
func (z *zoneView) closestEncloser(name string) (ce, nc string) {
	labels := mdns.SplitDomainName(name)
	for i := 1; i <= len(labels); i++ {
		cand := strings.Join(labels[i:], ".") + "."
		if i == len(labels) {
			cand = "."
		}
		if cand == z.apex || (within(cand, z.apex) && z.nodeExists(cand)) || !within(cand, z.apex) {
			return cand, strings.Join(labels[i-1:], ".") + "."
		}
	}
	return z.apex, name
}

// denial are the records, signed, that deny what res says does not
// exist, for a query with the DO bit.
func (z *zoneView) denial(res *result) []mdns.RR {
	var recs []mdns.RR
	name := res.final
	switch {
	case res.cut != "":
		// An unsigned delegation proves it has no DS at the cut; a signed
		// one's DS is in the authority section already.
		if len(z.rrs[res.cut][mdns.TypeDS]) > 0 {
			break
		}
		if z.sig.nsec3 {
			recs = append(recs, z.nsec3Match(res.cut))
		} else {
			recs = append(recs, z.nsecAt(res.cut, res.cut))
		}
	case res.rcode == mdns.RcodeNameError:
		ce, nc := z.closestEncloser(name)
		if z.sig.nsec3 {
			recs = append(recs, z.nsec3Match(ce), z.nsec3Cover(nc), z.nsec3Cover("*."+ce))
		} else {
			recs = append(recs, z.nsecAt(ce, name))
		}
	case res.wild != "" && len(res.answer) == 0:
		// NODATA from a wildcard (RFC 5155 section 7.2.5).
		ce := strings.TrimPrefix(res.wild, "*.")
		_, nc := z.closestEncloser(name)
		if z.sig.nsec3 {
			recs = append(recs, z.nsec3Match(ce), z.nsec3Cover(nc), z.nsec3Match(res.wild))
		} else {
			recs = append(recs, z.nsecAt(ce, name), z.nsecAt(res.wild, res.wild))
		}
	case res.wild != "":
		// A wildcard's answer: name itself does not exist.
		_, nc := z.closestEncloser(name)
		if z.sig.nsec3 {
			recs = append(recs, z.nsec3Cover(nc))
		} else {
			ce, _ := z.closestEncloser(name)
			recs = append(recs, z.nsecAt(ce, name))
		}
	case len(res.answer) == 0 || res.nodata:
		if z.sig.nsec3 {
			recs = append(recs, z.nsec3Match(name))
		} else {
			recs = append(recs, z.nsecAt(name, name))
		}
	}
	seen := map[string]bool{}
	var out []mdns.RR
	for _, r := range recs {
		if seen[r.Header().Name] {
			continue
		}
		seen[r.Header().Name] = true
		out = append(out, r)
		out = append(out, z.sig.sign([]mdns.RR{r}, r.Header().Name)...)
	}
	return out
}

// secure adds res's signatures and denial records, for a query with the
// DO bit to a signed zone.
func (z *zoneView) secure(res result) result {
	if z.sig == nil {
		return res
	}
	var answer []mdns.RR
	for _, set := range res.sets {
		answer = append(answer, set.rrs...)
		answer = append(answer, z.sig.sign(set.rrs, set.src)...)
	}
	res.answer = answer
	var ns []mdns.RR
	for _, r := range res.ns {
		ns = append(ns, r)
		if r.Header().Rrtype == mdns.TypeSOA {
			ns = append(ns, z.sig.sign([]mdns.RR{r}, r.Header().Name)...)
		}
	}
	if res.cut != "" {
		if ds := z.rrs[res.cut][mdns.TypeDS]; len(ds) > 0 {
			ns = append(ns, copyRRs(ds, "")...)
			ns = append(ns, z.sig.sign(ds, res.cut)...)
		}
	}
	if res.rcode == mdns.RcodeNameError || res.cut != "" || res.wild != "" || len(res.answer) == 0 {
		ns = append(ns, z.denial(&res)...)
	}
	res.ns = ns
	return res
}

// checkSignedRecordSet refuses the record sets a zone's DNSSEC state or
// visibility does not take: DNSKEY outside a public zone in transfer, DS
// in a private zone, ALIAS in a signed zone.
func checkSignedRecordSet(z *zone, path string, r *dnsv1.ResourceRecordSet) error {
	switch r.Type {
	case "DNSKEY":
		if z.Zone.Visibility == "private" || zoneState(z.Zone) != "transfer" {
			return errf(http.StatusBadRequest, "invalid",
				"Invalid value for '%s.type': 'DNSKEY': DNSKEY record sets are only allowed in a public zone whose DNSSEC state is transfer.", path)
		}
	case "DS":
		if z.Zone.Visibility == "private" {
			return invalidValue(path+".type", r.Type)
		}
	case "ALIAS":
		if signedState(zoneState(z.Zone)) {
			return invalidValue(path+".type", "ALIAS records are not compatible with DNSSEC")
		}
	}
	return nil
}

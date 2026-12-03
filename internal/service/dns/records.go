package dns

import (
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"

	mdns "github.com/miekg/dns"
	dnsv1 "google.golang.org/api/dns/v1"

	"github.com/cloudburrow/cloudburrow/internal/paging"
)

// recordTypes are the types Cloud DNS supports
// (https://docs.cloud.google.com/dns/docs/records-overview, read
// 2026-11-30) that this round serves, each parsed by miekg/dns.
var recordTypes = map[string]bool{
	"A": true, "AAAA": true, "CAA": true, "CNAME": true, "DS": true, "HTTPS": true, "IPSECKEY": true,
	"MX": true, "NAPTR": true, "NS": true, "PTR": true, "SOA": true, "SPF": true, "SRV": true,
	"SSHFP": true, "SVCB": true, "TLSA": true, "TXT": true,
}

// round3Types are the types of round 3 (#2350): ALIAS (routing.go) and
// DNSKEY, only in a public zone whose DNSSEC is in transfer (dnssec.go).
var round3Types = map[string]bool{"ALIAS": true, "DNSKEY": true}

// RecordTypes are the record types served, sorted.
func RecordTypes() []string {
	out := make([]string, 0, len(recordTypes))
	for t := range recordTypes {
		out = append(out, t)
	}
	for t := range round3Types {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// parseRR parses one record of name and type with rdata, refusing data
// with a relative domain name: every name in record data is absolute, as
// Cloud DNS takes it.
func parseRR(name, typ string, ttl int64, rdata string) (mdns.RR, bool) {
	line := func(origin string) string {
		return fmt.Sprintf("$ORIGIN %s\n%s %d IN %s %s\n", origin, name, ttl, typ, rdata)
	}
	parse := func(origin string) (mdns.RR, error) {
		zp := mdns.NewZoneParser(strings.NewReader(line(origin)), "", "")
		rr, ok := zp.Next()
		if !ok {
			if err := zp.Err(); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("no record")
		}
		if _, more := zp.Next(); more {
			return nil, fmt.Errorf("more than one record")
		}
		return rr, zp.Err()
	}
	a, err := parse("relative-a.cloudburrow.invalid.")
	if err != nil {
		return nil, false
	}
	b, err := parse("relative-b.cloudburrow.invalid.")
	if err != nil || a.String() != b.String() {
		return nil, false
	}
	if a.Header().Rrtype != mdns.StringToType[typ] {
		return nil, false
	}
	return a, true
}

// rdataOf is a record's data in miekg's canonical presentation.
func rdataOf(rr mdns.RR) string {
	h := rr.Header().String()
	return strings.TrimPrefix(rr.String(), h)
}

// canonicalSet is r's records' canonical data, sorted, for matching a
// deletion against the record set it deletes.
func canonicalSet(r *dnsv1.ResourceRecordSet) []string {
	out := make([]string, 0, len(r.Rrdatas))
	for _, d := range r.Rrdatas {
		if rr, ok := parseRR(r.Name, r.Type, r.Ttl, d); ok {
			out = append(out, rdataOf(rr))
		} else {
			out = append(out, "\x00"+d)
		}
	}
	sort.Strings(out)
	return out
}

// same is whether a deletion d matches the record set r exactly: its
// name, type, TTL and records.
func same(d, r *dnsv1.ResourceRecordSet) bool {
	if !strings.EqualFold(d.Name, r.Name) || !strings.EqualFold(d.Type, r.Type) || d.Ttl != r.Ttl {
		return false
	}
	a, b := canonicalSet(d), canonicalSet(r)
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return sameRoutingPolicy(d.RoutingPolicy, r.RoutingPolicy) && len(d.SignatureRrdatas) == 0
}

func setName(r *dnsv1.ResourceRecordSet) string { return r.Name + " (" + r.Type + ")" }

// inZone is whether name is z's apex or below it.
func inZone(z *zone, name string) bool {
	n, apex := strings.ToLower(name), strings.ToLower(z.Zone.DnsName)
	return n == apex || strings.HasSuffix(n, "."+apex)
}

// checkRecordSet checks one record set to be added to z, at path.
func (s *Server) checkRecordSet(z *zone, path string, r *dnsv1.ResourceRecordSet) error {
	if r == nil {
		return required(path)
	}
	if r.Name == "" {
		return required(path + ".name")
	}
	if !strings.HasSuffix(r.Name, ".") {
		return invalidValue(path+".name", r.Name)
	}
	if _, ok := mdns.IsDomainName(r.Name); !ok || strings.Contains(r.Name, " ") {
		return invalidValue(path+".name", r.Name)
	}
	if !inZone(z, r.Name) {
		return invalidValue(path+".name", r.Name)
	}
	if strings.Contains(strings.TrimPrefix(r.Name, "*."), "*") {
		return invalidValue(path+".name", r.Name)
	}
	if r.Type == "" {
		return required(path + ".type")
	}
	r.Type = strings.ToUpper(r.Type)
	if !recordTypes[r.Type] && !round3Types[r.Type] {
		return invalidValue(path+".type", r.Type)
	}
	if err := checkSignedRecordSet(z, path, r); err != nil {
		return err
	}
	if len(r.SignatureRrdatas) > 0 {
		// Cloud DNS signs a zone itself ("all changes to the DNSKEYs are
		// made by Cloud DNS"); a signature given is refused (UNVERIFIED,
		// re-read 2026-12-01: https://docs.cloud.google.com/dns/docs/reference/rest/v1/resourceRecordSets,
		// which does not say what it does with one).
		return invalidValue(path+".signatureRrdatas", "signatures are made by Cloud DNS")
	}
	if r.Ttl < 0 || r.Ttl > math.MaxInt32 {
		return invalidValue(path+".ttl", r.Ttl)
	}
	if r.Type == "ALIAS" {
		return checkAlias(z, path, r)
	}
	if r.RoutingPolicy != nil {
		return s.checkRoutingPolicy(z, path, r)
	}
	if len(r.Rrdatas) == 0 {
		return required(path + ".rrdata")
	}
	if len(r.Rrdatas) > int(Quotas.ResourceRecordsPerRrset) {
		return quotaExceeded("resourceRecordsPerRrset")
	}
	seen := map[string]bool{}
	for i, d := range r.Rrdatas {
		rr, ok := parseRR(r.Name, r.Type, r.Ttl, d)
		if !ok {
			return invalidValue(fmt.Sprintf("%s.rrdata[%d]", path, i), d)
		}
		c := rdataOf(rr)
		if seen[c] {
			return invalidValue(fmt.Sprintf("%s.rrdata[%d]", path, i), d)
		}
		seen[c] = true
	}
	isApex := apex(z, r.Name)
	switch r.Type {
	case "SOA":
		if !isApex {
			return errf(http.StatusBadRequest, "invalidZoneApex",
				"The resource record set '%s' is invalid because a zone must contain exactly one resource record set of type 'SOA' at the apex.", path)
		}
		fallthrough
	case "CNAME":
		if len(r.Rrdatas) > 1 {
			return errf(http.StatusBadRequest, "invalidRecordCount",
				"The resource record set '%s' is only permitted to have one record.", path)
		}
		if r.Type == "CNAME" && isApex {
			return errf(http.StatusBadRequest, "recordTypeDisallowedAtZoneApex",
				"The resource record set '%s' is invalid because a resource record set of type 'CNAME' cannot exist alongside any other record type, including the SOA record, and so cannot be at the zone apex.", path)
		}
	case "NS":
		if strings.HasPrefix(r.Name, "*.") || r.Name == "*" {
			return errf(http.StatusBadRequest, "wildcardNotAllowed",
				"The resource record set '%s' has the wrong type to be a wildcard.", path)
		}
		if !isApex && len(r.Rrdatas) > int(Quotas.NameserversPerDelegation) {
			return quotaExceeded("nameserversPerDelegation")
		}
	case "DS":
		if isApex {
			return invalidValue(path+".type", r.Type)
		}
	}
	return nil
}

// checkZoneLocked checks z's record sets as a change would leave them,
// blaming the addition at path(i) that broke a rule, or the deletion at
// dpath(i) that removed a required apex set.
func checkZoneLocked(z *zone, sets map[string]*dnsv1.ResourceRecordSet, adds []*dnsv1.ResourceRecordSet, path func(int) string, dels []*dnsv1.ResourceRecordSet, dpath func(int) string) error {
	for _, t := range []string{"SOA", "NS"} {
		if _, ok := sets[rrKey(z.Zone.DnsName, t)]; ok {
			continue
		}
		at := ""
		for i, d := range dels {
			if apex(z, d.Name) && strings.EqualFold(d.Type, t) {
				at = dpath(i)
			}
		}
		return errf(http.StatusBadRequest, "invalidZoneApex",
			"The resource record set '%s' is invalid because a zone must contain exactly one resource record set of type '%s' at the apex.", at, t)
	}
	byName := map[string][]string{}
	for _, r := range sets {
		n := strings.ToLower(r.Name)
		byName[n] = append(byName[n], r.Type)
	}
	for i, a := range adds {
		types := byName[strings.ToLower(a.Name)]
		if len(types) > 1 {
			for _, t := range types {
				if t == "CNAME" {
					return errf(http.StatusBadRequest, "cnameResourceRecordSetConflict",
						"The resource record set '%s' is invalid because the DNS name '%s' may have either one CNAME resource record set or resource record sets of other types, but not both.", path(i), a.Name)
				}
			}
		}
	}
	if len(sets) > int(Quotas.RrsetsPerManagedZone) {
		return quotaExceeded("rrsetsPerManagedZone")
	}
	return nil
}

// applyLocked applies a change to z: every deletion must match an existing
// record set exactly, every addition must be new (or replace one deleted
// in the same change), and the zone must be valid afterwards; otherwise
// nothing is applied. It records and returns the change.
func (s *Server) applyLocked(z *zone, adds, dels []*dnsv1.ResourceRecordSet, path, dpath func(int) string) (*dnsv1.Change, error) {
	if z.Zone.ReverseLookupConfig != nil {
		// "you can't add records to a managed reverse lookup zone"
		// (dns/docs/zones/managed-reverse-lookup-zones); the refusal's
		// text is UNVERIFIED (re-read 2026-12-01: that page).
		return nil, errf(http.StatusBadRequest, "invalid", "The managed zone '%s' is a managed reverse lookup zone: Cloud DNS answers its PTR records from Compute Engine.", z.Zone.Name)
	}
	if z.Zone.ForwardingConfig != nil || z.Zone.PeeringConfig != nil {
		// "Instead of creating records within the zone, you specify a set
		// of forwarding targets" (dns/docs/zones/zones-overview); a peering
		// zone's records are its target network's. The refusal's text is
		// UNVERIFIED (re-read 2026-12-01: https://docs.cloud.google.com/dns/docs/error-messages).
		return nil, errf(http.StatusBadRequest, "invalid", "The managed zone '%s' is a forwarding or peering zone: it holds no record sets of its own.", z.Zone.Name)
	}
	if err := checkSDChange(z, adds, dels, path, dpath); err != nil {
		return nil, err
	}
	if len(adds) > int(Quotas.RrsetAdditionsPerChange) {
		return nil, quotaExceeded("rrsetAdditionsPerChange")
	}
	if len(dels) > int(Quotas.RrsetDeletionsPerChange) {
		return nil, quotaExceeded("rrsetDeletionsPerChange")
	}
	size := 0
	for _, a := range adds {
		if a != nil {
			for _, d := range a.Rrdatas {
				size += len(d)
			}
		}
	}
	if size > int(Quotas.TotalRrdataSizePerChange) {
		return nil, quotaExceeded("totalRrdataSizePerChange")
	}
	next := make(map[string]*dnsv1.ResourceRecordSet, len(z.Rrsets))
	for k, r := range z.Rrsets {
		next[k] = r
	}
	for i, d := range dels {
		if d == nil {
			return nil, required(dpath(i))
		}
		if d.Name == "" {
			return nil, required(dpath(i) + ".name")
		}
		if d.Type == "" {
			return nil, required(dpath(i) + ".type")
		}
		k := rrKey(d.Name, d.Type)
		cur, ok := next[k]
		if !ok {
			return nil, notFound(dpath(i), setName(d))
		}
		if !same(d, cur) {
			return nil, errf(http.StatusPreconditionFailed, "conditionNotMet", "Precondition not met for '%s'", dpath(i))
		}
		delete(next, k)
	}
	for i, a := range adds {
		if err := s.checkRecordSet(z, path(i), a); err != nil {
			return nil, err
		}
		k := rrKey(a.Name, a.Type)
		if _, ok := next[k]; ok {
			return nil, errf(http.StatusConflict, "alreadyExists", "The resource '%s' named '%s' already exists", path(i), setName(a))
		}
		next[k] = &dnsv1.ResourceRecordSet{Kind: "dns#resourceRecordSet", Name: a.Name, Type: a.Type, Ttl: a.Ttl,
			Rrdatas: append([]string(nil), a.Rrdatas...), RoutingPolicy: copyRoutingPolicy(a.RoutingPolicy)}
	}
	if err := checkZoneLocked(z, next, adds, path, dels, dpath); err != nil {
		return nil, err
	}
	ch := &dnsv1.Change{Kind: "dns#change", Id: strconv.Itoa(len(z.Changes)), StartTime: s.stamp(), Status: "done"}
	for _, a := range adds {
		ch.Additions = append(ch.Additions, copyRR(next[rrKey(a.Name, a.Type)]))
	}
	for _, d := range dels {
		c := copyRR(d)
		c.Kind = "dns#resourceRecordSet"
		c.Type = strings.ToUpper(c.Type)
		ch.Deletions = append(ch.Deletions, c)
	}
	z.Rrsets = next
	z.Changes = append(z.Changes, ch)
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	return copyChange(ch), nil
}

func copyChange(c *dnsv1.Change) *dnsv1.Change {
	out := *c
	out.Additions, out.Deletions = nil, nil
	for _, a := range c.Additions {
		out.Additions = append(out.Additions, copyRR(a))
	}
	for _, d := range c.Deletions {
		out.Deletions = append(out.Deletions, copyRR(d))
	}
	return &out
}

func indexed(prefix string) func(int) string {
	return func(i int) string { return fmt.Sprintf("%s[%d]", prefix, i) }
}

// CreateChange is changes.create.
func (s *Server) CreateChange(project, ref string, ch *dnsv1.Change) (*dnsv1.Change, error) {
	if ch == nil || (len(ch.Additions) == 0 && len(ch.Deletions) == 0) {
		// UNVERIFIED (re-read 2026-11-30: https://docs.cloud.google.com/dns/docs/error-messages):
		// the message for a change with nothing in it.
		return nil, required("entity.change")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	z, err := s.zoneLocked(project, ref)
	if err != nil {
		return nil, err
	}
	return s.applyLocked(z, ch.Additions, ch.Deletions, indexed("entity.change.additions"), indexed("entity.change.deletions"))
}

// GetChange is changes.get.
func (s *Server) GetChange(project, ref, id string) (*dnsv1.Change, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	z, err := s.zoneLocked(project, ref)
	if err != nil {
		return nil, err
	}
	for _, c := range z.Changes {
		if c.Id == id {
			return copyChange(c), nil
		}
	}
	return nil, notFound("parameters.changeId", id)
}

// ListChanges is changes.list, by change sequence, ascending unless
// sortOrder is "descending".
func (s *Server) ListChanges(project, ref, sortBy, sortOrder string, maxResults int, pageToken string) (*dnsv1.ChangesListResponse, error) {
	if sortBy != "" && sortBy != "changeSequence" {
		return nil, invalidValue("parameters.sortBy", sortBy)
	}
	if sortOrder != "" && sortOrder != "ascending" && sortOrder != "descending" {
		return nil, invalidValue("parameters.sortOrder", sortOrder)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	z, err := s.zoneLocked(project, ref)
	if err != nil {
		return nil, err
	}
	keys := make([]string, len(z.Changes))
	byKey := map[string]*dnsv1.Change{}
	for i, c := range z.Changes {
		keys[i] = fmt.Sprintf("%012d", i)
		byKey[keys[i]] = c
	}
	if sortOrder == "descending" {
		for i, j := 0, len(keys)-1; i < j; i, j = i+1, j-1 {
			keys[i], keys[j] = keys[j], keys[i]
		}
	}
	page, next, err := pageOf("changes/"+project+"/"+z.Zone.Name+"/"+sortOrder, keys, pageToken, maxResults)
	if err != nil {
		return nil, err
	}
	out := &dnsv1.ChangesListResponse{Kind: "dns#changesListResponse", NextPageToken: next, Changes: []*dnsv1.Change{}}
	for _, k := range page {
		out.Changes = append(out.Changes, copyChange(byKey[k]))
	}
	return out, nil
}

// rrsetPath is the field a resourceRecordSets call's errors name.
const rrsetPath = "entity.resourceRecordSet"

func one(string) func(int) string { return func(int) string { return rrsetPath } }

// CreateRecordSet is resourceRecordSets.create, a change of one addition.
func (s *Server) CreateRecordSet(project, ref string, r *dnsv1.ResourceRecordSet) (*dnsv1.ResourceRecordSet, error) {
	if r == nil {
		return nil, required(rrsetPath)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	z, err := s.zoneLocked(project, ref)
	if err != nil {
		return nil, err
	}
	ch, err := s.applyLocked(z, []*dnsv1.ResourceRecordSet{r}, nil, one(""), one(""))
	if err != nil {
		return nil, err
	}
	return ch.Additions[0], nil
}

// GetRecordSet is resourceRecordSets.get.
func (s *Server) GetRecordSet(project, ref, name, typ string) (*dnsv1.ResourceRecordSet, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	z, err := s.zoneLocked(project, ref)
	if err != nil {
		return nil, err
	}
	r, ok := z.Rrsets[rrKey(name, typ)]
	if !ok {
		return nil, notFound("parameters.name", name+" ("+strings.ToUpper(typ)+")")
	}
	return copyRR(r), nil
}

// PatchRecordSet is resourceRecordSets.patch: the record set name and type
// replaced by r, its fields given defaulting to the current ones.
func (s *Server) PatchRecordSet(project, ref, name, typ string, r *dnsv1.ResourceRecordSet, present map[string]bool) (*dnsv1.ResourceRecordSet, error) {
	if r == nil {
		return nil, required(rrsetPath)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	z, err := s.zoneLocked(project, ref)
	if err != nil {
		return nil, err
	}
	cur, ok := z.Rrsets[rrKey(name, typ)]
	if !ok {
		return nil, notFound("parameters.name", name+" ("+strings.ToUpper(typ)+")")
	}
	if r.Name != "" && !strings.EqualFold(r.Name, cur.Name) {
		return nil, invalidValue(rrsetPath+".name", r.Name)
	}
	if r.Type != "" && !strings.EqualFold(r.Type, cur.Type) {
		return nil, invalidValue(rrsetPath+".type", r.Type)
	}
	next := copyRR(cur)
	if present["ttl"] {
		next.Ttl = r.Ttl
	}
	if present["rrdatas"] {
		next.Rrdatas = r.Rrdatas
	}
	if present["routingPolicy"] {
		next.RoutingPolicy = r.RoutingPolicy
	}
	if present["signatureRrdatas"] {
		next.SignatureRrdatas = r.SignatureRrdatas
	}
	ch, err := s.applyLocked(z, []*dnsv1.ResourceRecordSet{next}, []*dnsv1.ResourceRecordSet{cur}, one(""), one(""))
	if err != nil {
		return nil, err
	}
	return ch.Additions[0], nil
}

// DeleteRecordSet is resourceRecordSets.delete.
func (s *Server) DeleteRecordSet(project, ref, name, typ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	z, err := s.zoneLocked(project, ref)
	if err != nil {
		return err
	}
	cur, ok := z.Rrsets[rrKey(name, typ)]
	if !ok {
		return notFound("parameters.name", name+" ("+strings.ToUpper(typ)+")")
	}
	_, err = s.applyLocked(z, nil, []*dnsv1.ResourceRecordSet{cur}, one(""), one(""))
	return err
}

// ListRecordSets is resourceRecordSets.list, by name then type; name and
// type narrow it to one name, or one record set.
func (s *Server) ListRecordSets(project, ref, name, typ, filter string, maxResults int, pageToken string) (*dnsv1.ResourceRecordSetsListResponse, error) {
	suffix := false
	if filter != "" {
		// "Both the name and type parameters are not supported and must
		// be omitted when you use filter" (the v1 discovery document).
		if name != "" || typ != "" {
			return nil, invalidValue("parameters.filter", filter)
		}
		f, err := parseRRFilter(filter)
		if err != nil {
			return nil, err
		}
		name, typ, suffix = f.name, f.typ, f.suffix
	}
	if typ != "" && name == "" {
		return nil, required("parameters.name")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	z, err := s.zoneLocked(project, ref)
	if err != nil {
		return nil, err
	}
	var keys []string
	byKey := map[string]*dnsv1.ResourceRecordSet{}
	for i, r := range z.sortedRrsets() {
		if name != "" && !suffix && !strings.EqualFold(r.Name, name) {
			continue
		}
		if suffix && !hasDomainSuffix(r.Name, name) {
			continue
		}
		if typ != "" && !strings.EqualFold(r.Type, typ) {
			continue
		}
		k := fmt.Sprintf("%08d", i)
		keys = append(keys, k)
		byKey[k] = r
	}
	page, next, err := pageOf("rrsets/"+project+"/"+z.Zone.Name+"/"+name+"/"+typ+"/"+filter, keys, pageToken, maxResults)
	if err != nil {
		return nil, err
	}
	out := &dnsv1.ResourceRecordSetsListResponse{Kind: "dns#resourceRecordSetsListResponse", NextPageToken: next, Rrsets: []*dnsv1.ResourceRecordSet{}}
	for _, k := range page {
		out.Rrsets = append(out.Rrsets, copyRR(byKey[k]))
	}
	return out, nil
}

// pageOf is one page of keys, in their given order.
func pageOf(scope string, keys []string, token string, size int) ([]string, string, error) {
	after, err := paging.DecodeToken(scope, token)
	if err != nil {
		return nil, "", invalidValue("parameters.pageToken", token)
	}
	if size <= 0 || size > paging.MaxPageSize {
		size = paging.MaxPageSize
	}
	start := 0
	if after != "" {
		start = len(keys)
		for i, k := range keys {
			if k == after {
				start = i + 1
				break
			}
		}
	}
	end := start + size
	if end >= len(keys) {
		return keys[start:], "", nil
	}
	return keys[start:end], paging.EncodeToken(scope, keys[end-1]), nil
}

func sortedStrings(in []string) []string {
	sort.Strings(in)
	return in
}

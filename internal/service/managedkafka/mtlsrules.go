package managedkafka

// mTLS's principal mapping (#2358 round 3): a client certificate's subject
// becomes a Kafka principal as Apache Kafka's SslPrincipalMapper makes it
// (ssl.principal.mapping.rules, KIP-371), which Google applies on its
// brokers ("These are applied in order by Kafka. Refer to the Apache Kafka
// documentation for ssl.principal.mapping.rules", TlsConfig's reference,
// read 2026-12-02):
//
//   - the name is the subject's distinguished name as Java's
//     X500Principal.getName() writes it (RFC 2253): most specific first,
//     no spaces, the keywords CN, C, L, ST, O, OU, STREET, DC and UID and
//     every other attribute as its OID and #hex of its DER value;
//   - the rules are DEFAULT (the name unchanged) and
//     RULE:pattern/replacement/[LU], tried in order, the first whose
//     pattern matches the whole name giving the principal, lowercased (L)
//     or uppercased (U); a name no rule matches is refused.
//
// The patterns are Go's regular expressions, Java's but for lookaround and
// backreferences, which a rule then cannot use (docs/managedkafka.md).

import (
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// ruleSplitter and ruleParser are Kafka's SslPrincipalMapper patterns,
// RULE_SPLITTER and RULE_PARSER.
const rulePattern = `(DEFAULT)|RULE:((\\.|[^\\/])*)/((\\.|[^\\/])*)/([LU]?).*?|(.*?)`

var (
	ruleSplitter = regexp.MustCompile(`\s*(` + rulePattern + `)\s*(,\s*|$)`)
	ruleParser   = regexp.MustCompile(`^(?:` + rulePattern + `)`)
)

// principalRule is one mapping rule.
type principalRule struct {
	isDefault  bool
	pattern    *regexp.Regexp
	replace    string // Go's expansion template
	lower      bool
	upper      bool
	javaSource string
}

// principalMapper is a cluster's rules.
type principalMapper struct{ rules []principalRule }

// errNoMatchingRule is a name no rule maps.
var errNoMatchingRule = errors.New("no rule applies")

// invalidRule is Google's refusal of a rule (troubleshooting/
// troubleshoot-mTLS, read 2026-12-02).
func invalidRule(rule string) error {
	return apierror.InvalidArgument(`The request was invalid: invalid SSL principal mapping rule: "%s". The rule must be of the format DEFAULT or RULE:pattern/replacement/[LU]`, rule)
}

// splitRules is Kafka's splitRules: each rule of the comma-separated list.
func splitRules(rules string) []string {
	var out []string
	s := strings.TrimSpace(rules)
	for _, m := range ruleSplitter.FindAllStringSubmatch(s, -1) {
		out = append(out, m[1])
	}
	return out
}

// parseMappingRules reads ssl_principal_mapping_rules; "" is Kafka's
// default, DEFAULT alone.
func parseMappingRules(rules string) (*principalMapper, error) {
	if strings.ContainsAny(rules, "\n\r") {
		return nil, apierror.InvalidArgument("The request was invalid: invalid SSL principal mapping rules: %q contains a newline", rules)
	}
	if strings.TrimSpace(rules) == "" {
		return &principalMapper{rules: []principalRule{{isDefault: true}}}, nil
	}
	pm := &principalMapper{}
	for _, rule := range splitRules(rules) {
		m := ruleParser.FindStringSubmatchIndex(rule)
		if m == nil || m[1] != len(rule) {
			return nil, invalidRule(rule)
		}
		group := func(i int) (string, bool) {
			if m[2*i] < 0 {
				return "", false
			}
			return rule[m[2*i]:m[2*i+1]], true
		}
		if _, ok := group(1); ok {
			pm.rules = append(pm.rules, principalRule{isDefault: true})
			continue
		}
		pat, ok := group(2)
		if !ok {
			continue // an empty rule, which Kafka ignores
		}
		rep, _ := group(4)
		flag, _ := group(6)
		re, err := regexp.Compile(`^(?:` + pat + `)$`)
		if err != nil {
			return nil, invalidRule(rule)
		}
		pm.rules = append(pm.rules, principalRule{pattern: re, replace: javaReplacement(rep, re.NumSubexp()),
			lower: flag == "L", upper: flag == "U", javaSource: pat})
	}
	return pm, nil
}

// javaReplacement turns a Java Matcher replacement into Go's template:
// $n is group n (as many digits as name a group), \c is c itself.
func javaReplacement(rep string, groups int) string {
	var b strings.Builder
	for i := 0; i < len(rep); i++ {
		c := rep[i]
		switch {
		case c == '\\' && i+1 < len(rep):
			i++
			if rep[i] == '$' {
				b.WriteString("$$")
			} else {
				b.WriteByte(rep[i])
			}
		case c == '$' && i+1 < len(rep) && rep[i+1] >= '0' && rep[i+1] <= '9':
			j := i + 2
			n := int(rep[i+1] - '0')
			for j < len(rep) && rep[j] >= '0' && rep[j] <= '9' {
				next := n*10 + int(rep[j]-'0')
				if next > groups {
					break
				}
				n = next
				j++
			}
			b.WriteString("${" + strconv.Itoa(n) + "}")
			i = j - 1
		case c == '$':
			b.WriteString("$$")
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// name maps a distinguished name to a principal name.
func (pm *principalMapper) name(dn string) (string, error) {
	for _, r := range pm.rules {
		if r.isDefault {
			return dn, nil
		}
		if !r.pattern.MatchString(dn) {
			continue
		}
		out := r.pattern.ReplaceAllString(dn, r.replace)
		switch {
		case r.lower:
			out = strings.ToLower(out)
		case r.upper:
			out = strings.ToUpper(out)
		}
		return out, nil
	}
	return "", fmt.Errorf("%w to %s", errNoMatchingRule, dn)
}

// javaKeywords are the attribute types X500Principal.getName() writes by
// keyword (RFC 2253 and RFC 2459's DC and UID).
var javaKeywords = map[string]string{
	"2.5.4.3":                    "CN",
	"2.5.4.6":                    "C",
	"2.5.4.7":                    "L",
	"2.5.4.8":                    "ST",
	"2.5.4.10":                   "O",
	"2.5.4.11":                   "OU",
	"2.5.4.9":                    "STREET",
	"0.9.2342.19200300.100.1.25": "DC",
	"0.9.2342.19200300.100.1.1":  "UID",
}

// rfc2253 is a certificate subject as Java's X500Principal.getName()
// writes it.
func rfc2253(cert *x509.Certificate) (string, error) {
	var seq pkix.RDNSequence
	if _, err := asn1.Unmarshal(cert.RawSubject, &seq); err != nil {
		return "", err
	}
	var raw asn1.RawValue
	if _, err := asn1.Unmarshal(cert.RawSubject, &raw); err != nil {
		return "", err
	}
	// The raw DER of each value, for the attributes written as #hex.
	rawValues, err := rawAttributeValues(raw.Bytes)
	if err != nil {
		return "", err
	}
	parts := make([]string, 0, len(seq))
	k := len(rawValues)
	for i := len(seq) - 1; i >= 0; i-- {
		rdn := seq[i]
		// Values of this RDN in rawValues: the last len(rdn) before k.
		k -= len(rdn)
		var avas []string
		for j, atv := range rdn {
			oid := atv.Type.String()
			kw, known := javaKeywords[oid]
			s, isString := atv.Value.(string)
			if known && isString {
				avas = append(avas, kw+"="+escape2253(s))
				continue
			}
			name := oid
			if known {
				name = kw
			}
			avas = append(avas, name+"=#"+hex.EncodeToString(rawValues[k+j]))
		}
		parts = append(parts, strings.Join(avas, "+"))
	}
	return strings.Join(parts, ","), nil
}

// rawAttributeValues are the DER encodings of every attribute value of a
// Name's RDNSequence contents, in order.
func rawAttributeValues(b []byte) ([][]byte, error) {
	var out [][]byte
	for len(b) > 0 {
		var set asn1.RawValue
		rest, err := asn1.Unmarshal(b, &set)
		if err != nil {
			return nil, err
		}
		b = rest
		inner := set.Bytes
		for len(inner) > 0 {
			var atv asn1.RawValue
			r2, err := asn1.Unmarshal(inner, &atv)
			if err != nil {
				return nil, err
			}
			inner = r2
			var oid asn1.ObjectIdentifier
			val, err := asn1.Unmarshal(atv.Bytes, &oid)
			if err != nil {
				return nil, err
			}
			out = append(out, val)
		}
	}
	return out, nil
}

// escape2253 escapes a value as Java's RFC 2253 writer does: , + " \ < >
// ; anywhere, a leading # or space and a trailing space.
func escape2253(s string) string {
	var b strings.Builder
	for i, r := range s {
		switch {
		case strings.ContainsRune(`,+"\<>;`, r):
			b.WriteByte('\\')
			b.WriteRune(r)
		case i == 0 && (r == '#' || r == ' '):
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == ' ' && i == len(s)-1:
			b.WriteString(`\ `)
		case r < 0x20 || r == utf8.RuneError:
			fmt.Fprintf(&b, `\%02X`, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

package dlp

import (
	"math/big"
	"net"
	"regexp"
	"sort"
	"strings"

	pb "cloud.google.com/go/dlp/apiv2/dlppb"
)

// A detector finds one built-in infoType in text: each match's byte range
// and its likelihood.
type detector struct {
	name, display, description, example string
	find                                func(text string) []match
}

type match struct {
	start, end int
	likelihood pb.Likelihood
}

// regexDetector finds re's matches (group 1 when it has one) that valid
// accepts, each with likelihood.
func regexDetector(re *regexp.Regexp, l pb.Likelihood, valid func(string) bool) func(string) []match {
	return func(text string) []match {
		var out []match
		for _, m := range re.FindAllStringSubmatchIndex(text, -1) {
			s, e := m[0], m[1]
			if len(m) >= 4 && m[2] >= 0 {
				s, e = m[2], m[3]
			}
			if valid != nil && !valid(text[s:e]) {
				continue
			}
			out = append(out, match{start: s, end: e, likelihood: l})
		}
		return out
	}
}

// Detectors are the built-in infoTypes CloudBurrow detects, by name. The
// others Google lists (Known) are refused with UNIMPLEMENTED; a name that
// is neither is INVALID_ARGUMENT.
var Detectors = map[string]detector{}

func init() {
	for _, d := range []detector{
		{name: "EMAIL_ADDRESS", display: "Email address", description: "An email address identifies the mailbox that emails are sent to or from.",
			example: "alex@example.com",
			find:    regexDetector(regexp.MustCompile(`(?:^|[^A-Za-z0-9._%+-])([A-Za-z0-9._%+-]+@(?:[A-Za-z0-9-]+\.)+[A-Za-z]{2,})\b`), pb.Likelihood_LIKELY, nil)},
		{name: "PHONE_NUMBER", display: "Phone number", description: "A telephone number.",
			example: "(206) 555-0123",
			find:    regexDetector(regexp.MustCompile(`(?:^|[^\w+])((?:\+?1[ .-]?)?(?:\(\d{3}\)|\d{3})[ .-]?\d{3}[ .-]\d{4}|\+\d{1,3}(?:[ .-]?\d{2,4}){2,5})\b`), pb.Likelihood_LIKELY, phoneDigits)},
		{name: "CREDIT_CARD_NUMBER", display: "Credit card number", description: "A credit card number is 12 to 19 digits long. They are used for payment transactions globally.",
			example: "4111 1111 1111 1111",
			find:    regexDetector(regexp.MustCompile(`(?:^|[^\d-])(\d{4}(?:[ -]?\d{4}){2}[ -]?\d{1,7})\b`), pb.Likelihood_VERY_LIKELY, luhn)},
		{name: "US_SOCIAL_SECURITY_NUMBER", display: "US Social Security number", description: "A United States Social Security number (SSN) is a 9-digit number issued to US citizens, permanent residents, and temporary residents.",
			example: "222-22-2222",
			find:    regexDetector(regexp.MustCompile(`(?:^|[^\d-])(\d{3}-\d{2}-\d{4}|\d{9})\b`), pb.Likelihood_LIKELY, ssn)},
		{name: "US_INDIVIDUAL_TAXPAYER_IDENTIFICATION_NUMBER", display: "US individual taxpayer identification number", description: "A United States Individual Taxpayer Identification Number (ITIN) is a type of Tax Identification Number (TIN), issued by the Internal Revenue Service (IRS).",
			example: "912-70-1234",
			find:    regexDetector(regexp.MustCompile(`(?:^|[^\d-])(9\d{2}-?(?:5[0-9]|6[0-5]|7[0-9]|8[0-8]|9[0-24-9])-?\d{4})\b`), pb.Likelihood_POSSIBLE, nil)},
		{name: "IP_ADDRESS", display: "IP address", description: "An Internet Protocol (IP) address (either IPv4 or IPv6).",
			example: "192.0.2.10",
			find: regexDetector(regexp.MustCompile(`(?:^|[^\w.:])((?:\d{1,3}\.){3}\d{1,3}|(?:[0-9A-Fa-f]{1,4}:){2,7}[0-9A-Fa-f]{0,4}(?::[0-9A-Fa-f]{1,4})*)\b`), pb.Likelihood_LIKELY,
				func(s string) bool { return net.ParseIP(s) != nil })},
		{name: "MAC_ADDRESS", display: "MAC address", description: "A media access control address (MAC address), which is an identifier for a network adapter.",
			example: "00:1A:2B:3C:4D:5E",
			find:    regexDetector(regexp.MustCompile(`(?:^|[^\w:-])((?:[0-9A-Fa-f]{2}[:-]){5}[0-9A-Fa-f]{2})\b`), pb.Likelihood_LIKELY, nil)},
		{name: "URL", display: "URL", description: "A Uniform Resource Locator (URL).",
			example: "https://www.example.com/path",
			find:    regexDetector(regexp.MustCompile(`\b((?:https?|ftp)://[^\s<>"']+[^\s<>"'.,;:!?)\]])`), pb.Likelihood_LIKELY, nil)},
		{name: "IBAN_CODE", display: "IBAN code", description: "An International Bank Account Number (IBAN) is an internationally agreed-upon method for identifying bank accounts.",
			example: "GB82 WEST 1234 5698 7654 32",
			find:    regexDetector(regexp.MustCompile(`\b([A-Z]{2}\d{2}(?: ?[A-Z0-9]{4}){2,7}(?: ?[A-Z0-9]{1,3})?)\b`), pb.Likelihood_VERY_LIKELY, iban)},
		{name: "JSON_WEB_TOKEN", display: "JSON web token", description: "A JSON Web Token (JWT): three base64url segments separated by dots, whose header is JSON.",
			example: "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.c2lnbmF0dXJl",
			find:    regexDetector(regexp.MustCompile(`\b(eyJ[A-Za-z0-9_-]+\.eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+)`), pb.Likelihood_VERY_LIKELY, nil)},
		{name: "GCP_API_KEY", display: "Google Cloud API key", description: "A Google Cloud API key.",
			example: "AIzaSyA-EXAMPLE-EXAMPLE-EXAMPLE-EXAMPLE",
			find:    regexDetector(regexp.MustCompile(`\b(AIza[0-9A-Za-z_-]{35})\b`), pb.Likelihood_VERY_LIKELY, nil)},
	} {
		Detectors[d.name] = d
	}
}

// phoneDigits accepts 10 to 15 digits.
func phoneDigits(s string) bool {
	n := 0
	for _, r := range s {
		if r >= '0' && r <= '9' {
			n++
		}
	}
	return n >= 10 && n <= 15
}

// luhn is the Luhn checksum over s's digits, 12 to 19 of them.
func luhn(s string) bool {
	var ds []int
	for _, r := range s {
		if r >= '0' && r <= '9' {
			ds = append(ds, int(r-'0'))
		}
	}
	if len(ds) < 12 || len(ds) > 19 {
		return false
	}
	sum := 0
	for i := len(ds) - 1; i >= 0; i-- {
		d := ds[i]
		if (len(ds)-1-i)%2 == 1 {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
	}
	return sum%10 == 0
}

// ssn accepts the numbers the Social Security Administration can issue:
// no area 000, 666 or 9xx, no group 00, no serial 0000.
func ssn(s string) bool {
	d := strings.ReplaceAll(s, "-", "")
	if len(d) != 9 {
		return false
	}
	area, group, serial := d[:3], d[3:5], d[5:]
	return area != "000" && area != "666" && area[0] != '9' && group != "00" && serial != "0000"
}

// iban checks the ISO 13616 mod-97 checksum.
func iban(s string) bool {
	s = strings.ReplaceAll(s, " ", "")
	if len(s) < 15 || len(s) > 34 {
		return false
	}
	r := s[4:] + s[:4]
	var b strings.Builder
	for _, c := range r {
		switch {
		case c >= '0' && c <= '9':
			b.WriteRune(c)
		case c >= 'A' && c <= 'Z':
			b.WriteString(big.NewInt(int64(c - 'A' + 10)).String())
		default:
			return false
		}
	}
	n, ok := new(big.Int).SetString(b.String(), 10)
	return ok && new(big.Int).Mod(n, big.NewInt(97)).Int64() == 1
}

// DetectorNames are the detected infoTypes' names, sorted.
func DetectorNames() []string {
	var out []string
	for n := range Detectors {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// known are the built-in infoTypes Google's reference lists
// (https://docs.cloud.google.com/sensitive-data-protection/docs/infotypes-reference,
// read 2026-12-16): its global ones, and country-specific ones, which
// begin with a country or region code (US_, UK_, ...).
var known = map[string]bool{}

// countrySpecific are the country and region prefixes of the
// reference's country-specific infoTypes (US_SOCIAL_SECURITY_NUMBER,
// UK_NATIONAL_INSURANCE_NUMBER, ...).
var countrySpecific = regexp.MustCompile(`^(AR|AU|AT|BE|BR|BG|CA|CH|CL|CN|CO|CROATIA|CZECHIA|CZ|DE|DK|EE|ES|FI|FR|GERMANY|GR|HK|HU|ID|IE|IL|IN|IT|JP|KR|KZ|LT|LU|LV|MX|MY|NL|NO|NZ|PE|PH|PL|PT|RO|RU|SA|SE|SG|SI|SK|TH|TR|TW|UA|UK|US|UY|VE|VN|ZA)_[A-Z0-9_]+$`)

func init() {
	for _, n := range strings.Split(`FINANCIAL_ID ORGANIZATION_NAME STORAGE_SIGNED_POLICY_DOCUMENT EMAIL_ADDRESS ICD9_CODE COUNTRY_DEMOGRAPHIC
RELIGIOUS_TERM SSL_CERTIFICATE CRIME_STATUS HTTP_USER_AGENT AZURE_AUTH_TOKEN STREET_ADDRESS MEDICAL_DATA LOCATION GCP_CREDENTIALS
WEAK_PASSWORD_HASH POLITICAL_TERM BLOOD_TYPE VEHICLE_IDENTIFICATION_NUMBER AUTH_TOKEN USER_NAME AMERICAN_BANKERS_CUSIP_ID
AWS_CREDENTIALS ADVERTISING_ID VAT_NUMBER OAUTH_CLIENT_SECRET MAC_ADDRESS_UNIVERSAL HTTP_COOKIE MARITAL_STATUS MAC_ADDRESS
SEXUAL_ORIENTATION ENCRYPTION_KEY TINK_KEYSET IMSI_ID EMPLOYMENT_STATUS SECURITY_DATA LOCATION_COORDINATES AGE GOVERNMENT_ID TIME
IMEI_HARDWARE_ID JSON_WEB_TOKEN ETHNIC_GROUP CREDIT_CARD_TRACK_NUMBER ENCODED_BLOCK MAC_ADDRESS_LOCAL FEMALE_NAME
CREDIT_CARD_EXPIRATION_DATE GENERIC_ID GEOGRAPHIC_DATA PHONE_NUMBER PASSPORT STORAGE_SIGNED_URL MALE_NAME MEDICAL_RECORD_NUMBER
TRADE_UNION LAST_NAME URL ANTHROPIC_API_KEY SWIFT_CODE DEMOGRAPHIC_DATA GEMINI_API_KEY XSRF_TOKEN DOMAIN_NAME PERSON_NAME
CREDIT_CARD_DATA FDA_CODE ICD10_CODE MEDICAL_ID DATE BASIC_AUTH_HEADER PASSWORD ICCID_NUMBER FIRST_NAME GENDER DATE_OF_BIRTH
CREDIT_CARD_NUMBER TECHNICAL_ID GCP_API_KEY CVV_NUMBER MEDICAL_TERM DRIVERS_LICENSE_NUMBER IMMIGRATION_STATUS IP_ADDRESS
FINANCIAL_ACCOUNT_NUMBER OPENAI_API_KEY IBAN_CODE`, " ") {
		for _, f := range strings.Fields(n) {
			known[f] = true
		}
	}
}

// builtinStatus says whether a built-in infoType name is detected (nil),
// known but not detected here (UNIMPLEMENTED) or unknown (INVALID_ARGUMENT).
func builtinStatus(name string) error {
	if _, ok := Detectors[name]; ok {
		return nil
	}
	if known[name] || strings.HasPrefix(name, "DOCUMENT_TYPE/") || strings.HasPrefix(name, "OBJECT_TYPE/") ||
		strings.HasPrefix(name, "IMAGE_TYPE/") || countrySpecific.MatchString(name) {
		return unimplementedInfoType(name)
	}
	return errorf("Invalid built-in info type name %q.", name)
}

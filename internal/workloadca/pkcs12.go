package workloadca

// A PKCS#12 trust store (RFC 7292): an authenticated safe of certBags, each
// carrying a friendlyName (the alias) and Java's trusted-key-usage attribute
// (Oracle's OID 2.16.840.1.113894.746875.1.1, valued anyExtendedKeyUsage),
// which is what makes the JDK's PKCS12 KeyStore load a bare certificate as a
// trusted entry. The certificates are public, so the safe is plain data
// with only the SHA-1 HMAC integrity check every JDK since 8 verifies. The
// key derivation is RFC 7292 appendix B's, as resourcemanager/pkcs12.go
// (the service-account key file) has it.

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/asn1"
	"math/big"
	"unicode/utf16"
)

var (
	oidData             = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 1}
	oidCertBag          = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 12, 10, 1, 3}
	oidX509Cert         = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 22, 1}
	oidFriendlyName     = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 20}
	oidSHA1             = asn1.ObjectIdentifier{1, 3, 14, 3, 2, 26}
	oidJavaTrustedUsage = asn1.ObjectIdentifier{2, 16, 840, 1, 113894, 746875, 1, 1}
	oidAnyExtKeyUsage   = asn1.ObjectIdentifier{2, 5, 29, 37, 0}
)

const p12Iterations = 2048

type trustEntry struct {
	alias string
	der   []byte
}

type p12AlgID struct {
	Algorithm  asn1.ObjectIdentifier
	Parameters asn1.RawValue `asn1:"optional"`
}

type p12Attribute struct {
	ID     asn1.ObjectIdentifier
	Values asn1.RawValue
}

type p12SafeBag struct {
	ID         asn1.ObjectIdentifier
	Value      asn1.RawValue
	Attributes []p12Attribute `asn1:"set"`
}

type p12CertBag struct {
	ID   asn1.ObjectIdentifier
	Data asn1.RawValue
}

type p12ContentInfo struct {
	ContentType asn1.ObjectIdentifier
	Content     asn1.RawValue
}

type p12DigestInfo struct {
	Algorithm p12AlgID
	Digest    []byte
}

type p12MacData struct {
	Mac        p12DigestInfo
	Salt       []byte
	Iterations int
}

type p12PFX struct {
	Version  int
	AuthSafe p12ContentInfo
	MacData  p12MacData
}

func trustStore(entries []trustEntry, password string) ([]byte, error) {
	var bags []p12SafeBag
	for _, e := range entries {
		certBag, err := asn1.Marshal(p12CertBag{ID: oidX509Cert, Data: explicit0(octets(e.der))})
		if err != nil {
			return nil, err
		}
		name, err := asn1.Marshal(asn1.RawValue{Class: asn1.ClassUniversal, Tag: asn1.TagBMPString, Bytes: bmpString(e.alias)})
		if err != nil {
			return nil, err
		}
		usage, err := asn1.Marshal(oidAnyExtKeyUsage)
		if err != nil {
			return nil, err
		}
		bags = append(bags, p12SafeBag{ID: oidCertBag, Value: explicit0(certBag), Attributes: []p12Attribute{
			{ID: oidFriendlyName, Values: set(name)},
			{ID: oidJavaTrustedUsage, Values: set(usage)},
		}})
	}
	contents, err := asn1.Marshal(bags)
	if err != nil {
		return nil, err
	}
	authSafe, err := asn1.Marshal([]p12ContentInfo{{ContentType: oidData, Content: explicit0(octets(contents))}})
	if err != nil {
		return nil, err
	}
	salt := make([]byte, 8)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	mac := hmac.New(sha1.New, p12KDF(bmpString(password), salt, 3, p12Iterations, 20))
	mac.Write(authSafe)
	return asn1.Marshal(p12PFX{Version: 3,
		AuthSafe: p12ContentInfo{ContentType: oidData, Content: explicit0(octets(authSafe))},
		MacData: p12MacData{Mac: p12DigestInfo{Algorithm: p12AlgID{Algorithm: oidSHA1, Parameters: asn1.NullRawValue}, Digest: mac.Sum(nil)},
			Salt: salt, Iterations: p12Iterations}})
}

// bmpString is s as UTF-16 big-endian (BMPString).
func bmpString(s string) []byte {
	var out []byte
	for _, r := range utf16.Encode([]rune(s)) {
		out = append(out, byte(r>>8), byte(r))
	}
	return out
}

// p12KDF is RFC 7292 appendix B.2's key derivation with SHA-1; password is
// a BMPString, to which the NUL terminator is added.
func p12KDF(password, salt []byte, id byte, iterations, size int) []byte {
	const u, v = 20, 64
	pass := append(append([]byte{}, password...), 0, 0)
	d := make([]byte, v)
	for i := range d {
		d[i] = id
	}
	fill := func(b []byte) []byte {
		if len(b) == 0 {
			return nil
		}
		n := v * ((len(b) + v - 1) / v)
		out := make([]byte, n)
		for i := range out {
			out[i] = b[i%len(b)]
		}
		return out
	}
	in := append(fill(salt), fill(pass)...)
	var out []byte
	for len(out) < size {
		h := sha1.New()
		h.Write(d)
		h.Write(in)
		a := h.Sum(nil)
		for j := 1; j < iterations; j++ {
			s := sha1.Sum(a)
			a = s[:]
		}
		out = append(out, a[:u]...)
		b := new(big.Int).SetBytes(fill(a)[:v])
		one := big.NewInt(1)
		mod := new(big.Int).Lsh(one, v*8)
		for k := 0; k < len(in); k += v {
			x := new(big.Int).SetBytes(in[k : k+v])
			x.Add(x, b).Add(x, one).Mod(x, mod)
			xb := x.Bytes()
			blk := in[k : k+v]
			for i := range blk {
				blk[i] = 0
			}
			copy(blk[v-len(xb):], xb)
		}
	}
	return out[:size]
}

func explicit0(der []byte) asn1.RawValue {
	return asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 0, IsCompound: true, Bytes: der}
}

func octets(b []byte) []byte {
	der, _ := asn1.Marshal(b)
	return der
}

// set wraps one DER value in a SET.
func set(der []byte) asn1.RawValue {
	return asn1.RawValue{Class: asn1.ClassUniversal, Tag: asn1.TagSet, IsCompound: true, Bytes: der}
}

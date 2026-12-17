package dlp

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"math/big"
)

// The cryptographic transformations, as Google's DeidentifyTemplate
// reference describes them (re-read 2026-12-16): CryptoHashConfig is SHA-256
// keyed with a 32- or 64-byte key, base64-encoded; CryptoDeterministicConfig
// is AES-SIV (RFC 5297), base64-encoded, its key "internally expanded to 64
// bytes"; CryptoReplaceFfxFpeConfig is format-preserving encryption in FFX
// mode, here NIST SP 800-38G's FF1 with AES. How Google expands a
// deterministic key, what FF1 tweak it uses with no context, and whether
// its hash is HMAC are not documented: those choices (SHA-512 of a key
// that is not 64 bytes, an empty tweak, HMAC-SHA-256) are CloudBurrow's
// and UNVERIFIED against Google, so a value de-identified here re-identifies
// here, not on Google.

// cryptoHash is HMAC-SHA-256 of value under key, base64-encoded.
func cryptoHash(key []byte, value string) (string, error) {
	if len(key) != 32 && len(key) != 64 {
		return "", errors.New("the crypto hash key must be 32 or 64 bytes")
	}
	m := hmac.New(sha256.New, key)
	m.Write([]byte(value))
	return base64.StdEncoding.EncodeToString(m.Sum(nil)), nil
}

// sivKey is the 64-byte AES-SIV key (AES-256 for S2V and for CTR).
func sivKey(key []byte) ([]byte, error) {
	switch len(key) {
	case 16, 24, 32:
		h := sha512.Sum512(key)
		return h[:], nil
	case 64:
		return key, nil
	}
	return nil, errors.New("the crypto key must be 16, 24, 32 or 64 bytes")
}

// dbl is doubling in GF(2^128) (RFC 5297 section 2.3).
func dbl(b []byte) []byte {
	out := make([]byte, 16)
	carry := b[0] >> 7
	for i := 0; i < 15; i++ {
		out[i] = b[i]<<1 | b[i+1]>>7
	}
	out[15] = b[15] << 1
	if carry == 1 {
		out[15] ^= 0x87
	}
	return out
}

// cmac is AES-CMAC (RFC 4493).
func cmac(c cipher.Block, msg []byte) []byte {
	l := make([]byte, 16)
	c.Encrypt(l, l)
	k1 := dbl(l)
	k2 := dbl(k1)
	n := (len(msg) + 15) / 16
	complete := n > 0 && len(msg)%16 == 0
	if n == 0 {
		n = 1
	}
	last := make([]byte, 16)
	if complete {
		copy(last, msg[(n-1)*16:])
		subtle.XORBytes(last, last, k1)
	} else {
		rest := msg[(n-1)*16:]
		copy(last, rest)
		last[len(rest)] = 0x80
		subtle.XORBytes(last, last, k2)
	}
	x := make([]byte, 16)
	for i := 0; i < n-1; i++ {
		subtle.XORBytes(x, x, msg[i*16:(i+1)*16])
		c.Encrypt(x, x)
	}
	subtle.XORBytes(x, x, last)
	c.Encrypt(x, x)
	return x
}

// s2v is RFC 5297's S2V over the associated data and the plaintext.
func s2v(c cipher.Block, ad [][]byte, p []byte) []byte {
	d := cmac(c, make([]byte, 16))
	for _, a := range ad {
		d = dbl(d)
		subtle.XORBytes(d, d, cmac(c, a))
	}
	var t []byte
	if len(p) >= 16 {
		t = append([]byte(nil), p...)
		subtle.XORBytes(t[len(t)-16:], t[len(t)-16:], d)
	} else {
		t = make([]byte, 16)
		copy(t, p)
		t[len(p)] = 0x80
		subtle.XORBytes(t, t, dbl(d))
	}
	return cmac(c, t)
}

func sivCTR(k2 cipher.Block, v, in []byte) []byte {
	q := append([]byte(nil), v...)
	q[8] &= 0x7f
	q[12] &= 0x7f
	out := make([]byte, len(in))
	cipher.NewCTR(k2, q).XORKeyStream(out, in)
	return out
}

// sivEncrypt is AES-SIV: V || C, with the context as associated data.
func sivEncrypt(key, plaintext, ad []byte) ([]byte, error) {
	k, err := sivKey(key)
	if err != nil {
		return nil, err
	}
	c1, _ := aes.NewCipher(k[:32])
	c2, _ := aes.NewCipher(k[32:])
	var ads [][]byte
	if ad != nil {
		ads = [][]byte{ad}
	}
	v := s2v(c1, ads, plaintext)
	return append(v, sivCTR(c2, v, plaintext)...), nil
}

func sivDecrypt(key, ciphertext, ad []byte) ([]byte, error) {
	k, err := sivKey(key)
	if err != nil {
		return nil, err
	}
	if len(ciphertext) < 16 {
		return nil, errors.New("the value is not a deterministic encryption's output")
	}
	c1, _ := aes.NewCipher(k[:32])
	c2, _ := aes.NewCipher(k[32:])
	v := ciphertext[:16]
	p := sivCTR(c2, v, ciphertext[16:])
	var ads [][]byte
	if ad != nil {
		ads = [][]byte{ad}
	}
	if subtle.ConstantTimeCompare(s2v(c1, ads, p), v) != 1 {
		return nil, errors.New("the value does not decrypt with this key and context")
	}
	return p, nil
}

// ff1 is NIST SP 800-38G's FF1 over digits in base radix.
type ff1 struct {
	c     cipher.Block
	radix int
}

func newFF1(key []byte, radix int) (*ff1, error) {
	switch len(key) {
	case 16, 24, 32:
	default:
		return nil, errors.New("the format-preserving encryption key must be 16, 24 or 32 bytes")
	}
	c, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return &ff1{c: c, radix: radix}, nil
}

func (f *ff1) num(x []int) *big.Int {
	n := new(big.Int)
	r := big.NewInt(int64(f.radix))
	for _, d := range x {
		n.Mul(n, r)
		n.Add(n, big.NewInt(int64(d)))
	}
	return n
}

func (f *ff1) str(n *big.Int, m int) []int {
	out := make([]int, m)
	r := big.NewInt(int64(f.radix))
	v := new(big.Int).Set(n)
	d := new(big.Int)
	for i := m - 1; i >= 0; i-- {
		v.DivMod(v, r, d)
		out[i] = int(d.Int64())
	}
	return out
}

// prf is CBC-MAC with a zero IV over whole blocks.
func (f *ff1) prf(x []byte) []byte {
	y := make([]byte, 16)
	for i := 0; i < len(x); i += 16 {
		subtle.XORBytes(y, y, x[i:i+16])
		f.c.Encrypt(y, y)
	}
	return y
}

func (f *ff1) crypt(x []int, tweak []byte, decrypt bool) []int {
	n := len(x)
	u := n / 2
	v := n - u
	a := append([]int(nil), x[:u]...)
	b := append([]int(nil), x[u:]...)
	// b = ceil(ceil(v * log2(radix)) / 8)
	bl := (new(big.Int).Exp(big.NewInt(int64(f.radix)), big.NewInt(int64(v)), nil).Sub(new(big.Int).Exp(big.NewInt(int64(f.radix)), big.NewInt(int64(v)), nil), big.NewInt(1)).BitLen() + 7) / 8
	d := 4*((bl+3)/4) + 4
	t := len(tweak)
	p := []byte{1, 2, 1, byte(f.radix >> 16), byte(f.radix >> 8), byte(f.radix), 10, byte(u)}
	p = binary.BigEndian.AppendUint32(p, uint32(n))
	p = binary.BigEndian.AppendUint32(p, uint32(t))
	pad := ((-t-bl-1)%16 + 16) % 16
	radix := big.NewInt(int64(f.radix))
	round := func(i int, src []int) *big.Int {
		q := append(append([]byte(nil), tweak...), make([]byte, pad)...)
		q = append(q, byte(i))
		nb := f.num(src).Bytes()
		q = append(q, make([]byte, bl-len(nb))...)
		q = append(q, nb...)
		r := f.prf(append(append([]byte(nil), p...), q...))
		s := append([]byte(nil), r...)
		for j := 1; len(s) < d; j++ {
			blk := make([]byte, 16)
			binary.BigEndian.PutUint64(blk[8:], uint64(j))
			subtle.XORBytes(blk, blk, r)
			f.c.Encrypt(blk, blk)
			s = append(s, blk...)
		}
		return new(big.Int).SetBytes(s[:d])
	}
	if !decrypt {
		for i := 0; i < 10; i++ {
			m := u
			if i%2 == 1 {
				m = v
			}
			y := round(i, b)
			c := new(big.Int).Add(f.num(a), y)
			c.Mod(c, new(big.Int).Exp(radix, big.NewInt(int64(m)), nil))
			a, b = b, f.str(c, m)
		}
		return append(a, b...)
	}
	for i := 9; i >= 0; i-- {
		m := u
		if i%2 == 1 {
			m = v
		}
		y := round(i, a)
		c := new(big.Int).Sub(f.num(b), y)
		c.Mod(c, new(big.Int).Exp(radix, big.NewInt(int64(m)), nil))
		a, b = f.str(c, m), a
	}
	return append(a, b...)
}

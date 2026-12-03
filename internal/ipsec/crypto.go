package ipsec

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"errors"
	"fmt"
	"hash"
	"math/big"
)

// prfFunc is an IKE pseudorandom function (RFC 7296 §2.13): all the PRFs
// this package supports are HMACs.
type prfFunc struct {
	h    func() hash.Hash
	size int
}

func prfFor(id uint16) (prfFunc, error) {
	switch id {
	case prfHMACSHA256:
		return prfFunc{sha256.New, sha256.Size}, nil
	case prfHMACSHA384:
		return prfFunc{sha512.New384, sha512.Size384}, nil
	}
	return prfFunc{}, fmt.Errorf("unsupported PRF %d", id)
}

func (f prfFunc) sum(key []byte, data ...[]byte) []byte {
	m := hmac.New(f.h, key)
	for _, d := range data {
		m.Write(d)
	}
	return m.Sum(nil)
}

// plus is prf+ (RFC 7296 §2.13): T1 = prf(K, S | 0x01), Tn = prf(K, Tn-1 |
// S | n), concatenated until n octets are produced.
func (f prfFunc) plus(key, seed []byte, n int) []byte {
	out := make([]byte, 0, n+f.size)
	var t []byte
	for i := 1; len(out) < n; i++ {
		if i > 255 {
			panic("ipsec: prf+ asked for too much key material")
		}
		t = f.sum(key, t, seed, []byte{byte(i)})
		out = append(out, t...)
	}
	return out[:n]
}

// dhKey is one side's ephemeral Diffie-Hellman key.
type dhKey interface {
	public() []byte
	shared(peer []byte) ([]byte, error)
}

// newDHKey makes a fresh key in group id.
func newDHKey(id uint16) (dhKey, error) {
	switch id {
	case dhMODP2048:
		return newMODPKey()
	case dhECP256:
		return newECDHKey(ecdh.P256(), true)
	case dhECP384:
		return newECDHKey(ecdh.P384(), true)
	case dhX25519:
		return newECDHKey(ecdh.X25519(), false)
	}
	return nil, fmt.Errorf("unsupported DH group %d", id)
}

// dhPublicLen is the length of a KE payload's key exchange data in group
// id, checked before the data reaches the group's parser.
func dhPublicLen(id uint16) int {
	switch id {
	case dhMODP2048:
		return 256
	case dhECP256:
		return 64
	case dhECP384:
		return 96
	case dhX25519:
		return 32
	}
	return -1
}

// modp2048P is the 2048-bit MODP group's prime (RFC 3526 §3); its
// generator is 2.
var modp2048P, _ = new(big.Int).SetString(""+
	"FFFFFFFFFFFFFFFFC90FDAA22168C234C4C6628B80DC1CD1"+
	"29024E088A67CC74020BBEA63B139B22514A08798E3404DD"+
	"EF9519B3CD3A431B302B0A6DF25F14374FE1356D6D51C245"+
	"E485B576625E7EC6F44C42E9A637ED6B0BFF5CB6F406B7ED"+
	"EE386BFB5A899FA5AE9F24117C4B1FE649286651ECE45B3D"+
	"C2007CB8A163BF0598DA48361C55D39A69163FA8FD24CF5F"+
	"83655D23DCA3AD961C62F356208552BB9ED529077096966D"+
	"670C354E4ABC9804F1746C08CA18217C32905E462E36CE3B"+
	"E39E772C180E86039B2783A2EC07A28FB5C55DF06F4C52C9"+
	"DE2BCBF6955817183995497CEA956AE515D2261898FA0510"+
	"15728E5A8AACAA68FFFFFFFFFFFFFFFF", 16)

type modpKey struct{ x, y *big.Int }

func newMODPKey() (dhKey, error) {
	// A 384-bit exponent exceeds twice the group's ~110-bit strength, the
	// RFC 3526 §8 guidance, at a fraction of a full-size exponent's cost.
	b := make([]byte, 48)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	x := new(big.Int).SetBytes(b)
	y := new(big.Int).Exp(big.NewInt(2), x, modp2048P)
	return &modpKey{x, y}, nil
}

func (k *modpKey) public() []byte { return k.y.FillBytes(make([]byte, 256)) }

func (k *modpKey) shared(peer []byte) ([]byte, error) {
	if len(peer) != 256 {
		return nil, errors.New("MODP 2048 public value has the wrong length")
	}
	y := new(big.Int).SetBytes(peer)
	pm1 := new(big.Int).Sub(modp2048P, big.NewInt(1))
	if y.Cmp(big.NewInt(1)) <= 0 || y.Cmp(pm1) >= 0 {
		return nil, errors.New("MODP 2048 public value out of range")
	}
	return new(big.Int).Exp(y, k.x, modp2048P).FillBytes(make([]byte, 256)), nil
}

// ecdhKey is a NIST curve or Curve25519 key. On the NIST curves IKEv2
// carries the point as x | y without the uncompressed-point 0x04 octet
// (RFC 5903 §7) and the shared secret is the x coordinate (§9), which is
// what crypto/ecdh returns.
type ecdhKey struct {
	priv  *ecdh.PrivateKey
	curve ecdh.Curve
	nist  bool
}

func newECDHKey(c ecdh.Curve, nist bool) (dhKey, error) {
	k, err := c.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return &ecdhKey{k, c, nist}, nil
}

func (k *ecdhKey) public() []byte {
	b := k.priv.PublicKey().Bytes()
	if k.nist {
		return b[1:]
	}
	return b
}

func (k *ecdhKey) shared(peer []byte) ([]byte, error) {
	if k.nist {
		peer = append([]byte{4}, peer...)
	}
	pub, err := k.curve.NewPublicKey(peer)
	if err != nil {
		return nil, err
	}
	return k.priv.ECDH(pub)
}

// encrKeyLen is the key material an encryption transform takes; for
// AES-GCM that is the AES key followed by the 4-octet salt (RFC 4106
// §8.1, RFC 5282 §7.1).
func encrKeyLen(encr uint16, keyLen int) int {
	if encr == encrAESGCM16 {
		return keyLen + 4
	}
	return keyLen
}

func integKeyLen(integ uint16) int {
	if integ == integHMACSHA256128 {
		return sha256.Size
	}
	return 0
}

// cryptor seals and opens one direction of an SK payload or an ESP SA:
// either AES-GCM with a 16-octet ICV and an 8-octet explicit IV, or
// AES-CBC with HMAC-SHA2-256-128.
type cryptor struct {
	aead  cipher.AEAD
	salt  []byte
	block cipher.Block
	integ []byte
}

func newCryptor(encr uint16, encKey, integKey []byte) (*cryptor, error) {
	if encr == encrAESGCM16 {
		n := len(encKey) - 4
		b, err := aes.NewCipher(encKey[:n])
		if err != nil {
			return nil, err
		}
		a, err := cipher.NewGCM(b)
		if err != nil {
			return nil, err
		}
		return &cryptor{aead: a, salt: append([]byte(nil), encKey[n:]...)}, nil
	}
	b, err := aes.NewCipher(encKey)
	if err != nil {
		return nil, err
	}
	return &cryptor{block: b, integ: append([]byte(nil), integKey...)}, nil
}

// ivLen and icvLen are the explicit IV and integrity check lengths.
func (c *cryptor) ivLen() int {
	if c.aead != nil {
		return 8
	}
	return aes.BlockSize
}

func (c *cryptor) icvLen() int { return 16 }

// blockLen is what the padded plaintext must be a multiple of: the AES
// block for CBC; for GCM, 4 octets, the alignment ESP needs (RFC 4303
// §2.4), which IKE's SK payload accepts as well.
func (c *cryptor) blockLen() int {
	if c.aead != nil {
		return 4
	}
	return aes.BlockSize
}

// seal appends iv | ciphertext | icv for plaintext (already padded) to
// dst, where dst holds the authenticated header that precedes the IV: for
// GCM that header is the additional authenticated data, for CBC the HMAC
// covers it together with the IV and ciphertext.
func (c *cryptor) seal(dst, iv, plaintext []byte) []byte {
	if c.aead != nil {
		nonce := append(append(make([]byte, 0, 12), c.salt...), iv...)
		aad := dst
		out := append(dst[:len(dst):len(dst)], iv...)
		return c.aead.Seal(out, nonce, plaintext, aad)
	}
	out := append(dst, iv...)
	start := len(out)
	out = append(out, make([]byte, len(plaintext))...)
	cipher.NewCBCEncrypter(c.block, iv).CryptBlocks(out[start:], plaintext)
	m := hmac.New(sha256.New, c.integ)
	m.Write(out)
	return m.Sum(out)[:len(out)+16]
}

// open checks and decrypts msg, where msg[:hdr] is the authenticated
// header and the rest is iv | ciphertext | icv. It returns the padded
// plaintext.
func (c *cryptor) open(msg []byte, hdr int) ([]byte, error) {
	iv := c.ivLen()
	if len(msg) < hdr+iv+c.icvLen() {
		return nil, errors.New("too short")
	}
	if c.aead != nil {
		nonce := append(append(make([]byte, 0, 12), c.salt...), msg[hdr:hdr+iv]...)
		return c.aead.Open(nil, nonce, msg[hdr+iv:], msg[:hdr])
	}
	body := msg[:len(msg)-16]
	m := hmac.New(sha256.New, c.integ)
	m.Write(body)
	if subtle.ConstantTimeCompare(m.Sum(nil)[:16], msg[len(msg)-16:]) != 1 {
		return nil, errors.New("integrity check failed")
	}
	ct := body[hdr+iv:]
	if len(ct) == 0 || len(ct)%aes.BlockSize != 0 {
		return nil, errors.New("ciphertext is not a whole number of blocks")
	}
	pt := make([]byte, len(ct))
	cipher.NewCBCDecrypter(c.block, body[hdr:hdr+iv]).CryptBlocks(pt, ct)
	return pt, nil
}

func randBytes(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("ipsec: crypto/rand failed: " + err.Error())
	}
	return b
}

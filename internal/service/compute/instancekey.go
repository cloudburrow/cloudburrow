package compute

// An instance's instanceEncryptionKey (#2568), as
// https://docs.cloud.google.com/compute/docs/reference/rest/v1/instances
// documents it (read 2026-12-16): "Encrypts suspended data for an instance
// with a customer-managed encryption key", a CustomerEncryptionKey as a
// disk's diskEncryptionKey is (kmsKeyName, or the deprecated rawKey and
// rsaEncryptedKey); instances.resume (beta) takes it again: "Decrypts data
// associated with an instance that is protected with a customer-supplied
// encryption key", and the instance can't be resumed without it.
//
// As a disk's key does (diskcmek.go, diskkeys.go), the instance gets a
// data key of its own, wrapped by the Cloud KMS key's primary version (the
// instance answers kmsKeyName with that version) or by the customer's key
// (the instance answers only its sha256). Suspending unwraps it, so a
// disabled or destroyed key version refuses suspend and resume, and a
// customer-supplied key must be given again to resume. A suspended VM here
// is a frozen container whose memory never leaves the host's RAM, so no
// suspended data is written anywhere for the data key to encrypt: the key
// is checked, not used for storage.

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"net/http"
)

const (
	// instanceWrappedKey is an instance's wrapped data key (private).
	instanceWrappedKey = "_instanceWrappedKey"
	// instanceCSEK marks an instance whose instanceEncryptionKey is
	// customer-supplied (private).
	instanceCSEK = "_instanceCSEK"
)

// applyInstanceKeyLocked gives a new instance o the instanceEncryptionKey
// the insert body b names, in region.
func (s *Server) applyInstanceKeyLocked(o, b obj, region string) error {
	ek, _ := b["instanceEncryptionKey"].(map[string]any)
	const field = "resource.instanceEncryptionKey"
	n := 0
	for _, f := range []string{"kmsKeyName", "rawKey", "rsaEncryptedKey"} {
		if str(ek, f) != "" {
			n++
		}
	}
	if n > 1 {
		return invalid("Invalid value for field '%s': at most one of kmsKeyName, rawKey and rsaEncryptedKey may be set.", field)
	}
	if n == 0 {
		if str(ek, "sha256") != "" || str(ek, "kmsKeyServiceAccount") != "" {
			return invalid("Invalid value for field '%s': give kmsKeyName, rawKey or rsaEncryptedKey.", field)
		}
		return nil
	}
	dek := make([]byte, 32)
	if _, err := rand.Read(dek); err != nil {
		return err
	}
	key := str(ek, "kmsKeyName")
	if key == "" {
		ck, err := s.customerKeyLocked(ek, field)
		if err != nil {
			return err
		}
		w, err := wrapCustomer(ck, dek)
		if err != nil {
			return err
		}
		o["instanceEncryptionKey"] = obj{"sha256": csekSHA256(ck)}
		o[instanceWrappedKey] = w
		o[instanceCSEK] = true
		return nil
	}
	if err := checkDiskKeyName(key, region, field+".kmsKeyName"); err != nil {
		return err
	}
	k, err := s.kmsLocked(key)
	if err != nil {
		return err
	}
	ctx, cancel := kmsCtx()
	defer cancel()
	wrapped, version, err := k.Encrypt(ctx, key, dek)
	if err != nil {
		return kmsError(key, err)
	}
	out := obj{"kmsKeyName": version}
	if sa := str(ek, "kmsKeyServiceAccount"); sa != "" {
		out["kmsKeyServiceAccount"] = sa
	}
	o["instanceEncryptionKey"] = out
	o[instanceWrappedKey] = base64.StdEncoding.EncodeToString(wrapped)
	return nil
}

// checkInstanceKeyLocked unwraps instance o's data key, when it has one:
// with Cloud KMS (a disabled or destroyed version refuses it) or with the
// customer-supplied key ck (field), which must then be given.
func (s *Server) checkInstanceKeyLocked(o obj, ck map[string]any, field string) error {
	w := str(o, instanceWrappedKey)
	if w == "" {
		return nil
	}
	rel := str(o, "selfLink")
	if b, _ := o[instanceCSEK].(bool); b {
		k, err := s.customerKeyLocked(ck, field)
		if err != nil {
			return err
		}
		if k == nil {
			return errf(http.StatusBadRequest, "resourceIsEncryptedWithCustomerEncryptionKey",
				"'%s' is protected with a customer supplied encryption key, but none was provided.", rel)
		}
		ek, _ := o["instanceEncryptionKey"].(map[string]any)
		if subtle.ConstantTimeCompare([]byte(csekSHA256(k)), []byte(str(ek, "sha256"))) != 1 {
			return errf(http.StatusBadRequest, "customerEncryptionKeyIsIncorrect",
				"The customer-supplied encryption key provided for '%s' is incorrect.", rel)
		}
		if _, err := unwrapCustomer(k, w); err != nil {
			return errf(http.StatusBadRequest, "customerEncryptionKeyIsIncorrect",
				"The customer-supplied encryption key provided for '%s' is incorrect.", rel)
		}
		return nil
	}
	ek, _ := o["instanceEncryptionKey"].(map[string]any)
	key := cryptoKeyOf(str(ek, "kmsKeyName"))
	k, err := s.kmsLocked(key)
	if err != nil {
		return err
	}
	ct, err := base64.StdEncoding.DecodeString(w)
	if err != nil {
		return err
	}
	ctx, cancel := kmsCtx()
	defer cancel()
	if _, err := k.Decrypt(ctx, key, ct); err != nil {
		return kmsError(key, err)
	}
	return nil
}

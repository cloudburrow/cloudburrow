package workloadca

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"sigs.k8s.io/yaml"
)

func testCA(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: "CloudBurrow Google API relay CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestBundleHasThePublicRootsAndTheCA2689(t *testing.T) {
	ca := testCA(t)
	b, err := Bundle(ca)
	if err != nil {
		t.Fatal(err)
	}
	var certs []*x509.Certificate
	for rest := b; ; {
		var blk *pem.Block
		blk, rest = pem.Decode(rest)
		if blk == nil {
			break
		}
		c, err := x509.ParseCertificate(blk.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		certs = append(certs, c)
	}
	if len(certs) < 100 {
		t.Fatalf("the bundle has %d certificates, want the NSS roots plus the CA", len(certs))
	}
	if last := certs[len(certs)-1]; last.Subject.CommonName != "CloudBurrow Google API relay CA" {
		t.Errorf("the bundle ends with %q, want the relay's CA", last.Subject.CommonName)
	}
	want := map[string]bool{"GTS Root R1": false, "ISRG Root X1": false}
	for _, c := range certs {
		if _, ok := want[c.Subject.CommonName]; ok {
			want[c.Subject.CommonName] = true
		}
	}
	for cn, ok := range want {
		if !ok {
			t.Errorf("the bundle lacks the public root %q", cn)
		}
	}
	if _, err := Bundle([]byte("not pem")); err == nil {
		t.Error("a non-PEM CA made a bundle")
	}
}

func TestTrustStoreDecodes2689(t *testing.T) {
	ca := testCA(t)
	ts, err := TrustStore(ca)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := decodeTrustStore(ts, TrustStorePassword)
	if err != nil {
		t.Fatalf("the trust store does not decode: %v", err)
	}
	if len(entries) < 100 {
		t.Fatalf("the trust store holds %d certificates", len(entries))
	}
	last := entries[len(entries)-1]
	if last.alias != "cloudburrow-googleapis-relay" {
		t.Errorf("the CA's alias is %q", last.alias)
	}
	c, err := x509.ParseCertificate(last.der)
	if err != nil || c.Subject.CommonName != "CloudBurrow Google API relay CA" {
		t.Errorf("the last entry is not the CA: %v", err)
	}
	if _, err := decodeTrustStore(ts, "wrong"); err == nil {
		t.Error("the trust store decoded under the wrong password: no MAC")
	}
}

// decodeTrustStore checks the PFX's MAC under password and returns its
// certBags, requiring each to carry Java's trusted-usage attribute.
func decodeTrustStore(der []byte, password string) ([]trustEntry, error) {
	var pfx p12PFX
	if _, err := asn1.Unmarshal(der, &pfx); err != nil {
		return nil, err
	}
	var authSafe []byte
	if _, err := asn1.Unmarshal(pfx.AuthSafe.Content.Bytes, &authSafe); err != nil {
		return nil, err
	}
	mac := hmac.New(sha1.New, p12KDF(bmpString(password), pfx.MacData.Salt, 3, pfx.MacData.Iterations, 20))
	mac.Write(authSafe)
	if !hmac.Equal(mac.Sum(nil), pfx.MacData.Mac.Digest) {
		return nil, errInvalidMAC
	}
	var infos []p12ContentInfo
	if _, err := asn1.Unmarshal(authSafe, &infos); err != nil {
		return nil, err
	}
	var out []trustEntry
	for _, ci := range infos {
		var contents []byte
		if _, err := asn1.Unmarshal(ci.Content.Bytes, &contents); err != nil {
			return nil, err
		}
		var bags []p12SafeBag
		if _, err := asn1.Unmarshal(contents, &bags); err != nil {
			return nil, err
		}
		for _, bag := range bags {
			var cb p12CertBag
			if _, err := asn1.Unmarshal(bag.Value.Bytes, &cb); err != nil {
				return nil, err
			}
			var certDER []byte
			if _, err := asn1.Unmarshal(cb.Data.Bytes, &certDER); err != nil {
				return nil, err
			}
			e := trustEntry{der: certDER}
			trusted := false
			for _, a := range bag.Attributes {
				switch {
				case a.ID.Equal(oidFriendlyName):
					var name asn1.RawValue
					if _, err := asn1.Unmarshal(a.Values.Bytes, &name); err != nil {
						return nil, err
					}
					var runes []uint16
					for i := 0; i+1 < len(name.Bytes); i += 2 {
						runes = append(runes, uint16(name.Bytes[i])<<8|uint16(name.Bytes[i+1]))
					}
					e.alias = string(utf16.Decode(runes))
				case a.ID.Equal(oidJavaTrustedUsage):
					var usage asn1.ObjectIdentifier
					if _, err := asn1.Unmarshal(a.Values.Bytes, &usage); err != nil {
						return nil, err
					}
					trusted = usage.Equal(oidAnyExtKeyUsage)
				}
			}
			if !trusted || e.alias == "" {
				return nil, errUntrustedBag
			}
			out = append(out, e)
		}
	}
	return out, nil
}

var (
	errInvalidMAC   = errors.New("the MAC does not verify")
	errUntrustedBag = errors.New("a certBag without an alias or Java's trusted usage")
)

func TestEnvNamesEveryRuntime2689(t *testing.T) {
	env := Env(MountPath)
	for k, want := range map[string]string{
		"SSL_CERT_FILE":                    MountPath + "/bundle.pem",
		"SSL_CERT_DIR":                     "/etc/ssl/certs:/etc/pki/tls/certs:" + MountPath,
		"NODE_EXTRA_CA_CERTS":              MountPath + "/ca.pem",
		"REQUESTS_CA_BUNDLE":               MountPath + "/bundle.pem",
		"CURL_CA_BUNDLE":                   MountPath + "/bundle.pem",
		"GRPC_DEFAULT_SSL_ROOTS_FILE_PATH": MountPath + "/bundle.pem",
		"PHP_INI_SCAN_DIR":                 ":" + MountPath,
	} {
		if env[k] != want {
			t.Errorf("%s = %q, want %q", k, env[k], want)
		}
	}
	if env["JDK_JAVA_OPTIONS"] != env["JAVA_TOOL_OPTIONS"] {
		t.Error("JDK_JAVA_OPTIONS must name the trust store as JAVA_TOOL_OPTIONS does")
	}
	if j := env["JAVA_TOOL_OPTIONS"]; !strings.Contains(j, "-Djavax.net.ssl.trustStore="+MountPath+"/truststore.p12") ||
		!strings.Contains(j, "trustStoreType=PKCS12") {
		t.Errorf("JAVA_TOOL_OPTIONS = %q", env["JAVA_TOOL_OPTIONS"])
	}
	if !IsEnv("SSL_CERT_FILE", MountPath+"/bundle.pem") || IsEnv("SSL_CERT_FILE", "/x") || IsEnv("PATH", "") {
		t.Error("IsEnv")
	}
	if len(EnvNames()) != len(env) {
		t.Error("EnvNames")
	}
}

func TestConfigMapManifest2689(t *testing.T) {
	ca := testCA(t)
	m, err := ConfigMap("cloudburrow-run", ca)
	if err != nil {
		t.Fatal(err)
	}
	var cm struct {
		Kind     string
		Metadata struct{ Name, Namespace string }
		Data     map[string]string
		Binary   map[string][]byte `json:"binaryData"`
	}
	if err := yaml.Unmarshal([]byte(m), &cm); err != nil {
		t.Fatalf("%v\n%s", err, m[:200])
	}
	if cm.Kind != "ConfigMap" || cm.Metadata.Name != ConfigMapName || cm.Metadata.Namespace != "cloudburrow-run" {
		t.Errorf("metadata %+v", cm.Metadata)
	}
	if strings.TrimSpace(cm.Data[CAFile]) != strings.TrimSpace(string(ca)) {
		t.Error("ca.pem is not the CA")
	}
	if !strings.HasSuffix(strings.TrimSpace(cm.Data[BundleFile]), strings.TrimSpace(string(ca))) {
		t.Error("bundle.pem does not end with the CA")
	}
	if !strings.Contains(cm.Data[PHPIniFile], "curl.cainfo="+MountPath+"/bundle.pem") {
		t.Error("the PHP ini")
	}
	if _, err := decodeTrustStore(cm.Binary[TrustStoreFile], TrustStorePassword); err != nil {
		t.Errorf("binaryData's trust store: %v", err)
	}
	if len(m) > 900*1024 {
		t.Errorf("the ConfigMap is %d bytes, near Kubernetes' 1 MiB limit", len(m))
	}
	if !strings.Contains(PodVolume("      "), "optional: true") || !strings.Contains(PodVolumeMount("  "), "readOnly: true") {
		t.Error("the pod volume must be optional and its mount read-only")
	}
}

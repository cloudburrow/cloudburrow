// Package workloadca makes a workload trust the shared Google API relay's
// CA (#2689) without taking away the trust it already has.
//
// The instance's DNS answers every *.googleapis.com name with the relay
// (internal/googlerelay), which presents a certificate from its own CA. A
// workload's TLS library trusts the public CAs its image ships, not that
// one, so a served API's name failed at the handshake. On Google Cloud a
// workload reaches googleapis.com under Google's public CAs with no setting
// of its own; here it is given the relay's CA beside its usual roots, by the
// one mechanism every caller shares:
//
//   - a ConfigMap (ConfigMapName) holding the CA (CAFile), a bundle of the
//     public roots plus the CA (BundleFile), a PKCS#12 trust store of the
//     same certificates (TrustStoreFile) and a PHP ini (PHPIniFile), mounted
//     read-only at MountPath (optional, so a pod still starts without it);
//   - the environment each runtime reads (Env).
//
// The public roots are Mozilla's NSS set, from the Go team's
// golang.org/x/crypto/x509roots/fallback/bundle (BSD-3-Clause), the source
// Debian's, Alpine's and RHEL's ca-certificates packages are built from.
// Constrained roots (a distrust-after date OpenSSL cannot express) are left
// out. What the image ships keeps working besides: SSL_CERT_DIR still names
// the system directories (OpenSSL, Go, .NET and Ruby read both the file and
// the directories), and Node's NODE_EXTRA_CA_CERTS only adds.
//
// Java has no additive setting: javax.net.ssl.trustStore replaces cacerts,
// so the trust store holds the same public roots plus the CA. Go's standard
// library and golang.org/x/crypto/pkcs12 only decode PKCS#12, so the trust
// store is encoded here (trustStore, RFC 7292 with Java's trusted-cert bag
// attribute); no third-party module (software.sslmate.com/src/go-pkcs12)
// was needed.
package workloadca

import (
	"bytes"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"sort"
	"strings"

	"golang.org/x/crypto/x509roots/fallback/bundle"
)

const (
	// ConfigMapName is the ConfigMap a pod mounts the trust from.
	ConfigMapName = "cloudburrow-googleapis-ca"
	// VolumeName is the pod volume that mounts it.
	VolumeName = "cloudburrow-googleapis-ca"
	// MountPath is where a container sees it, read-only.
	MountPath = "/etc/cloudburrow/googleapis-ca"

	// CAFile is the relay's CA alone (NODE_EXTRA_CA_CERTS).
	CAFile = "ca.pem"
	// BundleFile is the public roots plus the relay's CA.
	BundleFile = "bundle.pem"
	// TrustStoreFile is BundleFile as a PKCS#12 trust store for Java.
	TrustStoreFile = "truststore.p12"
	// PHPIniFile points PHP's OpenSSL and curl at BundleFile.
	PHPIniFile = "cloudburrow-ca.ini"
	// TrustStorePassword is the trust store's integrity password, the JDK's
	// customary one for cacerts. It protects nothing secret.
	TrustStorePassword = "changeit"
)

// systemCertDirs are the certificate directories of the images' own trust:
// Debian, Ubuntu and Alpine's, then RHEL, Fedora and UBI's.
var systemCertDirs = []string{"/etc/ssl/certs", "/etc/pki/tls/certs"}

// Env is the environment that makes each runtime trust the relay's CA as
// well as the public roots, with the files at dir (MountPath in a pod):
//
//   - SSL_CERT_FILE: OpenSSL (Debian, Alpine and RHEL images, Python's ssl,
//     Ruby, PHP's streams, curl), Go's crypto/x509 and .NET on Linux;
//     SSL_CERT_DIR keeps the system directories beside it;
//   - NODE_EXTRA_CA_CERTS: Node, which adds it to its bundled roots;
//   - REQUESTS_CA_BUNDLE and CURL_CA_BUNDLE: Python's requests (which
//     otherwise reads certifi's file, not the system's), so google-auth's
//     and the HTTP clients' sessions; curl;
//   - GRPC_DEFAULT_SSL_ROOTS_FILE_PATH: gRPC's C core (Python, Ruby, PHP,
//     C#'s Grpc.Core), which otherwise uses its own bundled roots;
//   - JAVA_TOOL_OPTIONS: every JVM, through javax.net.ssl.trustStore; and
//     JDK_JAVA_OPTIONS, which the java launcher (9 and later) reads besides
//     it, so a workload that sets its own JAVA_TOOL_OPTIONS (a heap size)
//     keeps the trust store;
//   - PHP_INI_SCAN_DIR: a leading ':' keeps PHP's compiled scan directory
//     and adds dir, whose ini sets openssl.cafile and curl.cainfo;
//   - CLOUDSDK_CORE_CUSTOM_CA_CERTS_FILE: gcloud, bq and gsutil, which
//     read their own property, not the variables above.
//
// A caller renders these after the workload's own variables and never over
// one the workload set.
func Env(dir string) map[string]string {
	bundlePath := dir + "/" + BundleFile
	return map[string]string{
		"SSL_CERT_FILE":                      bundlePath,
		"SSL_CERT_DIR":                       strings.Join(append(append([]string(nil), systemCertDirs...), dir), ":"),
		"NODE_EXTRA_CA_CERTS":                dir + "/" + CAFile,
		"REQUESTS_CA_BUNDLE":                 bundlePath,
		"CURL_CA_BUNDLE":                     bundlePath,
		"GRPC_DEFAULT_SSL_ROOTS_FILE_PATH":   bundlePath,
		"JAVA_TOOL_OPTIONS":                  JavaOptions(dir),
		"JDK_JAVA_OPTIONS":                   JavaOptions(dir),
		"PHP_INI_SCAN_DIR":                   ":" + dir,
		"CLOUDSDK_CORE_CUSTOM_CA_CERTS_FILE": bundlePath,
	}
}

// JavaOptions are the JVM flags that name the trust store at dir.
func JavaOptions(dir string) string {
	return "-Djavax.net.ssl.trustStore=" + dir + "/" + TrustStoreFile +
		" -Djavax.net.ssl.trustStoreType=PKCS12 -Djavax.net.ssl.trustStorePassword=" + TrustStorePassword
}

// EnvNames is Env's variable names, sorted.
func EnvNames() []string {
	var out []string
	for k := range Env(MountPath) {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// IsEnv reports whether name=value is one of Env(MountPath)'s variables.
func IsEnv(name, value string) bool {
	v, ok := Env(MountPath)[name]
	return ok && v == value
}

// parseCA returns caPEM's one certificate.
func parseCA(caPEM []byte) (*x509.Certificate, error) {
	blk, _ := pem.Decode(caPEM)
	if blk == nil || blk.Type != "CERTIFICATE" {
		return nil, errors.New("workloadca: the CA is not a PEM certificate")
	}
	return x509.ParseCertificate(blk.Bytes)
}

// publicRoots are the NSS roots without a constraint, DER.
func publicRoots() [][]byte {
	var out [][]byte
	for r := range bundle.Roots() {
		if r.Constraint != nil {
			continue
		}
		out = append(out, r.Certificate)
	}
	return out
}

// Bundle is the public roots followed by the CA, PEM.
func Bundle(caPEM []byte) ([]byte, error) {
	ca, err := parseCA(caPEM)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	for _, der := range publicRoots() {
		if err := pem.Encode(&b, &pem.Block{Type: "CERTIFICATE", Bytes: der}); err != nil {
			return nil, err
		}
	}
	if err := pem.Encode(&b, &pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw}); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// TrustStore is Bundle's certificates as a PKCS#12 trust store, the CA
// under the alias "cloudburrow-googleapis-relay".
func TrustStore(caPEM []byte) ([]byte, error) {
	ca, err := parseCA(caPEM)
	if err != nil {
		return nil, err
	}
	var entries []trustEntry
	for i, der := range publicRoots() {
		entries = append(entries, trustEntry{alias: fmt.Sprintf("nss-%03d", i), der: der})
	}
	entries = append(entries, trustEntry{alias: "cloudburrow-googleapis-relay", der: ca.Raw})
	return trustStore(entries, TrustStorePassword)
}

// PHPIni is the ini PHP_INI_SCAN_DIR adds, naming the bundle at dir.
func PHPIni(dir string) string {
	return fmt.Sprintf("; CloudBurrow: trust the Google API relay's CA (#2689).\nopenssl.cafile=%s/%s\ncurl.cainfo=%s/%s\n",
		dir, BundleFile, dir, BundleFile)
}

// Files is the ConfigMap's content for caPEM: text files and binary ones.
func Files(caPEM []byte) (data map[string]string, binary map[string][]byte, err error) {
	if _, err := parseCA(caPEM); err != nil {
		return nil, nil, err
	}
	b, err := Bundle(caPEM)
	if err != nil {
		return nil, nil, err
	}
	ts, err := TrustStore(caPEM)
	if err != nil {
		return nil, nil, err
	}
	return map[string]string{CAFile: string(caPEM), BundleFile: string(b), PHPIniFile: PHPIni(MountPath)},
		map[string][]byte{TrustStoreFile: ts}, nil
}

// ConfigMap is the ConfigMap manifest holding caPEM's trust in namespace,
// labelled as CloudBurrow's.
func ConfigMap(namespace string, caPEM []byte) (string, error) {
	data, binary, err := Files(caPEM)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: %s\n  namespace: %s\n  labels:\n    cloudburrow.dev/owned: \"true\"\ndata:\n",
		ConfigMapName, namespace)
	for _, k := range sortedKeys(data) {
		fmt.Fprintf(&b, "  %s: |\n", k)
		for _, line := range strings.Split(strings.TrimRight(data[k], "\n"), "\n") {
			fmt.Fprintf(&b, "    %s\n", line)
		}
	}
	b.WriteString("binaryData:\n")
	for k, v := range binary {
		fmt.Fprintf(&b, "  %s: %s\n", k, base64.StdEncoding.EncodeToString(v))
	}
	return b.String(), nil
}

// PodVolume is the pod volume, as YAML list items at indent.
func PodVolume(indent string) string {
	return fmt.Sprintf("%s- name: %s\n%s  configMap:\n%s    name: %s\n%s    optional: true\n",
		indent, VolumeName, indent, indent, ConfigMapName, indent)
}

// PodVolumeMount is a container's mount of it, as YAML list items at indent.
func PodVolumeMount(indent string) string {
	return fmt.Sprintf("%s- name: %s\n%s  mountPath: %s\n%s  readOnly: true\n", indent, VolumeName, indent, MountPath, indent)
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

package components

import "path"

// AlloyDB AI on the AlloyDB Omni engine (#2290). Omni's own
// google_ml_integration calls Vertex AI through its ML agent, which signs
// in with a service account key: Google's steps
// (docs.cloud.google.com/alloydb/omni/containers/current/docs/
// install-with-alloydb-ai, read 2026-12-02) put the key at
// /etc/postgresql/private-key.json, owned by postgres with mode 600, and
// set omni_enable_ml_agent_process = 'on' and
// omni_google_cloud_private_key_file_path to it. An Omni server here gets
// the same, with a key CloudBurrow made (alloydb.OmniRelay.Key) and the
// Google names its agent dials resolving to CloudBurrow's relay, whose
// certificates the CA it is given signs, so its model calls are served
// locally and counted, and never reach Google.

// Where an Omni server's key and CA are put.
const (
	AlloyDBOmniMLDir     = "/etc/cloudburrow-ml"
	AlloyDBOmniMLKeyFile = "private-key.json"
	AlloyDBOmniMLCAFile  = "ca.pem"
)

// AlloyDBOmniML is what an Omni server's ML agent is given: the relay's
// in-cluster address and the names that resolve to it, the server's key
// file and the CA that signs the relay's certificates.
type AlloyDBOmniML struct {
	RelayIP string
	Names   []string
	Key     []byte
	CAPEM   string
}

// WithAlloyDBOmniML gives b, an Omni server, its ML agent's settings: the
// names as /etc/hosts entries of the relay's address, the key (0600,
// owned by postgres, as Google's steps make it) and the CA in
// AlloyDBOmniMLDir, the CA as the TLS libraries' trust (SSL_CERT_FILE,
// CURL_CA_BUNDLE, GRPC_DEFAULT_SSL_ROOTS_FILE_PATH), and Google's two
// settings. UNVERIFIED (re-read 2026-12-02): which trust store Omni's agent reads;
// no test runs Omni.
func WithAlloyDBOmniML(b Backend, ml AlloyDBOmniML) Backend {
	if ml.RelayIP == "" || len(ml.Key) == 0 {
		return b
	}
	b.HostAliases = append(append([]HostAlias{}, b.HostAliases...), HostAlias{IP: ml.RelayIP, Hostnames: ml.Names})
	keyPath := path.Join(AlloyDBOmniMLDir, AlloyDBOmniMLKeyFile)
	caPath := path.Join(AlloyDBOmniMLDir, AlloyDBOmniMLCAFile)
	b.Files = append(append([]File{}, b.Files...),
		File{Name: AlloyDBOmniMLKeyFile, Content: string(ml.Key), Mode: 0o600},
		File{Name: AlloyDBOmniMLCAFile, Content: ml.CAPEM, Mode: 0o644})
	b.FilesDir, b.FilesOwner = AlloyDBOmniMLDir, "postgres"
	env := map[string]string{}
	for k, v := range b.Env {
		env[k] = v
	}
	for _, k := range []string{"SSL_CERT_FILE", "CURL_CA_BUNDLE", "GRPC_DEFAULT_SSL_ROOTS_FILE_PATH"} {
		env[k] = caPath
	}
	b.Env = env
	if len(b.Args) == 0 {
		b.Args = []string{"postgres"}
	}
	b.Args = append(append([]string{}, b.Args...), "-c", "omni_enable_ml_agent_process=on",
		"-c", "omni_google_cloud_private_key_file_path="+keyPath)
	return b
}

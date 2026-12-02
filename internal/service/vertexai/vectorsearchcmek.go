package vertexai

// Customer-managed encryption keys on Vector Search indexes and index
// endpoints (#2364), through the shared helper internal/cmek, as
// https://docs.cloud.google.com/vertex-ai/docs/general/cmek (re-read
// 2026-12-01) documents them:
//
//   - Index and IndexEndpoint take encryption_spec.kms_key_name, a
//     CryptoKey of the instance's Cloud KMS in the resource's own region
//     ("You must not specify a dual-regional, multi-regional, or global
//     location for your key ring"). It is checked usable when the resource
//     is created and, with IAM enforcement on, usable by the Agent Platform
//     Service Agent, service-PROJECT_NUMBER@gcp-sa-aiplatform.iam.
//     gserviceaccount.com, which needs roles/cloudkms.cryptoKeyEncrypterDecrypter.
//   - What an index protects is "All data files used for Vector Search
//     indexes stored in Cloud Storage, Pub/Sub, and internal storage": its
//     datapoints are sealed with a data key the key wrapped, and only the
//     sealed form is written to vectorsearch.json.
//   - "Index and IndexEndpoint must be created with the same key": an index
//     deploys only to an endpoint with its key (or, without one, to an
//     endpoint without one).
//   - "Requests that need to access protected data fail with a
//     FAILED_PRECONDITION error that indicates the key is unavailable": a
//     query (FindNeighbors, ReadIndexDatapoints and the private endpoints'
//     Match, BatchMatch and BatchGetEmbeddings), a datapoint upsert or
//     removal, a batch update and a deployment unwrap the data key first,
//     and are refused while the key version that wrapped it is disabled or
//     destroyed. Reading the index's or endpoint's own fields, undeploying
//     and deleting do not touch the data, and still work.
//
// UNVERIFIED (re-read 2026-12-01, the same page): Google states that
// sentence for its serving resources and gives no text for Vector Search
// itself; the codes and texts below follow it and the shared helper.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"strings"

	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/cmek"
)

// aiplatformAgentDomain is the Agent Platform Service Agent's domain.
const aiplatformAgentDomain = "gcp-sa-aiplatform.iam.gserviceaccount.com"

// vsKeyOf is a resource's customer-managed key, "" for none.
func vsKeyOf(spec *aiplatformpb.EncryptionSpec) string {
	return strings.TrimSpace(spec.GetKmsKeyName())
}

// vsCheckKey checks a new resource's key: a CryptoKey in its location,
// usable by the project's Agent Platform Service Agent. It answers the
// sealed probe the resource keeps, whose opening checks the key on each
// use.
func (s *Server) vsCheckKey(ctx context.Context, field, name, project, location, key string) (cmek.Sealed, error) {
	if err := cmek.CheckName(field, key, location); err != nil {
		return cmek.Sealed{}, cmekError(name, err)
	}
	agent := cmek.ServiceAgent(project, aiplatformAgentDomain)
	if err := s.keysOf().Usable(ctx, project, agent, key); err != nil {
		return cmek.Sealed{}, cmekError(name, err)
	}
	probe, err := s.keysOf().Seal(ctx, project, agent, key, nil, []byte(name))
	if err != nil {
		return cmek.Sealed{}, cmekError(name, err)
	}
	return probe, nil
}

// vsOpenProbe checks the key of the resource name through its probe.
func (s *Server) vsOpenProbe(ctx context.Context, name string, probe cmek.Sealed) error {
	project := strings.Split(name, "/")[1]
	_, err := s.openSealed(ctx, project, cmek.ServiceAgent(project, aiplatformAgentDomain), name, name, probe)
	return err
}

// vsUnlock checks v's key, when it has one, and, for an index loaded with
// its datapoints sealed, opens them. The caller holds st.mu.
func (s *Server) vsUnlock(ctx context.Context, v *vsIndex) error {
	if v.probe == nil {
		return nil
	}
	name := v.ix.GetName()
	if err := s.vsOpenProbe(ctx, name, *v.probe); err != nil {
		return err
	}
	if !v.locked {
		return nil
	}
	project := strings.Split(name, "/")[1]
	var pt []byte
	if v.sealed != nil {
		var err error
		pt, err = s.openSealed(ctx, project, cmek.ServiceAgent(project, aiplatformAgentDomain), "index "+name, name+"/datapoints", *v.sealed)
		if err != nil {
			return err
		}
	}
	points, err := vsDecodePoints(v.space, pt)
	if err != nil {
		return apierror.Internal(err, "decoding the datapoints of %s", name)
	}
	v.points, v.locked = points, false
	return nil
}

// vsUnlockEndpoint checks an endpoint's key, when it has one.
func (s *Server) vsUnlockEndpoint(ctx context.Context, st *vsStore, endpoint string) error {
	probe, ok := st.probes[endpoint]
	if !ok {
		return nil
	}
	return s.vsOpenProbe(ctx, endpoint, probe)
}

// vsDecodePoints reads datapoints as the state file keeps them: a JSON
// array of IndexDatapoint JSON.
func vsDecodePoints(sp vsSpace, b []byte) (map[string]*vsPoint, error) {
	out := map[string]*vsPoint{}
	if len(b) == 0 {
		return out, nil
	}
	var raw []json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, err
	}
	for _, d := range raw {
		dp := &aiplatformpb.IndexDatapoint{}
		if err := protojson.Unmarshal(d, dp); err != nil {
			return nil, err
		}
		out[dp.GetDatapointId()] = newVSPoint(sp, dp)
	}
	return out, nil
}

// vsSealPoints seals an index's datapoints (encoded) for the state file,
// again only when they changed since they were last sealed. The caller
// holds st.mu. A key that cannot be used now keeps the last sealed form.
func (s *Server) vsSealPoints(v *vsIndex, encoded []byte) {
	sum := sha256.Sum256(encoded)
	if v.sealed != nil && sum == v.sealedSum {
		return
	}
	name := v.ix.GetName()
	project := strings.Split(name, "/")[1]
	ctx, cancel := cmekContext()
	defer cancel()
	sealed, err := s.keysOf().Seal(ctx, project, cmek.ServiceAgent(project, aiplatformAgentDomain), vsKeyOf(v.ix.GetEncryptionSpec()), encoded,
		[]byte(name+"/datapoints"))
	if err != nil {
		return
	}
	v.sealed, v.sealedSum = &sealed, sum
}

// vsSameKey checks "Index and IndexEndpoint must be created with the same
// key" for a deployment.
func vsSameKey(ix *aiplatformpb.Index, e *aiplatformpb.IndexEndpoint) error {
	ik, ek := vsKeyOf(ix.GetEncryptionSpec()), vsKeyOf(e.GetEncryptionSpec())
	if ik == ek {
		return nil
	}
	what := func(k string) string {
		if k == "" {
			return "no customer-managed key"
		}
		return "the key " + k
	}
	return apierror.InvalidArgument("The Index %s is encrypted with %s and the IndexEndpoint %s with %s: an Index and the IndexEndpoint it is "+
		"deployed to must be created with the same key", ix.GetName(), what(ik), e.GetName(), what(ek))
}

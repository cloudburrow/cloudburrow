package modelgarden

import (
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// Google's own Model Garden models that Deploy takes by
// DeployRequest.publisher_model_name (#2292), "publishers/{publisher}/
// models/{model}@{version_id}". Model Garden's TimesFM entries are
// publishers/google/models/timesfm (the model card AlloyDB's
// perform-time-series-forecasting page opens, whose console Deploy offers
// the resource ID google/timesfm-2.0) and publishers/google/models/timesfm2
// (the model_garden_source_model_name of Google's TimesFM 2.0 notebook);
// Google serves them from its own JAX checkpoints
// (gs://vertex-model-garden-public-*/timesfm/timesfm-1.0-200m and
// timesfm-2.0-500m-jax). CloudBurrow serves the same checkpoints' PyTorch
// releases from Hugging Face, Apache-2.0 and not gated, at commits read on
// 2026-11-29 from the Hub's API anonymously, through the timesfm runtimes.
//
// The version IDs are the checkpoints' variant names, as Model Garden's
// other versions are (google/gemma2@gemma-2-9b), and the console's
// resource IDs are accepted as versions too.
// UNVERIFIED (re-read 2026-11-29: https://docs.cloud.google.com/alloydb/docs/ai/perform-time-series-forecasting
// and the model_garden_timesfm notebooks): Google documents neither the TimesFM version IDs nor which version a
// name with none deploys; a name with no version (or @001) deploys
// TimesFM 2.0, the resource ID Google's page deploys and timesfm2's
// checkpoint.

// PublisherCheckpoint is one deployable version of a publisher model.
type PublisherCheckpoint struct {
	// Model is the publisher model, publishers/google/models/{model}.
	Model string
	// Version is its version ID, ResourceID the console's name for it.
	Version, ResourceID string
	// Title names it in the console.
	Title string
	// HFModelID and Revision are the checkpoint served.
	HFModelID, Revision string
	// TimesFM is the TimesFM version ("1.0", "2.0", "2.5").
	TimesFM string
}

// Name is the version's full publisher model name.
func (c PublisherCheckpoint) Name() string { return c.Model + "@" + c.Version }

// The served checkpoints.
var (
	timesFM10 = PublisherCheckpoint{Version: "timesfm-1.0-200m", ResourceID: "google/timesfm-1.0", Title: "TimesFM 1.0 (200M)",
		HFModelID: "google/timesfm-1.0-200m-pytorch", Revision: "0581e2c56cb06feb51cfd98fc2b4005b74f7187b", TimesFM: "1.0"}
	timesFM20 = PublisherCheckpoint{Version: "timesfm-2.0-500m", ResourceID: "google/timesfm-2.0", Title: "TimesFM 2.0 (500M)",
		HFModelID: "google/timesfm-2.0-500m-pytorch", Revision: "dc2443792ce5516872b89b37cf1bc058c3bf0c10", TimesFM: "2.0"}
	timesFM25 = PublisherCheckpoint{Version: "timesfm-2.5-200m", ResourceID: "google/timesfm-2.5", Title: "TimesFM 2.5 (200M)",
		HFModelID: TimesFMModel, Revision: TimesFMRevision, TimesFM: "2.5"}
)

// publisherModels are each publisher model's versions, the default first.
var publisherModels = map[string][]PublisherCheckpoint{
	"publishers/google/models/timesfm":  {timesFM20, timesFM10, timesFM25},
	"publishers/google/models/timesfm2": {timesFM20},
}

func init() {
	for model, versions := range publisherModels {
		for i := range versions {
			versions[i].Model = model
		}
	}
}

// PublisherVersions lists a publisher model's deployable versions, the
// default first, or nil when it is not one this instance deploys.
func PublisherVersions(model string) []PublisherCheckpoint {
	return append([]PublisherCheckpoint(nil), publisherModels[strings.TrimSuffix(model, "@001")]...)
}

// PublisherModels lists the publisher models Deploy takes.
func PublisherModels() []string {
	return []string{"publishers/google/models/timesfm", "publishers/google/models/timesfm2"}
}

// ResolvePublisherModel reads a publisher_model_name: Google's own model
// at a version, or Model Garden's name for a Hugging Face model,
// publishers/hf-{author}/models/{name}@001, which is that model (hf is
// then its ID).
func ResolvePublisherModel(name string) (c PublisherCheckpoint, hf string, err error) {
	model, version, _ := strings.Cut(name, "@")
	p := strings.Split(model, "/")
	if len(p) != 4 || p[0] != "publishers" || p[2] != "models" || p[1] == "" || p[3] == "" {
		return PublisherCheckpoint{}, "", apierror.InvalidArgument("publisher_model_name %q is not "+
			"publishers/{publisher}/models/{publisher_model}@{version_id}", name)
	}
	if author, ok := strings.CutPrefix(p[1], "hf-"); ok {
		if version != "" && version != "001" {
			return PublisherCheckpoint{}, "", apierror.NotFound("publisher model %s has no version %s: a Hugging Face model's "+
				"is 001", model, version)
		}
		return PublisherCheckpoint{}, author + "/" + p[3], nil
	}
	versions := publisherModels[model]
	if versions == nil {
		return PublisherCheckpoint{}, "", apierror.NotFound("publisher model %s is not deployed by CloudBurrow: its Deploy takes %s, "+
			"and Hugging Face models (hugging_face_model_id)", name, strings.Join(PublisherModels(), " and "))
	}
	if version == "" || version == "001" {
		return versions[0], "", nil
	}
	for _, v := range versions {
		if version == v.Version || version == v.ResourceID || version == strings.TrimPrefix(v.ResourceID, "google/") {
			return v, "", nil
		}
	}
	var have []string
	for _, v := range versions {
		have = append(have, v.Version)
	}
	return PublisherCheckpoint{}, "", apierror.NotFound("publisher model %s has no version %s; its versions are %s", model, version,
		strings.Join(have, ", "))
}

// TimesFMVersionOf is the TimesFM version of a served checkpoint, "" for
// any other repository.
func TimesFMVersionOf(hfID string) string {
	for _, c := range []PublisherCheckpoint{timesFM10, timesFM20, timesFM25} {
		if strings.EqualFold(hfID, c.HFModelID) {
			return c.TimesFM
		}
	}
	return ""
}

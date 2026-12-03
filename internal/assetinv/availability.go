package assetinv

// The supported asset types page notes, per type, the APIs a type is "not
// available in" (https://docs.cloud.google.com/asset-inventory/docs/supported-asset-types,
// read 2026-12-02). A note on the analysis APIs concerns analyzeIamPolicy,
// which reads only the types with allow policies listed in
// cmd/cloudburrow/assetlisting.go; the notes that remove a type from
// listing, export, monitoring (feeds) or search are kept here and applied
// by those methods (#2366).

// unavailable are the types left out of an API family, by family.
var unavailable = map[string]map[string]bool{
	// "Not available in the analysis, export, list, and monitor APIs."
	"cloudresourcemanager.googleapis.com/Lien": {"export": true, "list": true, "monitor": true},
	// "Not available in the analysis and search APIs."
	"cloudresourcemanager.googleapis.com/TagBinding": {"search": true},
	"managedkafka.googleapis.com/ConnectCluster":     {"search": true},
	// "Effective tags aren't supported. Not available in the analysis
	// and search APIs." (#2366 round 6)
	"cloudbuild.googleapis.com/Build": {"search": true},
	// A Kubernetes Engine cluster's Secrets (#2395).
	"k8s.io/Secret": {"search": true},
}

// Listed is whether listAssets reports a type.
func Listed(assetType string) bool { return !unavailable[assetType]["list"] }

// Exported is whether exportAssets and queryAssets' tables, which are
// the export's, hold a type.
func Exported(assetType string) bool { return !unavailable[assetType]["export"] }

// Monitored is whether a feed publishes a type's changes.
func Monitored(assetType string) bool { return !unavailable[assetType]["monitor"] }

// Searched is whether searchAllResources and searchAllIamPolicies find a
// type.
func Searched(assetType string) bool { return !unavailable[assetType]["search"] }

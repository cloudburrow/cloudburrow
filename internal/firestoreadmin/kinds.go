package firestoreadmin

// The kinds the Datastore API's `__kind__` query lists for a Native mode
// database (#2256).
//
// Google's Datastore API refuses a Native mode database's calls (access.go),
// and yet Google's Firestore to Firestore template
// (DataflowTemplates' FirestoreToFirestore, templates/provided/
// firestore-to-firestore) finds a Native mode source database's collection
// groups with a Datastore `__kind__` query through DatastoreIO, against
// that database; its integration test runs the query against a
// FIRESTORE_NATIVE database (FirestoreToFirestoreIT's
// testFirestoreToFirestore_fuzzDataTypes), and its guide asks that
// datastore.googleapis.com be enabled for it. So the Datastore front
// answers that query for a Native mode database from KindsPath: a
// document's kind, seen through the Datastore API, is the ID of the
// collection it is in, at any depth (users/bob/messages/m1 is a
// `messages` entity), and a kind is listed while it has an entity.

import (
	"encoding/json"
	"net/http"
	"sort"

	"github.com/cloudburrow/cloudburrow/internal/frontstate"
)

// KindsPath is frontstate.FirestoreKindsPath.
const KindsPath = frontstate.FirestoreKindsPath

// KindsAnswer is KindsPath's answer.
type KindsAnswer struct {
	Kinds []string `json:"kinds"`
}

// Kinds are the kinds of the Native mode database dbName: the IDs of the
// collections its documents are in, sorted.
func (a *Admin) Kinds(r *http.Request, dbName string) ([]string, error) {
	docs, err := a.readAll(r.Context(), dbName)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := []string{}
	for _, d := range docs {
		if id := collectionOf(d.Name); id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out, nil
}

// serveKinds answers KindsPath: GET ?name=projects/p/databases/d.
func (a *Admin) serveKinds(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	name := r.URL.Query().Get("name")
	if dbNameRe.FindStringSubmatch(name) == nil {
		http.Error(w, "name=projects/{project}/databases/{database} is required", http.StatusBadRequest)
		return
	}
	kinds, err := a.Kinds(r, name)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(KindsAnswer{Kinds: kinds})
}

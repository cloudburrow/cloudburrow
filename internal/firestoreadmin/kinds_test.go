package firestoreadmin_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	adminpb "cloud.google.com/go/firestore/apiv1/admin/adminpb"

	"github.com/cloudburrow/cloudburrow/internal/firestoreadmin"
	"github.com/cloudburrow/cloudburrow/internal/firestoreadmin/fstest"
)

// TestNativeDatabaseKinds (#2256): the Datastore API's refusal of a Native
// mode database is marked native, and KindsPath lists the database's
// kinds: the IDs of the collections its documents are in, subcollections
// too, and not a collection whose one document is missing.
func TestNativeDatabaseKinds(t *testing.T) {
	docs, docsAddr, _, _ := fstest.Serve(t)
	a := firestoreadmin.New(docsAddr)
	for id, typ := range map[string]adminpb.Database_DatabaseType{"src-db": adminpb.Database_FIRESTORE_NATIVE, "ds-db": adminpb.Database_DATASTORE_MODE} {
		if _, err := a.CreateDatabase(context.Background(), &adminpb.CreateDatabaseRequest{Parent: "projects/p", DatabaseId: id,
			Database: &adminpb.Database{LocationId: "nam5", Type: typ}}); err != nil {
			t.Fatal(err)
		}
	}
	docs.Seed("projects/p/databases/src-db")

	access := func(db string) firestoreadmin.AccessAnswer {
		w := httptest.NewRecorder()
		a.ServeHTTP(w, httptest.NewRequest(http.MethodGet, firestoreadmin.AccessPath+"?api=datastore&name=projects/p/databases/"+db, nil))
		var ans firestoreadmin.AccessAnswer
		if err := json.Unmarshal(w.Body.Bytes(), &ans); err != nil {
			t.Fatalf("AccessPath(%s) = %s", db, w.Body)
		}
		return ans
	}
	if ans := access("src-db"); !ans.Native || !strings.Contains(ans.Message, "Native mode") {
		t.Errorf("Native mode database: %+v", ans)
	}
	if ans := access("ds-db"); ans.Native || ans.Code != 0 {
		t.Errorf("Datastore mode database: %+v", ans)
	}

	w := httptest.NewRecorder()
	a.ServeHTTP(w, httptest.NewRequest(http.MethodGet, firestoreadmin.KindsPath+"?name=projects/p/databases/src-db", nil))
	var ans firestoreadmin.KindsAnswer
	if err := json.Unmarshal(w.Body.Bytes(), &ans); err != nil || w.Code != http.StatusOK {
		t.Fatalf("KindsPath = %d %s", w.Code, w.Body)
	}
	if got := strings.Join(ans.Kinds, ","); got != "cities,kids,landmarks,users" {
		t.Errorf("kinds = %s", got)
	}
}

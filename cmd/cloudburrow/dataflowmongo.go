package main

// A Dataflow job reaches its project's Firestore with MongoDB
// compatibility databases (#2266). Google serves each at
// UID.LOCATION.firestore.goog:443, over TLS only, and a MongoDB
// connection string names that host (firestore/mongodb-compatibility/
// docs/connect, read 2026-12-01); Google's MongoDB templates take such a
// string (mongoDbUri, uri). Here the job's relay answers those names
// (beamrun.Docker.FirestoreMongo) and relays each connection to the
// instance's endpoint, whose CA it verifies.

import (
	"context"
	"os"
	"path/filepath"
	"time"

	admin "cloud.google.com/go/firestore/apiv1/admin"
	adminpb "cloud.google.com/go/firestore/apiv1/admin/adminpb"

	"github.com/cloudburrow/cloudburrow/internal/firestoreadmin"
)

// firestoreMongoHost is the host Google serves a database at: its UID
// and location, under firestore.goog.
func firestoreMongoHost(db *adminpb.Database) string {
	if db.GetDatabaseEdition() != adminpb.Database_ENTERPRISE || db.GetUid() == "" || db.GetLocationId() == "" {
		return ""
	}
	return db.GetUid() + "." + db.GetLocationId() + ".firestore.goog"
}

// firestoreMongo answers the hosts of project's Enterprise edition
// databases (those Firestore with MongoDB compatibility serves) and the
// CA of the instance's endpoint for them; none when Firestore or the
// endpoint is not served.
func (s *dataflowService) firestoreMongo(project string) ([]string, []byte) {
	live := s.liveAddrs()
	if live["firestore"] == "" || live["firestore-mongodb"] == "" {
		return nil, nil
	}
	ca, err := os.ReadFile(filepath.Join(s.cfg.InstanceDir(), firestoreadmin.MongoCAFile))
	if err != nil {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := admin.NewFirestoreAdminClient(ctx, localOpts(live["firestore"])...)
	if err != nil {
		return nil, nil
	}
	defer c.Close()
	resp, err := c.ListDatabases(ctx, &adminpb.ListDatabasesRequest{Parent: "projects/" + project})
	if err != nil {
		return nil, nil
	}
	var hosts []string
	for _, db := range resp.GetDatabases() {
		if h := firestoreMongoHost(db); h != "" {
			hosts = append(hosts, h)
		}
	}
	return hosts, ca
}

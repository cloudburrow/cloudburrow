package main

import "testing"

func TestPlacementLayout(t *testing.T) {
	parts, keys := placementLayout([]string{
		`CREATE PLACEMENT europeplacement OPTIONS (instance_partition="europe-partition")`,
		`CREATE PLACEMENT nam3placement WITH (instance_partition='nam3-partition', default_leader='us-east4')`,
		"CREATE TABLE Singers (\n  SingerId INT64 NOT NULL,\n  Location STRING(MAX) NOT NULL PLACEMENT KEY,\n) PRIMARY KEY(SingerId)",
		"CREATE TABLE albums (albumid bigint NOT NULL, location character varying(1024) NOT NULL PLACEMENT KEY, PRIMARY KEY(albumid))",
		"CREATE TABLE Plain (\n  Id INT64 NOT NULL,\n) PRIMARY KEY(Id)",
	})
	if parts["europeplacement"] != "europe-partition" || parts["nam3placement"] != "nam3-partition" || len(parts) != 2 {
		t.Errorf("partitions = %v", parts)
	}
	if keys["Singers"] != "Location" || keys["albums"] != "location" || len(keys) != 2 {
		t.Errorf("keys = %v", keys)
	}
}

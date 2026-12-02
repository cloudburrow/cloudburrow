//go:build compat

package compat

import (
	"context"
	"encoding/hex"
	"sort"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/bigtable"
)

// Apache Cassandra for Google's Cassandra_To_Cloud_Bigtable (#2266), the
// classic template of DataflowTemplates' v1 module
// (templates/provided/cassandra-to-bigtable, read 2026-12-02), whose
// workers read the keyspace's table from Cassandra nodes "reachable from
// the Dataflow workers" (cassandraHosts): here one node on a Compute
// Engine VM of the job's network, at its internal IP. The node is the
// Docker official image of Apache Cassandra (Apache-2.0): its file
// system is copied into the debian-12 VM and its own entrypoint run in
// it with chroot, listening and broadcasting at the VM's internal IP;
// the test runs the image's cqlsh on the VM.

// cassandraImage is the node's image, pinned by its index digest
// (dependencies.json realTools.cassandra).
const cassandraImage = "docker.io/library/cassandra:4.1.12@sha256:bd831e795776ac75bf993529c4edd83424c29fb7ba578e44c4ffd65c57d0e2e0"

// cassandraNode is a running node on a VM.
type cassandraNode struct {
	IP string
	vm *vmServer
}

// newCassandra starts a single node on a new debian-12 VM named vm.
func newCassandra(t *testing.T, ctx context.Context, h *Harness, project, vm string) *cassandraNode {
	t.Helper()
	v := newVMServer(t, ctx, h, project, vm)
	root := imageRootfs(t, cassandraImage)
	env := "/usr/bin/env -i HOME=/root PATH=/opt/cassandra/bin:/opt/java/openjdk/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin" +
		" JAVA_HOME=/opt/java/openjdk CASSANDRA_HOME=/opt/cassandra CASSANDRA_CONF=/etc/cassandra LANG=C.UTF-8" +
		" MAX_HEAP_SIZE=768M HEAP_NEWSIZE=128M CASSANDRA_LISTEN_ADDRESS=" + v.IP + " CASSANDRA_BROADCAST_ADDRESS=" + v.IP +
		" CASSANDRA_RPC_ADDRESS=0.0.0.0 CASSANDRA_BROADCAST_RPC_ADDRESS=" + v.IP + " CASSANDRA_SEEDS=" + v.IP
	// The root is a mount point of its own (bound onto itself) before
	// rootfsAt's mounts: Cassandra checks its directories' disk space
	// with Java's FileStore, which looks each path's mount up in
	// /proc/mounts, and a chroot's /proc/mounts lists only the mounts
	// under its root.
	const dir = "/opt/cassandra-root"
	v.script(t, "set -e; sudo mkdir -p "+dir+" && sudo mount --bind "+dir+" "+dir+" && "+rootfsAt(root, dir)+
		"; sudo systemd-run --unit cassandra --property=Restart=on-failure --property=LimitNOFILE=100000 chroot /opt/cassandra-root "+env+
		" /usr/local/bin/docker-entrypoint.sh cassandra -f"+
		"; for i in $(seq 1 240); do sudo chroot /opt/cassandra-root "+env+" cqlsh "+v.IP+" -e 'DESCRIBE KEYSPACES' >/dev/null 2>&1 && echo CASSANDRA-UP && exit 0; sleep 1; done"+
		"; sudo journalctl -u cassandra --no-pager | tail -40; exit 1",
		"CASSANDRA-UP", root)
	return &cassandraNode{IP: v.IP, vm: v}
}

// cql runs statements with the image's cqlsh on the VM.
func (c *cassandraNode) cql(t *testing.T, statements string) {
	t.Helper()
	c.vm.script(t, "set -e; sudo chroot /opt/cassandra-root /usr/bin/env -i HOME=/root PATH=/opt/cassandra/bin:/opt/java/openjdk/bin:/usr/bin:/bin LANG=C.UTF-8"+
		" cqlsh "+c.IP+" -e \""+statements+"\" && echo CQL-OK", "CQL-OK")
}

// covers: google.dataflow.v1beta3.TemplatesService/LaunchTemplate
//
// TestDataflowProvidedCassandraToBigtable (#2266): Google's
// Cassandra_To_Cloud_Bigtable, launched through LaunchTemplate at
// Google's path, reads a Cassandra table from a node on a Compute Engine
// VM of the job's network (cassandraHosts its internal IP) and writes
// each row to Bigtable: the row key is the primary key's values, each
// other column a cell of defaultColumnFamily named after it, its value
// HBase's Bytes.toBytes of the column's (a text column's UTF-8, an int's
// 4 big-endian bytes).
func TestDataflowProvidedCassandraToBigtable(t *testing.T) {
	e := newProvidedEnv(t, "c2bt", EnvBigtable, EnvCompute)
	ctx, cancel := context.WithTimeout(e.ctx, 14*time.Minute)
	defer cancel()
	table := "dfcassandra" + e.suffix
	_, bt := bigtableTable(t, e.h, table)
	c := newCassandra(t, ctx, e.h, e.project, "cassandra-"+e.suffix)
	c.cql(t, "CREATE KEYSPACE orchard WITH replication = {'class': 'SimpleStrategy', 'replication_factor': 1};"+
		" CREATE TABLE orchard.people (name text PRIMARY KEY, age int, city text);"+
		" INSERT INTO orchard.people (name, age, city) VALUES ('Ada', 36, 'London');"+
		" INSERT INTO orchard.people (name, age, city) VALUES ('Grace', 45, 'Arlington');")

	id := e.launch(t, "Cassandra_To_Cloud_Bigtable", "provided-c2bt", map[string]string{
		"cassandraHosts": c.IP, "cassandraPort": "9042", "cassandraKeyspace": "orchard", "cassandraTable": "people",
		"bigtableProjectId": e.project, "bigtableInstanceId": bigtableInstance, "bigtableTableId": table, "defaultColumnFamily": "info"})
	e.done(t, "Cassandra_To_Cloud_Bigtable", id)
	var got []string
	if err := bt.Open(table).ReadRows(ctx, bigtable.InfiniteRange(""), func(r bigtable.Row) bool {
		for _, ri := range r["info"] {
			col := strings.TrimPrefix(ri.Column, "info:")
			v := string(ri.Value)
			if col == "age" {
				v = hex.EncodeToString(ri.Value)
			}
			got = append(got, r.Key()+"/"+col+"="+v)
		}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	sort.Strings(got)
	if want := "Ada/age=00000024,Ada/city=London,Grace/age=0000002d,Grace/city=Arlington"; strings.Join(got, ",") != want {
		t.Fatalf("the Bigtable table holds %q; want %s", strings.Join(got, ","), want)
	}
}

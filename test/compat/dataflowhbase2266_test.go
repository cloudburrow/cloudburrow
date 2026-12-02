//go:build compat

package compat

import (
	"context"
	"crypto/sha512"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/dataflow/apiv1beta3/dataflowpb"
)

// HBase for Google's Bigtable change streams to HBase template (#2266
// round 4): Bigtable_Change_Streams_to_HBase, of module
// bigtable-changestreams-to-hbase (its README and sources at the release
// built, read 2026-12-01), applies each change of a Bigtable
// table's change stream to the HBase table of the same name, through the
// cluster's ZooKeeper quorum (hbaseZookeeperQuorumHost and Port) and its
// region servers, which the workers must reach: here an HBase on a VM of
// the job's network. HBase is Apache's own binary release (Apache-2.0),
// pinned by its SHA-512 (dependencies.json realTools.hbase), run on the
// Java runtime of the ActiveMQ image the JMS tests already pin: its
// ZooKeeper, master, region server and REST server, each its own daemon
// (hbase.cluster.distributed, the root directory on the VM's disk). The
// region server advertises the VM's internal IP; the test reads HBase
// through its REST server (on 18080: the ZooKeeper HBase runs serves its
// AdminServer on 8080, REST's default) over an SSH tunnel.

// HBase's binary release and its SHA-512, as Apache publishes them
// (archive.apache.org/dist/hbase/2.6.7/, the .sha512 beside it): the
// version of the template's HBase client (hbase.client.version
// 2.6.7-hadoop3 in DataflowTemplates' pom).
const (
	hbaseURL    = "https://archive.apache.org/dist/hbase/2.6.7/hbase-2.6.7-hadoop3-bin.tar.gz"
	hbaseSHA512 = "2e0835a3ed8e5a9114f5d878deafb2f7a6b1c8386ba422d1a307fcc5551d452dc7da468729a43acf75dcfe0b20424cb48f72ed424dfd15f81b1b3624454ed82d"
	hbaseDir    = "hbase-2.6.7-hadoop3"
)

// hbaseArchive downloads HBase's release once (kept under the temporary
// directory, which gcloud's tools container mounts, like imageArchive's),
// checked against hbaseSHA512, and answers its path.
func hbaseArchive(t *testing.T) string {
	t.Helper()
	imageArchiveMu.Lock()
	defer imageArchiveMu.Unlock()
	dir := filepath.Join(os.TempDir(), "cloudburrow-compat-images", "hbase-"+hbaseSHA512[:12])
	p := filepath.Join(dir, hbaseDir+"-bin.tar.gz")
	if _, err := os.Stat(p); err == nil {
		return p
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, hbaseURL, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("download HBase: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("download HBase: %s", resp.Status)
	}
	tmp := p + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(tmp)
	h := sha512.New()
	if _, err := io.Copy(io.MultiWriter(f, h), resp.Body); err != nil {
		t.Fatalf("download HBase: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != hbaseSHA512 {
		t.Fatalf("HBase's release has SHA-512 %s; want %s", got, hbaseSHA512)
	}
	if err := os.Rename(tmp, p); err != nil {
		t.Fatal(err)
	}
	return p
}

// hbaseServer is a running HBase on a VM.
type hbaseServer struct {
	// IP is the VM's internal IP, which the region server advertises,
	// and Name its short internal DNS name.
	IP, Name string
	rest     *http.Client
	base     string
}

// newHBase starts HBase on a new debian-12 VM named vm.
func newHBase(t *testing.T, ctx context.Context, h *Harness, project, vm string) *hbaseServer {
	t.Helper()
	v := newVMServer(t, ctx, h, project, vm)
	java := imageArchive(t, activeMQImage, "/opt/java/openjdk")
	hb := hbaseArchive(t)
	prop := func(k, val string) string {
		return "<property><name>" + k + "</name><value>" + val + "</value></property>"
	}
	site := "<configuration>" + prop("hbase.cluster.distributed", "true") + prop("hbase.rootdir", "file:///var/lib/hbase/root") +
		prop("hbase.zookeeper.quorum", "localhost") + prop("hbase.zookeeper.property.dataDir", "/var/lib/hbase/zk") +
		prop("hbase.unsafe.stream.capability.enforce", "false") + prop("hbase.wal.provider", "filesystem") +
		prop("hbase.unsafe.regionserver.hostname", v.IP) +
		prop("hbase.master.hostname", v.IP) + "</configuration>"
	env := " --setenv=JAVA_HOME=/opt/java/openjdk --setenv=HBASE_HEAPSIZE=384m --setenv=HBASE_LOG_DIR=/var/log/hbase --property=Restart=on-failure "
	bin := "/opt/" + hbaseDir + "/bin/hbase"
	v.script(t, "set -e; "+untarTo(java, "/opt/java")+"; "+untarTo(hb, "/opt")+
		"; printf '%s' '"+site+"' | sudo tee /opt/"+hbaseDir+"/conf/hbase-site.xml >/dev/null"+
		"; sudo mkdir -p /var/lib/hbase /var/log/hbase"+
		"; sudo systemd-run --unit hbase-zk"+env+bin+" zookeeper"+
		"; for i in $(seq 1 90); do (echo > /dev/tcp/127.0.0.1/2181) 2>/dev/null && break; sleep 1; done"+
		"; sudo systemd-run --unit hbase-master"+env+bin+" master start"+
		"; sudo systemd-run --unit hbase-rs"+env+bin+" regionserver start"+
		"; sudo systemd-run --unit hbase-rest"+env+bin+" rest start -p 18080"+
		"; for i in $(seq 1 180); do curl -sf -H 'Accept: application/json' http://127.0.0.1:18080/status/cluster | grep -q '\"regions\":[1-9]' && echo HBASE-UP && exit 0; sleep 1; done"+
		"; for u in hbase-zk hbase-master hbase-rs hbase-rest; do sudo journalctl -u $u --no-pager | tail -15; done; sudo tail -40 /var/log/hbase/*master*.log; exit 1",
		"HBASE-UP", java, hb)
	local := freePort(t)
	v.tunnel(t, local, 18080)
	return &hbaseServer{IP: v.IP, Name: vm, base: fmt.Sprintf("http://127.0.0.1:%d/", local),
		rest: &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{DialContext: vmDial, DisableKeepAlives: true}}}
}

// do sends an HBase REST request and answers its status and body.
func (s *hbaseServer) do(ctx context.Context, method, path, accept, body string) (int, string, error) {
	req, _ := http.NewRequestWithContext(ctx, method, s.base+path, strings.NewReader(body))
	req.Header.Set("Accept", accept)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.rest.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), nil
}

// createTable makes the table with the column family family.
func (s *hbaseServer) createTable(t *testing.T, ctx context.Context, table, family string) {
	t.Helper()
	code, out, err := s.do(ctx, http.MethodPut, table+"/schema", "application/json", `{"name":"`+table+`","ColumnSchema":[{"name":"`+family+`"}]}`)
	if err != nil || (code != http.StatusCreated && code != http.StatusOK) {
		t.Fatalf("HBase REST create table %s: %d %v %s", table, code, err, out)
	}
}

// cells answers rows' family:column values, "row=value" for each row that
// has one, sorted and joined by ","; or the first error.
func (s *hbaseServer) cells(ctx context.Context, table, column string, rows ...string) string {
	var out []string
	for _, r := range rows {
		code, body, err := s.do(ctx, http.MethodGet, table+"/"+r+"/"+column, "application/octet-stream", "")
		switch {
		case err != nil:
			return "error: " + err.Error()
		case code == http.StatusNotFound:
		case code == http.StatusOK:
			out = append(out, r+"="+body)
		default:
			return fmt.Sprintf("error: %d %s", code, body)
		}
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedBigtableChangeStreamsToHBase (#2266): Google's
// Bigtable_Change_Streams_to_HBase, launched at Google's path, reads a
// Bigtable table's change stream and applies each change to the HBase
// table of its name on a VM of the job's network, whose ZooKeeper it
// reaches at the VM's internal DNS name: the cells written before and
// while the job runs arrive, and a cell deleted in Bigtable is deleted
// in HBase.
func TestDataflowProvidedBigtableChangeStreamsToHBase(t *testing.T) {
	h, _, c := dataflowEnv(t)
	h.Endpoint(EnvStorage)
	h.Endpoint(EnvBigtable)
	h.Endpoint(EnvCompute)
	_, project := bigqueryClient(t, h)
	sc := storageClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	bucket := fmt.Sprintf("%s-dataflow-bthb-%s", project, suffix)
	dataflowBucket(t, ctx, sc, project, bucket)
	hb := newHBase(t, ctx, h, project, "hbase-"+suffix)
	cs := newBigtableChangeStream(t, ctx, h, project, suffix)
	hb.createTable(t, ctx, cs.table, "cf")
	p := cs.params()
	p["bigtableReadAppProfile"] = cs.profile
	p["hbaseZookeeperQuorumHost"] = hb.Name
	p["hbaseRootDir"] = "file:///var/lib/hbase/root"
	id := launchProvidedFlex(t, ctx, c, project, "Bigtable_Change_Streams_to_HBase", "provided-bt-hbase-"+suffix, "gs://"+bucket+"/tmp", p)
	cancelOnFailure(t, c, project, id)
	streamingRunning(t, ctx, c, project, "Bigtable_Change_Streams_to_HBase", id)
	running := time.Now()
	got := func() string { return hb.cells(ctx, cs.table, "cf:color", "apple", "kiwi", "plum") }
	kafkaWait(t, ctx, c, project, id, "the HBase table's cells", "apple=red,kiwi=green", 5*time.Minute, got)
	cs.later(t, ctx, running)
	kafkaWait(t, ctx, c, project, id, "the HBase table's cells", "apple=red,plum=purple", 3*time.Minute, got)
	endJob(t, ctx, c, project, id, dataflowpb.JobState_JOB_STATE_CANCELLED)
}

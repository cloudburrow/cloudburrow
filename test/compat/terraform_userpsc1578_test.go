//go:build compat

package compat

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	clusterpb "cloud.google.com/go/redis/cluster/apiv1/clusterpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// userPSCNetwork is the consumer network, its subnet, two reserved
// addresses and two Private Service Connect forwarding rules to the
// service attachments named by attach0 and attach1 (Terraform
// expressions), as Google's user-registered connection guides make them.
func userPSCNetwork(project, net, cidr, attach0, attach1 string) string {
	return fmt.Sprintf(`
resource "google_compute_network" "n" {
  project                 = %[1]q
  name                    = %[2]q
  auto_create_subnetworks = false
}

resource "google_compute_subnetwork" "s" {
  project       = %[1]q
  name          = "%[2]s-s"
  region        = "us-central1"
  network       = google_compute_network.n.id
  ip_cidr_range = %[3]q
}

resource "google_compute_address" "a" {
  count        = 2
  project      = %[1]q
  name         = "%[2]s-a${count.index}"
  region       = "us-central1"
  subnetwork   = google_compute_subnetwork.s.id
  address_type = "INTERNAL"
  purpose      = "GCE_ENDPOINT"
}

resource "google_compute_forwarding_rule" "r" {
  count                 = 2
  project               = %[1]q
  name                  = "%[2]s-r${count.index}"
  region                = "us-central1"
  network               = google_compute_network.n.id
  ip_address            = google_compute_address.a[count.index].id
  load_balancing_scheme = ""
  target                = count.index == 0 ? %[4]s : %[5]s
}

output "rules" {
  value = [for r in google_compute_forwarding_rule.r : "${r.psc_connection_status}|${r.ip_address}|${r.psc_connection_id}"]
}
`, project, net, cidr, attach0, attach1)
}

// userPSCConnection is one connection block of the user-created
// endpoints resources (field is ip_address or address).
func userPSCConnection(project, ipField string, i int, attach string) string {
	return fmt.Sprintf(`
    connections {
      psc_connection {
        psc_connection_id  = google_compute_forwarding_rule.r[%[2]d].psc_connection_id
        %[3]s = google_compute_address.a[%[2]d].address
        forwarding_rule    = google_compute_forwarding_rule.r[%[2]d].id
        network            = google_compute_network.n.id
        project_id         = %[1]q
        service_attachment = %[4]s
      }
    }`, project, i, ipField, attach)
}

// covers: google.cloud.memorystore.v1.Memorystore/CreateInstance, google.cloud.memorystore.v1.Memorystore/GetInstance, google.cloud.memorystore.v1.Memorystore/UpdateInstance, google.cloud.memorystore.v1.Memorystore/DeleteInstance, compute.forwardingRules.insert, compute.forwardingRules.get, compute.forwardingRules.delete, compute.addresses.insert, compute.addresses.delete
//
// TestTerraformMemorystoreUserCreatedEndpoints (#1578): with the official
// hashicorp/google provider through `cloudburrow terraform`, a CLUSTER mode
// google_memorystore_instance created with no connections publishes its two
// service attachments (discovery and internal, psc_attachment_details);
// two google_compute_forwarding_rule Private Service Connect endpoints in a
// consumer network target them and are ACCEPTED; a
// google_memorystore_instance_desired_user_created_endpoints registers
// both. The official client reads the two pscConnections back ACTIVE, of
// the attachments' connection types; DeleteInstance with them registered
// is FAILED_PRECONDITION; the plan is clean; deregistering the internal
// one applies in place; and destroy deregisters, then deletes the rules
// and the instance.
func TestTerraformMemorystoreUserCreatedEndpoints(t *testing.T) {
	h := New(t)
	if os.Getenv(envMemorystoreCompute) == "" {
		t.Skipf("%s is not set: the forwarding rules need Compute Engine beside Memorystore", envMemorystoreCompute)
	}
	vc, _ := valkeyAdminClient(t, h)
	m := newTFModule(t)
	sfx := time.Now().UnixNano() % 1e7
	id, net := fmt.Sprintf("tf-upsc-%d", sfx), fmt.Sprintf("upsc-%d", sfx)
	name := "projects/" + m.project + "/locations/us-central1/instances/" + id
	t.Cleanup(func() {
		if op, err := vc.UpdateInstance(h.Context(), &memorystorepb.UpdateInstanceRequest{Instance: &memorystorepb.Instance{Name: name},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"endpoints"}}}); err == nil {
			_, _ = op.Wait(h.Context())
		}
		if op, err := vc.DeleteInstance(h.Context(), &memorystorepb.DeleteInstanceRequest{Name: name}); err == nil {
			_ = waitLRODone(h.Context(), op)
		}
	})
	att := func(i int) string {
		return fmt.Sprintf("google_memorystore_instance.v.psc_attachment_details[%d].service_attachment", i)
	}
	module := func(conns ...int) string {
		body := fmt.Sprintf(`
resource "google_memorystore_instance" "v" {
  project                     = %q
  location                    = "us-central1"
  instance_id                 = %q
  shard_count                 = 1
  replica_count               = 0
  node_type                   = "SHARED_CORE_NANO"
  deletion_protection_enabled = false
}
`, m.project, id) + userPSCNetwork(m.project, net, "10.77.0.0/24", att(0), att(1))
		if len(conns) == 0 {
			return body
		}
		body += fmt.Sprintf(`
resource "google_memorystore_instance_desired_user_created_endpoints" "e" {
  project = %q
  region  = "us-central1"
  name    = google_memorystore_instance.v.instance_id
  desired_user_created_endpoints {`, m.project)
		for _, i := range conns {
			body += userPSCConnection(m.project, "ip_address        ", i, att(i))
		}
		return body + `
  }
}

output "registered" {
  value = [for c in google_memorystore_instance_desired_user_created_endpoints.e.desired_user_created_endpoints[0].connections :
    "${c.psc_connection[0].psc_connection_status}|${c.psc_connection[0].connection_type}"]
}
`
	}
	check := func(when string, want ...memorystorepb.ConnectionType) {
		t.Helper()
		inst, err := vc.GetInstance(h.Context(), &memorystorepb.GetInstanceRequest{Name: name})
		if err != nil {
			t.Fatalf("%s, GetInstance: %v", when, err)
		}
		if n := len(inst.GetPscAttachmentDetails()); n != 2 {
			t.Errorf("%s, psc_attachment_details = %v", when, inst.GetPscAttachmentDetails())
		}
		var got []memorystorepb.ConnectionType
		for _, ep := range inst.GetEndpoints() {
			for _, cn := range ep.GetConnections() {
				pc := cn.GetPscConnection()
				if pc == nil {
					t.Errorf("%s, an endpoint connection is not user-registered: %v", when, cn)
					continue
				}
				if pc.GetPscConnectionStatus() != memorystorepb.PscConnectionStatus_ACTIVE || pc.GetProjectId() != m.project ||
					!strings.HasSuffix(pc.GetNetwork(), "/networks/"+net) || !strings.Contains(pc.GetForwardingRule(), "/forwardingRules/"+net+"-r") {
					t.Errorf("%s, connection = %v", when, pc)
				}
				got = append(got, pc.GetConnectionType())
			}
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s, the registered connections' types = %v, want %v", when, got, want)
		}
	}

	// The instance first: its attachments are the rules' targets.
	m.write(module())
	m.must("init", "-input=false", "-no-color")
	m.apply()
	rules := m.must("output", "-json", "rules")
	if strings.Count(rules, "ACCEPTED|10.77.0.") != 2 {
		t.Errorf("the forwarding rules = %s, want both ACCEPTED in 10.77.0.0/24", rules)
	}
	check("before registering")
	m.planClean()

	m.write(module(0, 1))
	m.apply()
	check("registered", memorystorepb.ConnectionType_CONNECTION_TYPE_DISCOVERY, memorystorepb.ConnectionType_CONNECTION_TYPE_UNSPECIFIED)
	if out := m.must("output", "-json", "registered"); !strings.Contains(out, "ACTIVE|CONNECTION_TYPE_DISCOVERY") || strings.Count(out, "ACTIVE|") != 2 {
		t.Errorf("Terraform reads the registered connections as %s", out)
	}
	if _, err := vc.DeleteInstance(h.Context(), &memorystorepb.DeleteInstanceRequest{Name: name}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("DeleteInstance with user-registered connections = %v, want FAILED_PRECONDITION", err)
	}
	m.planClean()

	m.write(module(0))
	out := m.must("apply", "-auto-approve", "-input=false", "-no-color")
	if !strings.Contains(out, "0 added, 1 changed, 0 destroyed") {
		t.Errorf("deregistering one connection was not applied in place:\n%s", lastLines(out, 30))
	}
	check("one deregistered", memorystorepb.ConnectionType_CONNECTION_TYPE_DISCOVERY)
	m.planClean()

	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := vc.GetInstance(h.Context(), &memorystorepb.GetInstanceRequest{Name: name}); status.Code(err) != codes.NotFound {
		t.Errorf("GetInstance after destroy = %v, want NOT_FOUND", err)
	}
}

// covers: google.cloud.redis.cluster.v1.CloudRedisCluster/CreateCluster, google.cloud.redis.cluster.v1.CloudRedisCluster/GetCluster, google.cloud.redis.cluster.v1.CloudRedisCluster/UpdateCluster, google.cloud.redis.cluster.v1.CloudRedisCluster/DeleteCluster
//
// TestTerraformRedisClusterUserCreatedConnections (#1578): as
// TestTerraformMemorystoreUserCreatedEndpoints for a google_redis_cluster
// created without psc_configs: its psc_service_attachments are the
// forwarding rules' targets, a google_redis_cluster_user_created_connections
// registers both, the official client reads them back in
// cluster_endpoints, DeleteCluster with them is FAILED_PRECONDITION, the
// plan is clean, and destroy deregisters them and deletes the cluster.
func TestTerraformRedisClusterUserCreatedConnections(t *testing.T) {
	h := New(t)
	if os.Getenv(envMemorystoreCompute) == "" {
		t.Skipf("%s is not set: the forwarding rules need Compute Engine beside Memorystore", envMemorystoreCompute)
	}
	c, _ := redisClusterAdminClient(t, h)
	m := newTFModule(t)
	sfx := time.Now().UnixNano() % 1e7
	id, net := fmt.Sprintf("tf-rcpsc-%d", sfx), fmt.Sprintf("rcpsc-%d", sfx)
	name := "projects/" + m.project + "/locations/us-central1/clusters/" + id
	t.Cleanup(func() {
		if op, err := c.UpdateCluster(h.Context(), &clusterpb.UpdateClusterRequest{Cluster: &clusterpb.Cluster{Name: name},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"cluster_endpoints"}}}); err == nil {
			_, _ = op.Wait(h.Context())
		}
		if op, err := c.DeleteCluster(h.Context(), &clusterpb.DeleteClusterRequest{Name: name}); err == nil {
			_ = waitLRODone(h.Context(), op)
		}
	})
	att := func(i int) string {
		return fmt.Sprintf("google_redis_cluster.c.psc_service_attachments[%d].service_attachment", i)
	}
	cluster := fmt.Sprintf(`
resource "google_redis_cluster" "c" {
  project                     = %q
  region                      = "us-central1"
  name                        = %q
  shard_count                 = 1
  replica_count               = 0
  node_type                   = "REDIS_SHARED_CORE_NANO"
  authorization_mode          = "AUTH_MODE_DISABLED"
  transit_encryption_mode     = "TRANSIT_ENCRYPTION_MODE_DISABLED"
  deletion_protection_enabled = false
}
`, m.project, id) + userPSCNetwork(m.project, net, "10.78.0.0/24", att(0), att(1))
	m.write(cluster)
	m.must("init", "-input=false", "-no-color")
	m.apply()
	if rules := m.must("output", "-json", "rules"); strings.Count(rules, "ACCEPTED|10.78.0.") != 2 {
		t.Errorf("the forwarding rules = %s, want both ACCEPTED", rules)
	}
	m.planClean()

	m.write(cluster + fmt.Sprintf(`
resource "google_redis_cluster_user_created_connections" "e" {
  project = %q
  region  = "us-central1"
  name    = google_redis_cluster.c.name
  cluster_endpoints {`, m.project) + userPSCConnection(m.project, "address           ", 0, att(0)) +
		userPSCConnection(m.project, "address           ", 1, att(1)) + `
  }
}
`)
	m.apply()
	cl, err := c.GetCluster(h.Context(), &clusterpb.GetClusterRequest{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	if len(cl.GetPscServiceAttachments()) != 2 || cl.GetPscServiceAttachments()[0].GetConnectionType() != clusterpb.ConnectionType_CONNECTION_TYPE_DISCOVERY {
		t.Errorf("psc_service_attachments = %v", cl.GetPscServiceAttachments())
	}
	var types []clusterpb.ConnectionType
	for _, ep := range cl.GetClusterEndpoints() {
		for _, cn := range ep.GetConnections() {
			pc := cn.GetPscConnection()
			if pc.GetPscConnectionStatus() != clusterpb.PscConnectionStatus_PSC_CONNECTION_STATUS_ACTIVE ||
				!strings.HasPrefix(pc.GetAddress(), "10.78.0.") || pc.GetServiceAttachment() == "" {
				t.Errorf("connection = %v", pc)
			}
			types = append(types, pc.GetConnectionType())
		}
	}
	if fmt.Sprint(types) != fmt.Sprint([]clusterpb.ConnectionType{clusterpb.ConnectionType_CONNECTION_TYPE_DISCOVERY, clusterpb.ConnectionType_CONNECTION_TYPE_UNSPECIFIED}) {
		t.Errorf("cluster_endpoints' types = %v", types)
	}
	if _, err := c.DeleteCluster(h.Context(), &clusterpb.DeleteClusterRequest{Name: name}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("DeleteCluster with user-registered connections = %v, want FAILED_PRECONDITION", err)
	}
	m.planClean()

	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := c.GetCluster(h.Context(), &clusterpb.GetClusterRequest{Name: name}); status.Code(err) != codes.NotFound {
		t.Errorf("GetCluster after destroy = %v, want NOT_FOUND", err)
	}
}

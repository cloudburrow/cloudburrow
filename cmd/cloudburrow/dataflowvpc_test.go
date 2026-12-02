package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// TestDataflowGatewayManifest (#2266): a Dataflow job's gateway pod runs
// the VM image's VPC agent at the gateway's address and, beside it, the
// tunnel carrier on its loopback port, both privileged (vpc0, cbtun0);
// its Service selects it by its token for the port-forward.
func TestDataflowGatewayManifest(t *testing.T) {
	vms := &computeVMs{guestBase: func() string { return "http://cloudburrow-host:9" }}
	vms.cfg.Cluster.Namespace = "cb"
	st := compute.GatewayState{Gateway: compute.Gateway{Key: "dataflow:p/j"}, IP: "10.61.0.253", Token: "gwabcdef0123456789"}
	docs := strings.Split(dfGatewayManifest(vms, "cb-dfgw-x", st, "img:1"), "\n---\n")
	if len(docs) != 2 {
		t.Fatalf("%d documents", len(docs))
	}
	var pod struct {
		Metadata struct {
			Labels map[string]string `json:"labels"`
		} `json:"metadata"`
		Spec struct {
			Containers []struct {
				Name    string              `json:"name"`
				Command []string            `json:"command"`
				Env     []map[string]string `json:"env"`
				SC      map[string]any      `json:"securityContext"`
			} `json:"containers"`
		} `json:"spec"`
	}
	if err := json.Unmarshal([]byte(docs[0]), &pod); err != nil {
		t.Fatal(err)
	}
	c := pod.Spec.Containers
	if pod.Metadata.Labels[dfGatewayLabel] != st.Token || len(c) != 2 || c[0].Command[0] != "/usr/lib/cloudburrow/vpc" ||
		c[0].Env[0]["value"] != "http://cloudburrow-host:9"+compute.GuestPrefix+st.Token || c[0].Env[1]["value"] != st.IP ||
		c[1].Command[0] != "perl" || c[1].Command[3] != "7099" || c[1].Command[4] != compute.WorkerTunnelIP ||
		c[0].SC["privileged"] != true || c[1].SC["privileged"] != true {
		t.Fatalf("pod = %+v", pod)
	}
	if !strings.Contains(docs[1], `"selector":{"`+dfGatewayLabel+`":"`+st.Token+`"}`) || !strings.Contains(docs[1], `"port":7099`) {
		t.Errorf("service = %s", docs[1])
	}
}

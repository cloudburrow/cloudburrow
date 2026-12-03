package compute

import (
	"bufio"
	"encoding/hex"
	"io"
	"net"
	"net/netip"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/vmrelay"
)

// TestGKENodeRelay (#2365, round 5): a Kubernetes Engine node is told the
// load balancers its network reaches (noderelay lines and the chains that
// send each to its local relay), with a header whose source the relay
// fills; relayResolve takes the node's token with a source of the node's
// pod range, hands the connection to the rule's listener as from the pod,
// and refuses a source outside the node's address and pod range.
func TestGKENodeRelay(t *testing.T) {
	opts := fpTestOptions()
	opts.VMs = fakeVMs{}
	s, _ := newTestServer(t, opts)
	const nw, sub = "projects/proj/global/networks/vpc", "projects/proj/regions/us-central1/subnetworks/sub"
	for _, c := range []struct {
		path string
		body obj
	}{
		{"global/networks", obj{"name": "vpc", "autoCreateSubnetworks": false}},
		{"regions/us-central1/subnetworks", obj{"name": "sub", "network": nw, "ipCidrRange": "10.0.0.0/24"}},
	} {
		if _, err := s.Call("POST", "proj", c.path, nil, c.body); err != nil {
			t.Fatal(err)
		}
	}
	st := s.SetGKENodes([]GKENode{{Name: "gke-b-pool-1", Project: "proj", Zone: "us-central1-a", Network: nw, Subnetwork: sub,
		Cluster: "projects/proj/locations/us-central1/clusters/b", Pool: "pool", Underlay: "172.18.0.9", PodRange: "10.8.1.0/24", ClusterPodRange: "10.8.0.0/14"}})
	if len(st) != 1 {
		t.Fatalf("nodes %v", st)
	}
	// Another cluster's internal Service's rule, and its listener.
	rule := "projects/proj/regions/us-central1/forwardingRules/k8s2-tcp-x"
	base, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	inj := vmrelay.NewListener(base)
	defer inj.Close()
	r, err := vmrelay.Listen("127.0.0.1:0", s.relayResolve)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	s.mu.Lock()
	s.res[rule] = obj{"_lb": true, "selfLink": rule, "IPAddress": "10.0.0.50", "ports": []any{"80"}, "IPProtocol": "TCP",
		"loadBalancingScheme": "INTERNAL", "network": nw, "backendService": "projects/proj/regions/us-central1/backendServices/x"}
	s.lb.listeners[rule] = &lbRuleListeners{kind: "l4", ls: []*lbListener{{rulePort: 80, addr: base.Addr().String(), ln: inj, inj: inj}}}
	s.relay = r
	token := ""
	for _, n := range s.gkeNodes {
		token = n.token
	}
	s.mu.Unlock()
	if len(token) != 48 {
		t.Fatalf("token %q", token)
	}
	conf, _ := s.GKENodeConfig("gke-b-pool-1", "proj", "us-central1-a")
	if strings.Contains(conf, "noderelay") {
		t.Fatalf("relayed with no address for the nodes:\n%s", conf)
	}
	s.UseNodeRelayAddress(func() string { return "192.168.65.254:4444" })
	conf, _ = s.GKENodeConfig("gke-b-pool-1", "proj", "us-central1-a")
	m := regexp.MustCompile(`(?m)^noderelay 47000 tcp ([0-9a-f]+)$`).FindStringSubmatch(conf)
	if m == nil || !strings.Contains(conf, "relayhost 192.168.65.254\nrelayport 4444\n") ||
		!strings.Contains(conf, "ip daddr 10.0.0.50 tcp dport 80 dnat ip to "+st[0].IP+":47000") ||
		!strings.Contains(conf, "chain relay-pre {\n    type nat hook prerouting priority -90;") {
		t.Fatalf("the node's relay:\n%s", conf)
	}
	raw, _ := hex.DecodeString(m[1])
	h, err := vmrelay.Read(bufio.NewReader(strings.NewReader(string(raw))))
	if err != nil || h.Src != netip.MustParseAddrPort("0.0.0.0:0") || h.Dst != netip.MustParseAddrPort("10.0.0.50:80") || h.Token != token {
		t.Fatalf("header %+v %v", h, err)
	}
	go func() {
		for {
			c, err := inj.Accept()
			if err != nil {
				return
			}
			_, _ = io.WriteString(c, c.RemoteAddr().String())
			_ = c.Close()
		}
	}()
	send := func(src string) string {
		c, err := net.Dial("tcp", r.Addr())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(3 * time.Second))
		_, _ = c.Write(vmrelay.Encode(vmrelay.Header{Src: netip.MustParseAddrPort(src), Dst: netip.MustParseAddrPort("10.0.0.50:80"), Token: token}))
		b, _ := io.ReadAll(c)
		return string(b)
	}
	if got := send("10.8.1.7:40000"); got != "10.8.1.7:40000" {
		t.Fatalf("a pod's connection reached the listener as %q", got)
	}
	if got := send(st[0].IP + ":40001"); got != st[0].IP+":40001" {
		t.Fatalf("the node's own connection reached the listener as %q", got)
	}
	if got := send("10.8.2.7:40000"); got != "" {
		t.Fatalf("a source outside the node's pod range was relayed: %q", got)
	}
}

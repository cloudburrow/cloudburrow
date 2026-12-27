package cluster

import (
	"context"
	"strings"
	"testing"
)

// TestCarrySystemImages3458 (#3458): a joining node is given the images of
// kube-system's DaemonSets that its own node image lacks, from the control
// plane, and nothing else; a node that has them all is copied nothing.
func TestCarrySystemImages3458(t *testing.T) {
	const (
		sum     = "fd90b142b93effa63ddd214f93c33a01447d052b364623ef29e4ef0974d83fa4"
		dns     = "registry.k8s.io/coredns/coredns:v1.13.1"
		newDNS  = "registry.k8s.io/coredns/coredns:v1.14.2"
		proxy   = "registry.k8s.io/kube-proxy:v1.36.4"
		unknown = "example.com/not-on-the-control-plane:1"
	)
	kind := OwnerPrefix + "c"
	cp, node := kind+"-control-plane", kind+"-default-pool-2"
	run := func(has string) []string {
		var calls []string
		r := &funcRunner{fn: func(cmd string) (string, error) {
			calls = append(calls, cmd)
			switch {
			case strings.Contains(cmd, " get daemonsets "):
				return dns + " " + dns + " " + proxy + " " + unknown, nil
			case strings.HasPrefix(cmd, "docker exec "+cp+" ctr -n k8s.io images ls"):
				return dns + "\n" + newDNS + "\n" + proxy + "\n", nil
			case strings.HasPrefix(cmd, "docker exec "+node+" ctr -n k8s.io images ls"):
				return has, nil
			case strings.HasPrefix(cmd, "docker exec "+cp+" sh -c"):
				return "amd64 " + sum + "\n", nil
			}
			return "", nil
		}}
		g := &GKE{Dir: t.TempDir(), Runner: r}
		if err := g.carrySystemImages(context.Background(), kind, node); err != nil {
			t.Fatal(err)
		}
		return calls
	}

	var export, imp string
	for _, c := range run(newDNS + "\n" + proxy + "\n") {
		switch {
		case strings.HasPrefix(c, "docker exec "+cp+" sh -c"):
			export = c
		case strings.HasPrefix(c, "docker exec "+node+" sh -c"):
			imp = c
		}
	}
	if !strings.HasSuffix(export, ".tar "+dns) {
		t.Errorf("the export %q, want %s alone", export, dns)
	}
	if !strings.Contains(imp, "images import --local ") || !strings.Contains(imp, sum) {
		t.Errorf("the import = %q, want the checked archive", imp)
	}

	for _, c := range run(dns + "\n" + proxy + "\n") {
		if strings.Contains(c, " sh -c") || strings.HasPrefix(c, "docker cp ") {
			t.Errorf("a node with every image was copied one: %q", c)
		}
	}
}

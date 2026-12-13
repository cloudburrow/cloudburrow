package cluster

import (
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/service/dns"
)

// #2874: a top-level domain with an underscore, which the root zone never
// delegates, is answered NXDOMAIN by the cluster's CoreDNS and by Cloud
// DNS alike: systemd's _gateway, which the Cloud SQL for MySQL server's
// forward check of its client's reverse name (10.244.0.1, the pod's
// gateway, named by the image's nss-myhostname) asked the node's
// resolver for, off the machine (main run 49154379545: sql 20, alloydb
// 4, 13 and 20). A name with an underscore below the top level (an SRV
// or DMARC owner name) is still the internet's.
func TestUnderscoreTopLevelDomainIsAnsweredLocally2874(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]bool{
		"_gateway.":                            true,
		"_GATEWAY.":                            true,
		"_outbound.":                           true,
		"x._gateway.":                          true,
		"a_b.":                                 true,
		"_dmarc.cloudburrow.com.":              false,
		"_grpclb._tcp.storage.googleapis.com.": false,
		"_http._tcp.registry-1.docker.io.":     false,
		"gateway.":                             false,
		"registry-1.docker.io.":                false,
	} {
		if got := localTemplateNX(t, strings.ToLower(name)); got != want {
			t.Errorf("the template answers %s NXDOMAIN: %v, want %v", name, got, want)
		}
		if got := dns.LocalNXDomain(name); got != want {
			t.Errorf("Cloud DNS answers %s NXDOMAIN: %v, want %v", name, got, want)
		}
	}
}

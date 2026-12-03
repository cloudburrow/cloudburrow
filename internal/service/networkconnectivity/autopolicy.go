package networkconnectivity

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"

	ncpb "cloud.google.com/go/networkconnectivity/apiv1/networkconnectivitypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// A producer's automatic service connection policy: Cloud SQL's
// pscConfig.pscAutoConnectionPolicyEnabled (#2348). "Whether to set up
// the PSC service connection policy automatically" (the Admin API's
// PscConfig); gcloud's --enable-psc-auto-connection-policy: "service
// connection policy will be created by Cloud SQL when missing for PSC
// enabled instance"; each auto-connection then answers
// serviceConnectionPolicy, "The service connection policy created
// automatically for the consumer network ... The policy_id is in format
// of $NETWORK-$RANDOM", and serviceConnectionPolicyCreationResult, "The
// status of service connection policy creation" (configure-private-
// service-connect and the reference, read 2026-12-02).
//
// A consumer network with no policy of the producer's service class in
// the attachment's region is given one, named NETWORK-RANDOM (eight hex
// digits), in the network's project, of the network's regular
// subnetworks in that region, with no limit and the default service
// instance scope; a network that has one keeps it untouched. Which
// subnetworks Google's policy takes, and the creation result's values,
// are not documented: UNVERIFIED (re-read 2026-12-02), here "SUCCEEDED"
// and "FAILED: reason" (no subnetwork in the region), named in
// docs/gaps.md.

// AutoPolicy is the policy automation made for a consumer network, and
// the creation's result.
type AutoPolicy struct {
	Policy string `json:"policy,omitempty"`
	Result string `json:"result,omitempty"`
}

// Creation results (UNVERIFIED values, docs re-read 2026-12-02; see above).
const (
	autoPolicySucceeded = "SUCCEEDED"
	autoPolicyFailed    = "FAILED"
)

func autoPolicyKey(mapName, network string) string { return mapName + "|" + network }

// ensureAutoPolicyLocked gives network a policy of class in region when
// it has none, for the producer map mapName; it records and returns what
// was made (an earlier record when the policy is still there).
func (s *Server) ensureAutoPolicyLocked(mapName, class, network, region string) AutoPolicy {
	k := autoPolicyKey(mapName, network)
	if pol := s.policyForLocked(network, region, class); pol != nil {
		if rec, ok := s.autoPolicies[k]; ok && rec.Policy == pol.GetName() {
			return rec
		}
		// The customer's own, or one made for another instance: kept,
		// and not this instance's to answer.
		delete(s.autoPolicies, k)
		return AutoPolicy{}
	}
	project := strings.Split(network, "/")[1]
	var subs []string
	if c := s.computeAPI(); c != nil {
		subs = c.Subnetworks(network, region)
	}
	if len(subs) == 0 {
		rec := AutoPolicy{Result: fmt.Sprintf("%s: the network %s has no subnetwork in %s for the service connection policy", autoPolicyFailed, network, region)}
		s.autoPolicies[k] = rec
		return rec
	}
	var b [4]byte
	_, _ = rand.Read(b[:])
	id := lastSeg(network) + "-" + hex.EncodeToString(b[:])
	name := "projects/" + project + "/locations/" + region + "/" + policies + "/" + id
	now := timestamppb.New(s.now())
	s.policies[name] = &ncpb.ServiceConnectionPolicy{Name: name, Network: network, ServiceClass: class,
		Description:    "Created by Cloud SQL for Private Service Connect auto-connections.",
		PscConfig:      &ncpb.ServiceConnectionPolicy_PscConfig{Subnetworks: subs},
		Infrastructure: ncpb.Infrastructure_PSC, CreateTime: now, UpdateTime: now, Etag: newEtag()}
	rec := AutoPolicy{Policy: name, Result: autoPolicySucceeded}
	s.autoPolicies[k] = rec
	return rec
}

// dropAutoPoliciesLocked forgets the records of map mapName; the policies
// stay, as a policy outlives the instances that use it.
func (s *Server) dropAutoPoliciesLocked(mapName string) {
	for k := range s.autoPolicies {
		if strings.HasPrefix(k, mapName+"|") {
			delete(s.autoPolicies, k)
		}
	}
}

// AutoPolicyOf is what automation made for the attachment's consumer
// network, if anything.
func (s *Server) AutoPolicyOf(attachment, network string) AutoPolicy {
	name, ok := producerMap(attachment)
	if !ok {
		return AutoPolicy{}
	}
	net, _ := networkRel(network)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.autoPolicies[autoPolicyKey(name, net)]
}

func lastSeg(s string) string { return s[strings.LastIndex(s, "/")+1:] }

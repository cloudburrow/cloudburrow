package main

// A Dataflow job's workers reach the Cloud SQL private IPs of the VPC
// network they run on (#2215), as a Compute Engine VM on it does (#2141):
// the job's network or subnetwork option, else the project's network
// named default (docs.cloud.google.com/dataflow/docs/guides/
// specifying-networks, read 2026-11-25). Each instance's private IP and
// port, and its pooler's, are relayed to the instance's server on the
// host (beamrun.PrivateService); nothing else of the network is.
//
// And the Memorystore for Redis instances authorized on it (#2266): an
// instance's clients are "on the same VPC network as the instance's
// authorized network" (memorystore/docs/redis/networking), and Google's
// Pub/Sub to Redis template requires that "the Redis database endpoint
// must be accessible from the Dataflow workers' subnetwork"
// (dataflow/docs/guides/templates/provided/pubsub-to-redis, read
// 2026-11-29). An instance's host and port here are its server's host
// address (redisadmin's network.go), so a worker on its network reaches
// that address, its primary endpoint's, and its read endpoint's with read
// replicas; a worker on another network does not.
//
// The Compute Engine VMs on it are reached as a VM on it reaches them,
// through the job's gateway on the network (dataflowvpc.go).
//
// And the Managed Service for Apache Kafka clusters connected to one of
// its subnets (#2266 round 6): Google's Kafka templates read a cluster
// at its bootstrap address with kafkaReadAuthenticationMode
// APPLICATION_DEFAULT_CREDENTIALS (templates/provided/kafka-to-bigquery,
// read 2026-12-03), and a cluster is reached from "the VPC networks of
// the subnets" it is connected to (managed-service-for-apache-kafka/docs/
// networking-kafka, read 2026-12-03). Each endpoint's address in a
// subnet of the job's network (managedkafkanet.go) is relayed to the
// front, which picks the cluster and broker by TLS server name, and its
// name resolves to it, as Cloud DNS answers it on the network. The
// front's certificate is of the instance's CA, where Google's brokers'
// is publicly trusted: the job's JVMs trust that CA (beamrun's TrustCA).

import (
	"context"
	"net"
	"strconv"
	"strings"
	"time"

	redispb "cloud.google.com/go/redis/apiv1/redispb"

	"github.com/cloudburrow/cloudburrow/internal/beamrun"
	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
)

// redisLister lists a project's Memorystore for Redis instances, in
// every location (memorystoreAdminService.listInstances).
type redisLister func(ctx context.Context, project string) ([]*redispb.Instance, error)

// dataflowPrivateServices answers a job's private services: the Cloud
// SQL instances with a private IP on its network, and the Memorystore for
// Redis instances authorized on it. sql is the Cloud SQL Admin API's
// server (nil, or answering nil, when it is not served), redis lists the
// Memorystore instances (nil when Memorystore is not served), and api is
// Compute Engine's (nil when it is not served: a subnetwork is then not
// resolved, and a network is taken by its name).
func dataflowPrivateServices(sql func() *sqladmin.Server, redis redisLister, api func() *compute.Server, kafka func(network string) []beamrun.PrivateService, alloy func() *alloydb.Server) func(project, network, subnetwork, region string) []beamrun.PrivateService {
	return func(project, network, subnetwork, region string) []beamrun.PrivateService {
		rel := dataflowNetwork(project, network, subnetwork, region, api)
		if rel == "" {
			return nil
		}
		out := memorystorePrivateServices(redis, project, rel)
		if kafka != nil {
			out = append(out, kafka(rel)...)
		}
		// AlloyDB's private IPs on it (#2448, alloydbprivate.go).
		out = append(out, alloyDBDataflowServices(alloy, rel)...)
		var srv *sqladmin.Server
		if sql != nil {
			srv = sql()
		}
		if srv == nil {
			return out
		}
		for _, ep := range srv.PrivateEndpoints() {
			if ep.Network != rel || ep.HostAddr == "" {
				continue
			}
			name := "cloudsql " + ep.Instance
			out = append(out, beamrun.PrivateService{Name: name, IP: ep.IP, Port: sqlEnginePort(ep.DatabaseVersion), Target: ep.HostAddr})
			if ep.PoolerPort != 0 && ep.PoolerHostAddr != "" {
				out = append(out, beamrun.PrivateService{Name: name + " pooler", IP: ep.IP, Port: ep.PoolerPort, Target: ep.PoolerHostAddr})
			}
		}
		return out
	}
}

// memorystorePrivateServices are the addresses of the READY Memorystore
// for Redis instances authorized on network rel (projects/P/global/
// networks/N): those of the job's project and of the network's own (a
// Shared VPC host project's instances authorized on it).
func memorystorePrivateServices(redis redisLister, project, rel string) []beamrun.PrivateService {
	if redis == nil {
		return nil
	}
	projects := []string{project}
	if p, _, ok := strings.Cut(strings.TrimPrefix(rel, "projects/"), "/"); ok && p != project {
		projects = append(projects, p)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var out []beamrun.PrivateService
	for _, p := range projects {
		insts, err := redis(ctx, p)
		if err != nil {
			continue
		}
		for _, in := range insts {
			if in.GetState() != redispb.Instance_READY || compute.Rel(in.GetAuthorizedNetwork(), p) != rel {
				continue
			}
			id := in.GetName()[strings.LastIndex(in.GetName(), "/")+1:]
			add := func(name, host string, port int32) {
				if ip := net.ParseIP(host); ip == nil || ip.To4() == nil || ip.IsUnspecified() || port <= 0 {
					return
				}
				out = append(out, beamrun.PrivateService{Name: name, IP: host, Port: int(port),
					Target: net.JoinHostPort(host, strconv.Itoa(int(port)))})
			}
			add("memorystore "+id, in.GetHost(), in.GetPort())
			if in.GetReadEndpoint() != "" {
				add("memorystore "+id+" read endpoint", in.GetReadEndpoint(), in.GetReadEndpointPort())
			}
		}
	}
	return out
}

// dataflowNetwork is the relative name (projects/P/global/networks/N) of
// the network a job's workers run on: its subnetwork's network when it
// names one (a complete URL, regions/R/subnetworks/S, or a name in the
// job's region), else its network (a name, or a complete URL), else
// default; "" when its subnetwork is not one Compute Engine has.
func dataflowNetwork(project, network, subnetwork, region string, api func() *compute.Server) string {
	if subnetwork != "" {
		var c *compute.Server
		if api != nil {
			c = api()
		}
		if c == nil {
			return ""
		}
		n, ok := c.Subnetwork(subnetwork, project, region)
		if !ok {
			return ""
		}
		return compute.Rel(n, project)
	}
	if network == "" {
		network = "default"
	}
	rel := compute.Rel(network, project)
	if !strings.Contains(rel, "/") {
		rel = "projects/" + project + "/global/networks/" + rel
	}
	return rel
}

// computeAPIOf is s's Compute Engine API, or nil when Compute Engine is
// not served. runUp's compute is the compute host (#2209), which hides the
// compute package there.
func computeAPIOf(s *computeService) func() *compute.Server {
	if s == nil {
		return nil
	}
	return s.API
}

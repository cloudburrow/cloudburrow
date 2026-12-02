# Cloud DNS

Cloud DNS (`dns.googleapis.com` v1, #2350) is served with Compute Engine (`--services compute`).
Google publishes no Cloud DNS emulator; CloudBurrow serves the API in the CLI process.

## Endpoints

| What | Where |
|---|---|
| The v1 API, JSON | the Compute Engine port (`--port-compute`, default `9031`) under `/dns/v1/` |
| Cloud DNS's DNS server, UDP and TCP | `--port-clouddns` (default `9077`), exported as `CLOUDBURROW_CLOUDDNS_SERVER` |

- Go: `dns.NewService(ctx, option.WithEndpoint("http://"+os.Getenv("CLOUDBURROW_COMPUTE_ENDPOINT")+"/"), option.WithoutAuthentication())`
  with `google.golang.org/api/dns/v1`.
- gcloud: `cloudburrow gcloud-setup` writes the `dns` override (`http://HOST:PORT/dns/v1/`), so
  `gcloud dns managed-zones`, `gcloud dns record-sets`, `gcloud dns record-sets transaction`,
  `gcloud dns policies` and `gcloud dns response-policies` (and `rules`) work.
- Terraform: `cloudburrow terraform` sets `dns_custom_endpoint`, for `google_dns_managed_zone`,
  `google_dns_record_set`, `google_dns_policy`, `google_dns_response_policy` and
  `google_dns_response_policy_rule`.
- The console: Network services > Cloud DNS (`/net-services/dns/zones`), with the DNS server
  policies (`/net-services/dns/policies`) and Response policies
  (`/net-services/dns/response-policies`) tabs.
- A server policy's inbound forwarding entry points: one listener a network on the host, UDP and
  TCP, its address shown on the policy's In use by tab (Local address).

## What is served

- Managed zones, public and private. A private zone is bound to Compute Engine networks
  (`privateVisibilityConfig.networks`, which must exist) and Kubernetes Engine clusters
  (`gkeClusters`). Creating a zone adds its apex NS and SOA as change `0`.
- Record sets of the types A, AAAA, CAA, CNAME, DS, HTTPS, IPSECKEY, MX, NAPTR, NS, PTR, SOA, SPF,
  SRV, SSHFP, SVCB, TLSA and TXT, through `changes.create` and the `resourceRecordSets` API.
- Changes are atomic: one failing check refuses the whole change. A deletion must match the
  record set exactly (name, type, TTL and every record), or the change is `412 conditionNotMet`.
- The documented errors (<https://docs.cloud.google.com/dns/docs/error-messages>) and limits
  (<https://docs.cloud.google.com/dns/quotas>): 1,000 additions and 1,000 deletions and 100,000
  bytes of records per change, 8 name servers per delegation, 5 public zones of one DNS name.
- The API never changes the SOA serial. `gcloud dns record-sets transaction` bumps it in the same
  change, as on Google.

- Service Directory zones (#2357): a private zone with `serviceDirectoryConfig` answers from its
  Service Directory namespace's services and endpoints (A, AAAA and SRV), and takes no records of
  its own. See [servicedirectory.md](servicedirectory.md#dns).

- Forwarding zones (`forwardingConfig`) and peering zones (`peeringConfig`), private only.
  A forwarding target is exactly one of an IPv4 address, an IPv6 address or a domain name (a
  domain target is the zone's only one); the prohibited ranges of
  dns/docs/zones/forwarding-zones are refused. A forwarding or peering zone takes no records.
- DNS server policies (`policies`): inbound forwarding, logging and alternative name servers, one
  policy a network; a policy still bound to a network is not deleted.
- Response policies and their rules (`responsePolicies`, `responsePolicyRules`), on networks and
  Kubernetes Engine clusters: local data, or passthru (`behavior: bypassResponsePolicy`).
- Query logging: a server policy's `enableLogging` and a public zone's
  `cloudLoggingConfig.enableLogging` write `dns.googleapis.com/dns_queries` entries
  (`dns_query` resource) to Cloud Logging, when the instance runs it.

What later rounds build is in [gaps.md](gaps.md#cloud-dns). Their APIs answer
`501 notImplemented`: reverse lookup zones; DNSSEC; routing policies; DNS64; outbound endpoints and
the v1 locations; and IAM on zones.

## Resolution

**Public zones** are answered authoritatively on the Cloud DNS port:

```sh
dig @127.0.0.1 -p 9077 www.example.com A
```

The answer has the AA flag. CNAMEs are followed within the zone. Wildcards, NXDOMAIN and NODATA
come with the zone's SOA. A delegation answers as a referral with glue. A name outside every
public zone answers `REFUSED`. Replies over UDP are truncated past 1,440 bytes, so the client
retries over TCP.

**VMs, Kubernetes Engine pods and Cloud Run services** resolve through their own cluster's
resolver, in Google's order (dns/docs/zones/zones-overview):

1. A server policy's alternative name servers take every query of its networks; SERVFAIL when
   none answers.
2. The network's response policy (a pod: its cluster's first). An exact rule wins over a
   wildcard, the longest wildcard over a shorter one. Local data answers; passthru goes on.
3. Private, forwarding and peering zones bound to the network or cluster, the most specific
   first. A forwarding zone asks its targets, SERVFAIL when none answers. A peering zone resolves
   the name again as its target network would, one hop at most.
4. The VM's internal DNS (`/etc/hosts`).
5. Public DNS: Cloud DNS's own public zones, then the machine's resolver.

A forwarding target or alternative name server in an RFC 1918 range, or with
`forwardingPath: private`, is reached through the VPC network: the running VM of the network
with that address, over TCP on port 53, once the network's firewall rules allow
`35.199.192.0/19` in on the port. The query reaches the target's own address from inside that VM,
so a DNS server that listens on its interface's address alone answers. Other targets are asked
directly from the host.

The instance's cluster runs the VMs. Each Kubernetes Engine cluster is a kind cluster of its own.
Each of these clusters' CoreDNS gets one server block per name Cloud DNS may answer for its pods
(public zones, the private, forwarding and peering zones it may see, response policy rules). The
block forwards the names to the Cloud DNS port over TCP, and marks each query with who asked.
Under an alternative name server policy the main block forwards every name. Cloud Run services
with VPC egress (Direct VPC egress or a connector) run in the instance's cluster; their pods'
addresses map to their egress network.

- In the instance's cluster, the asking pod's address goes in an EDNS Client Subnet option.
  Cloud DNS maps the address to the VM whose guest last reported it, and then to that VM's
  network.
- In a Kubernetes Engine cluster, the block adds an EDNS local option naming the cluster. Cloud
  DNS answers from the zones bound to the cluster's network or to the cluster itself.

When nothing in Cloud DNS answers a query, Cloud DNS closes the TCP connection without a reply,
and CoreDNS asks its next upstream, the machine's own resolver, as a VM would resolve the name on
Google through public DNS.
The blocks are rewritten within seconds of a zone being made, bound, rebound or deleted, and of a
cluster starting. CoreDNS's reload interval is set to 2 seconds.

A VM's own internal names come from its `/etc/hosts` and win over a private zone of the same
name ([gaps.md](gaps.md#cloud-dns)).

**Inbound forwarding.** A server policy with `enableInboundForwarding` reserves an address of
purpose `DNS_RESOLVER` in each subnet of its networks (the primary IPv4 range; subnets with
another purpose are left out). Those addresses are not reachable from the host, so each network
also gets a listener on the instance's bind address; queries to it are resolved as the network
resolves them. The console shows it on the policy's In use by tab.

## State

Zones, record sets, changes, operations, server policies and response policies are kept in `clouddns.json` in the instance's state
directory. In persistent mode they survive `stop` and `up`. `cloudburrow reset` (with Compute
Engine) deletes them.

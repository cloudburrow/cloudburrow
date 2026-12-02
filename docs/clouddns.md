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
  `gcloud dns dns-keys`, `gcloud dns policies` and `gcloud dns response-policies` (and `rules`)
  work.
- Terraform: `cloudburrow terraform` sets `dns_custom_endpoint`, for `google_dns_managed_zone`,
  `google_dns_record_set`, `google_dns_policy`, `google_dns_response_policy`,
  `google_dns_response_policy_rule`, `google_dns_managed_zone_iam_*` and the `google_dns_keys`
  data source.
- The console: Network services > Cloud DNS (`/net-services/dns/zones`), with the DNS server
  policies (`/net-services/dns/policies`), Response policies
  (`/net-services/dns/response-policies`) and Outbound endpoints
  (`/net-services/dns/outbound-endpoints`) tabs. A zone's page has its Registrar setup (DNSSEC
  keys and DS record) and Permissions.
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

Round 3:

- DNSSEC on public zones (`dnssecConfig`: `on`, `off`, `transfer`; key specs; NSEC3 or NSEC).
  `dnsKeys` lists the zone's key-signing and zone-signing keys with their DS digests. The DNS
  server signs answers online for queries with the DO bit.
- Routing policies: weighted round robin, geo-based (with fencing) and failover, with
  health-checked targets. In private zones the targets are internal load balancers, healthy as
  their backends are. In public zones they are external endpoints, probed with a global health
  check that has three source regions. ALIAS records sit at a public zone's apex.
- Managed reverse lookup zones (`reverseLookupConfig`). These answer the PTRs of the VMs'
  addresses, as Compute Engine's internal DNS does for every RFC 1918 address.
- IAM on managed zones (`getIamPolicy`, `setIamPolicy`, `testIamPermissions`), on the v1 path and
  on v2's `projects/P/locations/global/managedZones/Z`, which `gcloud beta dns managed-zones
  get-iam-policy` and `set-iam-policy` call. With
  `--iam-enforcement=on`, every `dns.*` method is checked on the project, or on the zone.
- DNS64 on a server policy. An IPv6-only VM gets `64:ff9b::/96` AAAA answers for names that have
  only A records.
- Outbound endpoints (Preview on Google) and the v1 locations and operations. An endpoint takes an
  address of a proxy-only subnet. A forwarding zone or server policy that names endpoints sends
  its queries from the first endpoint's address: the target network's firewall rules must allow
  that address in on port 53, not `35.199.192.0/19`.
- Cloud Run jobs with VPC egress resolve their network's private zones, as services do.
- Service Directory zones (#2357): a private zone with `serviceDirectoryConfig` answers from its
  Service Directory namespace's services and endpoints (A, AAAA and SRV), and takes no records of
  its own. See [servicedirectory.md](servicedirectory.md#dns).


What is still open is in [gaps.md](gaps.md#cloud-dns).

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
4. Compute Engine's internal DNS: `VM.ZONE.c.PROJECT.internal` and the PTRs of the VMs'
   addresses. The PTRs of the RFC 1918 ranges come before a private zone less specific than the
   range's own.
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

A VM's `/etc/hosts` holds its own name only, as on Google. For `getent`, that name wins over a
private zone of the same name; `dig` asks the resolver, which answers from the zone. The guest's
search domains are `ZONE.c.PROJECT.internal c.PROJECT.internal`. The instance's CoreDNS and each
Kubernetes Engine cluster's forward `c.PROJECT.internal.` and the VMs' reverse zones to Cloud DNS.

**Routing policies** are answered by asker. A VM's region is its zone's. A pod's region is its
cluster's location. Any other asker, such as a query to the Cloud DNS port from the host, counts
as `us-central1`. Health is checked every second:

- An internal load balancer's health comes from its backends' health checks.
- An external endpoint is probed by this machine alone, at the health check's interval and
  thresholds.

**Outbound endpoints.** A forwarding zone or alternative name server that names endpoints is
asked from the first endpoint's address, inside the network: the firewall rules are checked for
that address, so the zone answers SERVFAIL until a rule lets the proxy-only subnet in on port 53.
As for other private targets, the packet itself reaches the server from inside its VM, so its
source address there is not the endpoint's.

**Inbound forwarding.** A server policy with `enableInboundForwarding` reserves an address of
purpose `DNS_RESOLVER` in each subnet of its networks (the primary IPv4 range; subnets with
another purpose are left out). Those addresses are not reachable from the host, so each network
also gets a listener on the instance's bind address; queries to it are resolved as the network
resolves them. The console shows it on the policy's In use by tab.

## State

Zones (with their DNSSEC keys and IAM policies), record sets, changes, operations, server
policies, response policies, outbound endpoints and location operations are kept in
`clouddns.json` in the instance's state
directory. In persistent mode they survive `stop` and `up`. `cloudburrow reset` (with Compute
Engine) deletes them.

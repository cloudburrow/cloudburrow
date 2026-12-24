# Cloud DNS

Cloud DNS (`dns.googleapis.com` v1, #2350) is served with Compute Engine (`--services compute`).
Google publishes no Cloud DNS emulator; CloudBurrow serves the API in the CLI process.

## Endpoints

| What | Where |
|---|---|
| The v1 API, JSON | the Compute Engine port (`--port-compute`, default `9031`) under `/dns/v1/` |
| Cloud DNS's DNS server, UDP and TCP | `--port-clouddns` (default `9077`), exported as `CLOUDBURROW_CLOUDDNS_SERVER` |

- Go: `dns.NewService(ctx, option.WithEndpoint("http://"+os.Getenv("CLOUDBURROW_COMPUTE_ENDPOINT")+"/"))`, with application default credentials, the fixture after `cloudburrow env` (every call needs a credential the instance issued, #3413),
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

- Round 5 (#2350):
  - Cross-project bindings under `--iam-enforcement=on`, as dns/docs/zones/cross-project-binding,
    .../peering-zones and dns/docs/access-control describe them. A zone's, server policy's or
    response policy's create or update needs, beside its method's own permission:
    `dns.networks.bindPrivateDNSZone`, `bindPrivateDNSPolicy` or `bindDNSResponsePolicy` (and
    `dns.gkeClusters.bindPrivateDNSZone` or `bindDNSResponsePolicy`) on each bound network's or
    cluster's project. A peering zone needs `dns.networks.targetWithPeeringZone` on its target
    network's project; DNS Peer (`roles/dns.peer`) holds only that. A Service Directory zone needs
    `servicedirectory.namespaces.associatePrivateZone` on its namespace. So a service project's
    zone on a Shared VPC host project's network needs a role in the host project. A denial is
    `403` naming the permission.
  - A private zone may not be bound to a network of a project in another organization (`400`).
  - Inbound forwarding entry points (the `DNS_RESOLVER` addresses of a policy with
    `enableInboundForwarding`) answer the network's VMs on port 53, over UDP and TCP. A VM needs
    an external IP address or a subnet with Private Google Access. The network's firewall rules do
    not apply, as on Google. The host is not in the network (Google reaches entry points from
    on-premises only over Cloud VPN or Interconnect, #2383), so it queries each network's
    listener on the policy's In use by tab.
  - DNS64 is tested end to end: an IPv6-only VM gets `64:ff9b::/96` answers for names with only
    A records; a dual-stack VM of the same policy does not.
  - Cloud Asset Inventory lists record sets
    (`//dns.googleapis.com/projects/NUMBER/locations/global/managedZones/ZONE_ID/rrsets/NAME/TYPE`),
    response policies and their rules (#2366).
    The name format is UNVERIFIED (re-read 2026-12-02: https://cloud.google.com/asset-inventory/docs/resource-name-format).

- Round 6 (#2350):
  - Cloud DNS for GKE (kubernetes-engine/docs/how-to/cloud-dns and .../concepts/about-cloud-dns,
    re-read 2026-12-02). A Kubernetes Engine cluster's `networkConfig.dnsConfig` takes
    `clusterDns` (`CLOUD_DNS`, `KUBE_DNS`, `PLATFORM_DEFAULT`), `clusterDnsScope`
    (`CLUSTER_SCOPE`, the default with Cloud DNS, or `VPC_SCOPE` with `clusterDnsDomain`) and
    `additiveVpcScopeDnsDomain` (beside cluster scope). Autopilot clusters get Cloud DNS's
    cluster scope; VPC scope is refused on Autopilot, additive VPC scope in a Shared VPC service
    project. A Standard cluster moves from kube-dns to Cloud DNS (and back from cluster scope),
    and turns additive VPC scope on or off, with `desired_dns_config`; the scope and the domains
    cannot change once set (`FAILED_PRECONDITION`). gcloud's `--cluster-dns`,
    `--cluster-dns-scope`, `--cluster-dns-domain`, `--additive-vpc-scope-dns-domain` and
    `--disable-additive-vpc-scope`, and Terraform's `dns_config`, are tested.
  - With a VPC scope, Cloud DNS keeps the cluster's Services in a private zone of its network,
    `gke-CLUSTER_NAME-CLUSTER_HASH-dns` (VPC scope) or `...-dns-vpc` (additive VPC scope, headless
    Services only), and their PTRs as rules of the network's response policy
    `gke-NETWORK_NAME_HASH-rp`. A ClusterIP Service is `SERVICE.NAMESPACE.svc.DOMAIN` to its
    virtual addresses, with an SRV record per named port; a headless Service is its ready pods'
    addresses, and each pod `HOSTNAME.SERVICE.NAMESPACE.svc.DOMAIN` (its hostname, or its address
    with hyphens); an ExternalName Service a CNAME. The network's VMs and the cluster's pods
    resolve them. The records follow the cluster within 5 seconds, a manual change of the zone is
    put back, and the zone and rules go with the cluster or its VPC scope. A cluster whose network
    is bound to a response policy of another name is refused (`FAILED_PRECONDITION`).
  - `resourceRecordSets.list`'s `filter` (AIP-160, as the v1 API documents it):
    `name="NAME"` or `name=has_suffix("SUFFIX")`, optionally `AND type="TYPE"`; with `name` or
    `type` parameters, or without a name, `400 invalid`.
  - The console's Kubernetes Engine Create cluster has **DNS provider**, **Cloud DNS scope** and
    **Custom domain** (Standard), and the cluster's Details show **DNS provider** and **Cloud DNS
    scope**.

- Round 7 (#2350):
  - Zonal Cloud DNS (dns/docs/zones/zones-overview#zonal_zones and
    .../configure-zonal-cluster-scopes, re-read 2026-12-02). The v2 API
    (`/dns/v2/projects/P/locations/LOCATION/...`, and the same joined to the v1 override, as
    gcloud's `--location` sends it) serves managed zones, record sets, changes, response
    policies and their rules in each Google Cloud zone: a service of the zone's own, whose
    resources only the pods of clusters on nodes in that zone see. A zonal zone must be private
    and scoped to Kubernetes Engine clusters of the zone's region (forwarding or not); a public,
    network-scoped, peering, managed reverse lookup or Service Directory zone, a server policy
    and a network-scoped response policy are refused (`400 invalid`). The location `global` is
    the v1 API's. Go: `google.golang.org/api/dns/v2`; gcloud: `gcloud dns managed-zones list
    --location=ZONE`. Terraform's `google_dns_managed_zone` has no location.
  - Cloud DNS for GKE's cluster scope (kubernetes-engine/docs/concepts/about-cloud-dns, re-read
    2026-12-02). A cluster with `CLOUD_DNS` and cluster scope gets, in each zone of its region, a
    zonal private zone `gke-CLUSTER_NAME-CLUSTER_HASH-dns` of `cluster.local` and a response
    policy `gke-CLUSTER_NAME-CLUSTER_HASH-rp` of its PTRs, both scoped to the cluster. Its
    pods' `resolv.conf` names the metadata server, `169.254.169.254` (Autopilot's NodeLocal
    DNSCache `169.254.20.10`), with `ZONE.c.PROJECT.internal c.PROJECT.internal google.internal`
    after Kubernetes' own search domains; a VPC scope's pods search its domain. Each node
    answers that address with a hostNetwork DaemonSet (`kube-system/cloud-dns-node`, the
    cluster's own CoreDNS image), which sends every query to Cloud DNS marked with the cluster
    and the pod's address; Cloud DNS answers from the zone's service of the pod's node, then
    the cluster's global resources, then the network's, then the internet's.
  - The kube-dns ConfigMap's `stubDomains` and `upstreamNameservers` (Standard, cluster scope)
    become global forwarding zones of the cluster, `gke-CLUSTER_NAME-CLUSTER_HASH-DOMAIN_HASH`
    and `...-upstream` (of `.`), whose targets Cloud DNS forwards to as any forwarding zone's.
  - A headless Service's records hold at most 3,500 IPv4 and 2,000 IPv6 pod addresses.
  - A `LoadBalancer` Service of a Kubernetes Engine cluster gets its load balancer from the
    GKE load balancer controller (#2365, [gke.md](gke.md#loadbalancer-services)), which writes
    the address in the Service's `status.loadBalancer.ingress`. Cloud DNS for GKE adds the PTR
    of that address to the Service's name (round 7), and removes it with the Service.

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
   Records other services keep in the network come here too, each name a private zone of its own:
   Cloud SQL's DNS automation records (`*.REGION.sql-psc.goog`, `*.global.sql-psc.goog`) of its
   automatic Private Service Connect endpoints, and Service Directory's `p.googleapis.com` and
   producer-domain zones of Private Service Connect endpoints
   ([servicedirectory.md](servicedirectory.md)).
4. Compute Engine's internal DNS: `VM.ZONE.c.PROJECT.internal`, the global
   `VM.c.PROJECT.internal` (see below), `metadata.google.internal` (VMs only) and the PTRs of the
   VMs' addresses. The PTRs of the RFC 1918 ranges come before a private zone less specific than
   the range's own.
5. Public DNS: Cloud DNS's own public zones, then the machine's resolver.

A forwarding target or alternative name server in an RFC 1918 range, or with
`forwardingPath: private`, is reached through the VPC network: the running VM of the network
with that address, over TCP on port 53, once the network's firewall rules allow
`35.199.192.0/19` in on the port. The query reaches the target's own address from inside that VM,
so a DNS server that listens on its interface's address alone answers. A target at an internal
passthrough Network Load Balancer's forwarding rule (Google's "Type 1" targets, with port 53 or
all ports) reaches one of its backend VMs, a healthy one first, in turn, at the backend's own
address, once the firewall rules let `35.199.192.0/19` into that VM. Other targets are asked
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
- In a Kubernetes Engine cluster with Cloud DNS (round 7), the pods ask the node's
  `cloud-dns-node` server at the metadata server's address instead of CoreDNS; it adds the
  cluster's option and the pod's address (EDNS Client Subnet), from which Cloud DNS finds the
  pod's node and its zone.

When nothing in Cloud DNS answers a query, Cloud DNS closes the TCP connection without a reply,
and CoreDNS asks its next upstream, the machine's own resolver, as a VM would resolve the name on
Google through public DNS.
Names that never leave a VPC on Google, or that public DNS answers NXDOMAIN, are answered
NXDOMAIN by Cloud DNS when nothing else answers them: `.internal`, RFC 1918's reverse zones and
the other local names (#2755), and, since #2839, names under `.local` (a search walk past
`cluster.local`) and under an all-numeric top-level domain (CoreDNS's loop check). The blocks of
`c.PROJECT.internal.`, `google.internal.`, the RFC 1918 reverse zones and any private zone under
`.internal` ask Cloud DNS alone (#2839). They never fall back to the machine's resolver. When
Cloud DNS can't be reached, for example while an instance restarts, the answer is SERVFAIL, and
a guest's search walk goes on to the next domain. Before this, a Compute Engine guest's lookup of
`cloudburrow-host.cloudburrow.svc.cluster.local.ZONE.c.PROJECT.internal` went to public DNS
across a restart.
The blocks are rewritten within seconds of a zone being made, bound, rebound or deleted, and of a
cluster starting. CoreDNS's reload interval is set to 2 seconds.

A VM's `/etc/hosts` holds its own name only, as on Google. For `getent`, that name wins over a
private zone of the same name; `dig` asks the resolver, which answers from the zone. The guest's
search domains are `ZONE.c.PROJECT.internal c.PROJECT.internal google.internal`. The instance's
CoreDNS and each Kubernetes Engine cluster's forward `c.PROJECT.internal.`, `google.internal.` and
the VMs' reverse zones to Cloud DNS.

**Global internal names** (compute/docs/internal-dns, migrate-to-zonal-dns, #2350 round 4).
Zonal DNS is the default, as for projects made since September 2018. Metadata `VmDnsSetting`
`GlobalDefault`, on the project (`gcloud compute project-info add-metadata`) or on a VM, gives
global DNS; the VM's own setting wins. Under global DNS the guest's hostname is
`VM.c.PROJECT.internal`, its search domains `c.PROJECT.internal google.internal`, and every VM of
the project answers by its global name. Under zonal DNS a global name answers only for VMs of the
asker's region and project, as Google's zonal DNS does. A pod's setting is its project's.
`projects.get` answers `vmDnsSetting` `GLOBAL_DEFAULT` or `ZONAL_ONLY` from the project's
metadata. A setting changed while a VM runs changes its search domains within seconds.

**Cloud SQL's DNS automation** (sql/docs/postgres/configure-dns). The names of an instance's
automatic Private Service Connect endpoints answer, as A records, to the VMs and pods of each
endpoint's network. They are not managed zones of the project. The customer's own name
(`dnsName`, `*.REGION.sql.goog`) is made in a private zone, as Google has it, with an A record at
the endpoint and a TXT record of the connection name; the connectors' DNS-name mode
(`WithDNSResolver` in Go) reads a TXT record of any private zone, or follows a CNAME to an
instance's DNS name and asks the Admin API's `connect.resolve`.

**Certificate Manager's DNS authorizations** (certificate-manager/docs/dns-authorizations). A
Google-managed certificate with DNS authorization is ACTIVE once each authorization's CNAME is
in a Cloud DNS public zone of the instance with the target it gives. Until then it is
PROVISIONING, its `provisioningIssue` `AUTHORIZATION_ISSUE` and each attempt FAILED with reason
`CONFIG` and `CNAME_MISMATCH` in its details. The records are checked again every 3 seconds.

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

Zones (with their DNSSEC keys and IAM policies, and the cluster of a Cloud DNS for GKE zone),
record sets, changes, operations, server policies, response policies, outbound endpoints and
location operations are kept in
`clouddns.json` in the instance's state
directory; each zonal service's (round 7) in `clouddns-zonal-ZONE.json` beside it. In persistent mode they survive `stop` and `up`. `cloudburrow reset` (with Compute
Engine) deletes them.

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
  `gcloud dns managed-zones`, `gcloud dns record-sets` and `gcloud dns record-sets transaction` work.
- Terraform: `cloudburrow terraform` sets `dns_custom_endpoint`, for `google_dns_managed_zone`
  and `google_dns_record_set`.
- The console: Network services > Cloud DNS (`/net-services/dns/zones`).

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

What later rounds build is in [gaps.md](gaps.md#cloud-dns). Their APIs answer
`501 notImplemented`: forwarding, peering and reverse lookup zones; server and response policies;
DNSSEC; routing policies; logging; and IAM on zones.

## Resolution

**Public zones** are answered authoritatively on the Cloud DNS port:

```sh
dig @127.0.0.1 -p 9077 www.example.com A
```

The answer has the AA flag. CNAMEs are followed within the zone. Wildcards, NXDOMAIN and NODATA
come with the zone's SOA. A delegation answers as a referral with glue. A name outside every
public zone answers `REFUSED`. Replies over UDP are truncated past 1,440 bytes, so the client
retries over TCP.

**Private zones** reach VMs and Kubernetes Engine pods through their own cluster's resolver.

The instance's cluster runs the VMs. Each Kubernetes Engine cluster is a kind cluster of its own.
Each of these clusters' CoreDNS gets one server block per private zone its pods may see. The
block forwards the zone's names to the Cloud DNS port over TCP, and marks each query with who
asked:

- In the instance's cluster, the asking pod's address goes in an EDNS Client Subnet option.
  Cloud DNS maps the address to the VM whose guest last reported it, and then to that VM's
  network.
- In a Kubernetes Engine cluster, the block adds an EDNS local option naming the cluster. Cloud
  DNS answers from the zones bound to the cluster's network or to the cluster itself.

The most specific visible zone answers. When no zone bound to the asker matches, the query goes
to the machine's own resolver, as a VM on an unbound network would resolve the name on Google.
The blocks are rewritten within seconds of a zone being made, bound, rebound or deleted, and of a
cluster starting. CoreDNS's reload interval is set to 2 seconds.

A VM's own internal names come from its `/etc/hosts` and win over a private zone of the same
name. Cloud Run's containers do not see private zones. Both are in [gaps.md](gaps.md#cloud-dns).

## State

Zones, record sets, changes and operations are kept in `clouddns.json` in the instance's state
directory. In persistent mode they survive `stop` and `up`. `cloudburrow reset` (with Compute
Engine) deletes them.

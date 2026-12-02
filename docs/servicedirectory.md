# Service Directory

Service Directory (`servicedirectory.googleapis.com` v1 and v1beta1, #2357) is served with Compute
Engine (`--services compute`). Google publishes no Service Directory emulator, so CloudBurrow
serves the API in the CLI process. Cloud DNS's Service Directory zones answer from its namespaces
([clouddns.md](clouddns.md)).

## Endpoints

| What | Where |
|---|---|
| gRPC, v1 and v1beta1 | the Compute Engine port (`--port-compute`, default `9031`), beside the other networking APIs; its `google.cloud.location.Locations` for the `servicedirectory.googleapis.com` authority (below) |
| JSON, v1 and v1beta1 | the Compute Engine port under `/servicedirectory/` (`/servicedirectory/v1/...`, `/servicedirectory/v1beta1/...`) |

- Go, gRPC: `servicedirectory.NewRegistrationClient(ctx, option.WithEndpoint(os.Getenv("CLOUDBURROW_COMPUTE_ENDPOINT")), option.WithoutAuthentication(), option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))`
  with `cloud.google.com/go/servicedirectory/apiv1`. `NewLookupClient` works the same way, and so
  do the `apiv1beta1` clients.
- Go, gRPC Locations: Network Security serves Locations on the same port, and Google tells the
  two apart only by host. Add `option.WithGRPCDialOption(grpc.WithAuthority("servicedirectory.googleapis.com"))`
  for Service Directory's own list. A client that reaches the port as `servicedirectory.googleapis.com`
  sends that authority anyway.
- Go, REST: `servicedirectory.NewRegistrationRESTClient(ctx, option.WithEndpoint("http://"+os.Getenv("CLOUDBURROW_COMPUTE_ENDPOINT")+"/servicedirectory"), option.WithoutAuthentication())`.
- gcloud: `cloudburrow gcloud-setup` writes the `servicedirectory` override
  (`http://HOST:PORT/servicedirectory/`, to which gcloud appends `v1/`). `gcloud service-directory`
  can then manage `namespaces`, `services`, `endpoints` and `locations`, including resolve and the
  IAM commands.
- Terraform: `cloudburrow terraform` sets `service_directory_custom_endpoint`. It covers
  `google_service_directory_namespace`, `_service` and `_endpoint`, and their namespace and
  service IAM resources. It also covers google-beta's `google_dns_managed_zone`
  `service_directory_config`.
- The console: Network services > Service Directory. Its Services tab is at
  `/net-services/service-directory/services` and its Namespaces tab at
  `/net-services/service-directory/namespaces`.

## What is served

These rules are Google's: the v1 and v1beta1 protos, the REST reference and the "Configure Service
Directory", "Query DNS" and quotas pages, read 2026-12-01.

- **Namespaces**, **services** and **endpoints**.
  - A namespace is in a region (not `global`). Its ID, and every service's and endpoint's ID, is
    an RFC 1035 label: lowercase letters, digits and hyphens, at most 63 characters, starting with
    a letter.
  - A project's number names the same namespace as its ID.
- **Labels and annotations.**
  - A namespace has at most 64 labels.
  - A service's annotations are at most 2,000 characters in all, and an endpoint's at most 512.
    v1beta1 calls them `metadata`.
  - An annotation key is an optional DNS subdomain prefix and `/`, then a name of at most 63
    characters.
- **An endpoint's address and port.**
  - `address` is an IPv4 or IPv6 address of at most 45 characters, with no port and no brackets.
  - `port` is 0 to 65535.
- **An endpoint's network.**
  - `network` is `projects/NUMBER/locations/global/networks/NAME`. A project ID is refused.
  - The network cannot be changed after creation.
- **Updates.** Every update needs an `update_mask`.
- **Deletes cascade.** Deleting a namespace deletes its services and their endpoints, and
  deleting a service deletes its endpoints.
- **Lists.**
  - `filter` is `field op value` (`=`, `!=`, `<`, `>`, `<=`, `>=`, `:`), joined by `AND`, `OR`
    and `NOT`, over `name`, `labels.KEY` or `annotations.KEY`, and an endpoint's `address` and
    `port`. A bare `labels.KEY` means that the key is present.
  - A field that does not exist matches nothing rather than failing.
  - `order_by` takes `name` (and an endpoint's `address` and `port`), with `asc` or `desc`.
  - Pages hold 100 by default.
- **`ResolveService`** answers the service with its endpoints, after `endpoint_filter`. It returns
  25 endpoints by default (`max_endpoints`) and at most 100.
- **IAM.**
  - Namespaces and services each keep their own IAM policy. Etags are checked, and conditions
    are refused, since Service Directory is not among the services that allow them.
  - With `up --iam-enforcement=on`, every call is checked against the
    `servicedirectory.*` permissions of the roles catalogue (`roles/servicedirectory.admin`,
    `editor`, `viewer` and `networkAttacher`). A create of an endpoint with a network also needs
    `servicedirectory.networks.attach`. Locations need `servicedirectory.locations.list` and
    `.get`.
- **v1beta1** reads and writes the same records as v1, and adds `create_time` and `update_time`.
  Its workloads (`.../workloads/...`) have only `getIamPolicy`, `setIamPolicy` and
  `testIamPermissions`, and no API makes one, so each answers `NOT_FOUND`.
- **Locations** are Compute Engine's regions, with no `global`. Over JSON they are under
  `/servicedirectory/v1/projects/P/locations`. Over gRPC, the call's `:authority` picks the API,
  as Google's hosts do. `servicedirectory.googleapis.com` (with or without `:443`, and the
  `.mtls.` host) gets Service Directory's list. `networksecurity.googleapis.com`, or the port's
  own address, gets Network Security's list, which has `global` too. The Go clients of both APIs
  send the same method, the same `name=projects/P` routing header and an `x-goog-api-client` that
  names no API (checked 2026-12-02 in `cloud.google.com/go/servicedirectory` 1.19.1 and
  `networksecurity` 0.21.1), so the host is the only thing that tells them apart.

Quotas are not enforced: Google's quotas page names them but gives no numbers (re-read
2026-12-02).

## Forwarding rules' registrations

A Compute Engine forwarding rule's `serviceDirectoryRegistrations` registers it, as Google's
"Register an internal load balancer", "Register an external passthrough Network Load Balancer"
and Private Service Connect pages describe it (read 2026-12-01). Only the rule's creation
registers. Its one registration (Google supports "only a single Service Directory resource") is
kept on the rule.

**Load balancers.** A regional internal passthrough Network Load Balancer's, regional internal
Application Load Balancer's or external passthrough Network Load Balancer's rule names a
`namespace` and `service` by ID. Both must exist in the rule's project and region.

- It registers one endpoint per port, `RULE-PORT`, at the rule's address. All ports register
  port 0. An internal rule's endpoint has the rule's network.
- The Service Directory API cannot change or delete those endpoints. It cannot delete their
  service or namespace while the rule exists either (`FAILED_PRECONDITION`).
- Deleting the rule deletes the endpoints.
- A global rule, a regional external Application Load Balancer's and a cross-region one are
  refused: Google registers only internal and network load balancers.
- gcloud: `gcloud beta compute forwarding-rules create ... --service-directory-registration=projects/P/locations/R/namespaces/N/services/S`.

**Endpoints for Google APIs** (`all-apis`, `vpc-sc`) register in their network's namespace.

- The namespace is the one given, or `goog-psc-NETWORK_NAME-NETWORK_ID`. It is in the
  `serviceDirectoryRegion` given, or `us-central1`. It is made when it does not exist.
- Every endpoint for Google APIs of a network uses the same region and namespace. A namespace
  must hold nothing else.
- Each endpoint registers a service `API-ENDPOINT` (`storage-xyz`, `compute-xyz` and so on) with
  one endpoint at its address.
- The network's first endpoint makes a private Service Directory zone of `p.googleapis.com.` on
  the network, so a VM there resolves `storage-xyz.p.googleapis.com`. It is refused when the
  network already has a `p.googleapis.com` zone. `noAutomateDnsZone` leaves the zone out.
- The network's last endpoint takes the namespace and the zone with it.
- gcloud: `gcloud compute forwarding-rules create NAME --global --target-google-apis-bundle=all-apis --service-directory-registration=projects/P/locations/REGION[/namespaces/N]`.

**Endpoints for published services** register a service of the endpoint's name.

- The namespace is the one given, or `goog-psc-default`, in the endpoint's region. It is made when
  it does not exist.
- The service has one endpoint, `default`, at the endpoint's address and port 443.
- When the producer's service attachment has `domainNames`, a zone `NAMESPACE--REGION` of the
  first is made on the endpoint's network.
- Deleting the endpoint deletes its service. The namespace and zone stay.

Google does not say which APIs an endpoint for Google APIs registers, the registered endpoints'
ID and port, or the automatic zone's name. CloudBurrow registers `bigquery`, `cloudkms`,
`compute`, `container`, `iam`, `logging`, `monitoring`, `pubsub`, `run`, `secretmanager`,
`sqladmin` and `storage`, as `default` on 443, and names the zone after the namespace
(UNVERIFIED, re-read 2026-12-01: <https://docs.cloud.google.com/vpc/docs/about-accessing-google-apis-endpoints>).

**IAM.** With `up --iam-enforcement=on`, a rule's creation and deletion also check the Service
Directory and Cloud DNS permissions Google's pages list for the task, beside the rule's own
Compute Engine permission (read 2026-12-02: configuring-ilb-in-sd, configuring-netlb-in-sd,
configure-private-service-connect-apis and configure-private-service-connect-services). A denial
is Compute Engine's 403, `Required 'PERMISSION' permission for 'RESOURCE'`, and nothing is
registered or deleted.

| Rule | Creation | Deletion |
|---|---|---|
| Load balancer | `servicedirectory.endpoints.create` on the service | `servicedirectory.endpoints.delete` on the service |
| Endpoint for Google APIs or a published service | `servicedirectory.namespaces.create` on `projects/P/locations/L` when the namespace is made; `servicedirectory.services.create` on the namespace; with the automatic zone, `servicedirectory.namespaces.associatePrivateZone` on the namespace, `dns.managedZones.create` on the project and `dns.networks.bindPrivateDNSZone` on the network | `servicedirectory.services.delete` on each service; with a network's last endpoint for Google APIs, `servicedirectory.namespaces.delete` on the namespace and `dns.managedZones.delete` on the project |

- Each Service Directory permission is checked where the Service Directory API checks it, so the
  namespace's and service's own policies count as well as the project's.
- Compute Network Admin holds `servicedirectory.namespaces.create`, `.delete` and
  `servicedirectory.services.create` and `.delete`, as Google's role does. Service Directory
  Editor and DNS Administrator hold the rest.
- Google's pages list these permissions for the whole task, not for each call. Which are checked
  only when a namespace or zone is made, and the denial's wording, are
  UNVERIFIED (re-read 2026-12-02).
- `servicedirectory.services.bind` is for Network Services' service bindings, which are not
  served ([gaps.md](gaps.md#service-directory)). No forwarding rule checks it.

## DNS

A private Cloud DNS zone with `serviceDirectoryConfig.namespace.namespaceUrl` answers from the
namespace. The namespace URL can be in its `https://servicedirectory.googleapis.com/v1/` form or
relative.

- `SERVICE.ZONE`: an A or AAAA record of every endpoint of the service.
- `ENDPOINT.SERVICE.ZONE`: that endpoint's address.
- `_SERVICE._tcp.SERVICE.ZONE` and `_SERVICE._tcp.ENDPOINT.SERVICE.ZONE`: SRV records pointing at
  `ENDPOINT.SERVICE.ZONE` and its port.

Only endpoints with an address are answered, and annotations are never answered. Google manages the
TTL, priority and weight, and does not publish them. CloudBurrow answers a TTL of 300, priority 0
and weight 0 (UNVERIFIED, re-read 2026-12-01: <https://docs.cloud.google.com/service-directory/docs/query-dns>).

The zone has these rules:

- It must be private and in the namespace's project, with one zone per namespace.
- It is bound only when it is created.
- It takes no records of its own. Only its apex SOA and NS may change.

The zone answers the VMs and Kubernetes Engine pods of its networks and clusters, as every private
zone does. An endpoint added through the API is answered at once.

Deleting the namespace leaves the zone. Its names then answer NXDOMAIN, and its
`serviceDirectoryConfig.namespace.deletionTime` says when the namespace went.

## Not served

These are listed in [gaps.md](gaps.md#service-directory):

- A gRPC Locations call to the port's own address (no `servicedirectory.googleapis.com`
  authority) gets Network Security's list, with `global`.
- Quotas are not enforced.
- Service connectivity automation's endpoints register nothing, and a Cloud SQL instance's
  service attachment has no domain name, so its endpoints get no producer-domain zone. Google's
  pages document neither.

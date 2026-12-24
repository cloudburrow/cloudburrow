# Service Directory

Service Directory (`servicedirectory.googleapis.com` v1 and v1beta1, #2357) is served with Compute
Engine (`--services compute`). Google publishes no Service Directory emulator, so CloudBurrow
serves the API in the CLI process. Cloud DNS's Service Directory zones answer from its namespaces
([clouddns.md](clouddns.md)).

## Endpoints

Google serves the API at a host of its own, `servicedirectory.googleapis.com`. CloudBurrow gives it a
port of its own too (since round 4), and the Compute Engine port keeps answering it.

| What | Where |
|---|---|
| gRPC and JSON, v1 and v1beta1 | its own port (`--port-servicedirectory`, default `9079`, exported as `CLOUDBURROW_SERVICEDIRECTORY_ENDPOINT`): JSON at `/v1/...` and `/v1beta1/...`, the paths Google's host takes; gRPC Locations here are always Service Directory's |
| gRPC, v1 and v1beta1, on the Compute Engine port | `--port-compute` (default `9031`), beside the other networking APIs; its `google.cloud.location.Locations` for the `servicedirectory.googleapis.com` authority only (below) |
| JSON, v1 and v1beta1, on the Compute Engine port | under `/servicedirectory/` (`/servicedirectory/v1/...`, `/servicedirectory/v1beta1/...`) |

- Go, gRPC: `servicedirectory.NewRegistrationClient(ctx, option.WithEndpoint(os.Getenv("CLOUDBURROW_SERVICEDIRECTORY_ENDPOINT")), option.WithoutAuthentication(), option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())), withToken)`
  with `cloud.google.com/go/servicedirectory/apiv1`. `NewLookupClient` works the same way, and so
  do the `apiv1beta1` clients. Its Locations are Service Directory's whatever the authority.
- Go, REST: `servicedirectory.NewRegistrationRESTClient(ctx, option.WithEndpoint("http://"+os.Getenv("CLOUDBURROW_SERVICEDIRECTORY_ENDPOINT")))`, with application default credentials. Every call needs a credential the instance issued (#3413): `withToken` is the per-call credential [credentials.md](credentials.md#go-clients) builds, and the fixture after `cloudburrow env` is the REST client's.
- On the Compute Engine port, Network Security serves gRPC Locations too, and the call's
  `:authority` picks the API, as Google's hosts do: add
  `option.WithGRPCDialOption(grpc.WithAuthority("servicedirectory.googleapis.com"))` there for
  Service Directory's list. Its REST is `http://HOST:PORT/servicedirectory`.
- gcloud: `cloudburrow gcloud-setup` writes the `servicedirectory` override at its own port
  (`http://HOST:9079/`, to which gcloud appends `v1/`). `gcloud service-directory` can then manage
  `namespaces`, `services`, `endpoints` and `locations`, including resolve and the IAM commands.
- Terraform: `cloudburrow terraform` sets `service_directory_custom_endpoint` to its own port's
  `/v1/`. It covers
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
- **Locations** are Compute Engine's regions, with no `global`. On its own port they are
  Service Directory's over gRPC and JSON (`/v1/projects/P/locations`), whatever the authority.
  On the Compute Engine port, JSON's are under `/servicedirectory/v1/projects/P/locations`, and
  over gRPC the call's `:authority` picks the API, as Google's hosts do:
  `servicedirectory.googleapis.com` (with or without `:443`, and the `.mtls.` host) gets Service
  Directory's list, and `networksecurity.googleapis.com`, or the port's own address, gets Network
  Security's list, which has `global` too. The Go clients of both APIs
  send the same method, the same `name=projects/P` routing header and an `x-goog-api-client` that
  names no API (checked 2026-12-02 in `cloud.google.com/go/servicedirectory` 1.19.1 and
  `networksecurity` 0.21.1), so the host is the only thing that tells them apart.

## Quotas

Google's quotas page names five quotas (re-read 2026-12-02:
<https://docs.cloud.google.com/service-directory/quotas>). It gives no value for any of them: the
values are on the console's Quotas page only. So each is a Cloud Quotas quota of
`servicedirectory.googleapis.com` with no default (`-1`, unlimited, which the console's Quotas &
System Limits shows as Unlimited), and a granted `QuotaPreference` is enforced, as on Google a
preference sets the value enforced.

| Quota ID | Google's name | Counted |
|---|---|---|
| `NAMESPACES-per-project-region` | Namespaces per project per region | a project's namespaces in the region, at `CreateNamespace` |
| `SERVICES-per-namespace` | Services per namespace | the namespace's services, at `CreateService` |
| `ENDPOINTS-per-service` | Endpoints per service | the service's endpoints, at `CreateEndpoint` |
| `REGISTRATION-REQUESTS-per-minute-per-project-region` | Registration requests per minute per region | every `RegistrationService` call (v1 and v1beta1, IAM methods included) naming the region, per minute (Google's rolling minute, from the first request, #3220) |
| `LOOKUP-REQUESTS-per-minute-per-project-region` | Lookup requests per minute per region | every `ResolveService` call naming the region, per minute (Google's rolling minute, from the first request, #3220) |

- Each has a `region` dimension: a preference may be for one region or for every region (a
  region's wins). A project's ID and number count as one project.
- A call past the value is refused with `RESOURCE_EXHAUSTED`, "Quota exceeded for quota metric
  'M' and limit 'L' of service 'servicedirectory.googleapis.com' for consumer 'project_number:N'.",
  with an `ErrorInfo` naming the quota. Over JSON its status is HTTP 413, as the page says ("With
  an API request, the response is HTTP status 413 Request Entity Too Large"); gRPC has no 413.
- The quota IDs and metric names, and the message, are UNVERIFIED (re-read 2026-12-02): Google
  publishes neither. A forwarding rule's registrations are not counted against them.
- The limits Google publishes as part of the API are enforced since round 1 (above): 64 labels
  of at most 63 characters, 2,000 characters of a service's annotations and 512 of an
  endpoint's, the address's 45 characters, and the port's range.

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
(UNVERIFIED, re-read 2026-12-02: <https://docs.cloud.google.com/vpc/docs/about-accessing-google-apis-endpoints>
and configure-private-service-connect-apis, which name `storage-xyz` and `compute-xyz` and
"other commonly used APIs in the API bundle", and records "only for a subset" of the APIs whose
names end in `googleapis.com`).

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
- `servicedirectory.services.bind` is for Cloud Service Mesh's service bindings (Network
  Services' `serviceBindings`), which are not served ([gaps.md](gaps.md#service-directory)): no
  forwarding rule checks it.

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
and weight 0 (UNVERIFIED, re-read 2026-12-02: <https://docs.cloud.google.com/service-directory/docs/query-dns>
and the quotas page's system limits, which say only that Service Directory manages them).

The zone has these rules:

- It must be private and in the namespace's project, with one zone per namespace.
- It is bound only when it is created.
- It takes no records of its own. Only its apex SOA and NS may change.

The zone answers the VMs and Kubernetes Engine pods of its networks and clusters, as every private
zone does. An endpoint added through the API is answered at once.

Deleting the namespace leaves the zone. Its names then answer NXDOMAIN, and its
`serviceDirectoryConfig.namespace.deletionTime` says when the namespace went.

## Service Directory for GKE

Service Directory for GKE (Preview at Google) registers a fleet's clusters' Kubernetes Services in
Service Directory (#2357 round 5). It works as "Service Directory for GKE overview" and "Configure
Service Directory for GKE" describe it (read 2026-12-02:
<https://docs.cloud.google.com/service-directory/docs/sd-gke-overview>,
<https://docs.cloud.google.com/service-directory/docs/configuring-sd-for-gke>).

To set it up:

1. Register the cluster to a fleet. Create it with `fleet.project` (`--fleet-project`, or the
   console's **Register to the fleet of this project**), or update it with `desiredFleet`. See
   [gkehub.md](gkehub.md).
2. Enable the fleet's `servicedirectory` feature. Use `gcloud alpha container fleet
   service-directory enable`, Terraform's `google_gke_hub_feature` named `servicedirectory` at
   `global`, or `features.create` in the GKE Hub API.
3. In each Kubernetes namespace, apply a `networking.gke.io/v1alpha1`
   `ServiceDirectoryRegistrationPolicy` named `default`. Each entry in its `spec.resources` has:
   - `kind: Service`;
   - a label `selector` (an empty one selects nothing);
   - `annotationsToSync`, the annotation keys copied to the endpoints.

The feature installs the policy's CustomResourceDefinition in every member cluster. While the
feature exists, the cluster is read every five seconds, and the selected Services are registered
as follows:

- The namespace is in the fleet project and the cluster's region, named after the Kubernetes
  namespace. The service is named after the Kubernetes Service.
- A ClusterIP Service gets one endpoint, at its cluster IP and service port.
- A NodePort Service gets one endpoint for each node running a ready pod of it, at the node's
  internal address and the node port.
- A LoadBalancer Service gets one endpoint, at its load balancer ingress address and service port.
- Each endpoint is named `CLUSTER-NNNNN` and has the cluster's network, in Service Directory's
  `projects/NUMBER/locations/global/networks/NAME` form.
- Clusters of one fleet that register the same Service each add their own endpoints to one
  shared service.

What the integration registers is read-only:

- The API cannot change or delete those services and endpoints, nor add endpoints to them
  (`FAILED_PRECONDITION`), as Google says the entities "can't be modified through the API".
- The console draws their actions disabled.
- A namespace holding them cannot be deleted.

A Service that is unlabelled, or whose policy goes, is withdrawn. So are a cluster's Services
when it leaves the fleet or is deleted, and every Service when the feature is disabled. A
service made through the API under the same name is never taken over: it is reported in the
member's state. The namespace stays.

A Service Directory zone on the namespace answers pods and VMs with the Services' addresses
([DNS](#dns)). Each member's outcome is its state in the feature (`OK`, `WARNING` naming what was
left out, or `ERROR`).

Driven by:

- `TestGKEServicesRegisteredInServiceDirectory2357` (compat, gke shard);
- `TestGcloudFleetServiceDirectory2357`;
- `TestTerraformFleetServiceDirectoryFeature2357`;
- `TestGKEServedClusterThroughTheBrowser` (the console's fleet registration).

UNVERIFIED (re-read 2026-12-02: the two pages above give one example of each and say no more):

- a headless Service's endpoints (here each ready pod's address and port);
- a Service with several ports (here one endpoint per port);
- the endpoint ID's number (here five digits from a hash of the address and port);
- an ExternalName Service (not registered here);
- whether the namespace goes with its last service (it stays here).

## Not served

These are listed in [gaps.md](gaps.md#service-directory):

- On the Compute Engine port, a gRPC Locations call to the port's own address (no
  `servicedirectory.googleapis.com` authority) gets Network Security's list, with `global`. Service
  Directory's own port answers its own.
- No quota has a default: Google publishes none, so only a granted preference is enforced.
- Cloud Service Mesh's service bindings (`servicedirectory.services.bind`): Network Services'
  `serviceBindings` are not served, and Google is retiring them ("Creating new service binding
  resources will be disabled", re-read 2026-12-02).
- Service connectivity automation's endpoints register nothing, and a Cloud SQL instance's
  service attachment has no domain name, so its endpoints get no producer-domain zone. Google's
  pages document neither.
- Service Directory for GKE is served for this instance's own clusters only. The GKE Hub API serves
  memberships (made through `Cluster.fleet`) and the `servicedirectory` feature, and answers 501
  for its other features, scopes, fleets and IAM methods ([gkehub.md](gkehub.md)). A policy's
  `status` is not written.

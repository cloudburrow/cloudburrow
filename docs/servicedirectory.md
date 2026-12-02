# Service Directory

Service Directory (`servicedirectory.googleapis.com` v1 and v1beta1, #2357) is served with Compute
Engine (`--services compute`). Google publishes no Service Directory emulator, so CloudBurrow
serves the API in the CLI process. Cloud DNS's Service Directory zones answer from its namespaces
([clouddns.md](clouddns.md)).

## Endpoints

| What | Where |
|---|---|
| gRPC, v1 and v1beta1 | the Compute Engine port (`--port-compute`, default `9031`), beside the other networking APIs |
| JSON, v1 and v1beta1 | the Compute Engine port under `/servicedirectory/` (`/servicedirectory/v1/...`, `/servicedirectory/v1beta1/...`) |

- Go, gRPC: `servicedirectory.NewRegistrationClient(ctx, option.WithEndpoint(os.Getenv("CLOUDBURROW_COMPUTE_ENDPOINT")), option.WithoutAuthentication(), option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))`
  with `cloud.google.com/go/servicedirectory/apiv1`. `NewLookupClient` works the same way, and so
  do the `apiv1beta1` clients.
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
    `servicedirectory.networks.attach`.
- **v1beta1** reads and writes the same records as v1, and adds `create_time` and `update_time`.
  A workload's IAM policy (`.../workloads/...`) answers 501.
- **Locations** are Compute Engine's regions.

Quotas are not enforced: Google documents no number for them.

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
and weight 0 (UNVERIFIED (re-read 2026-12-01)).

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

- Load balancers' and Private Service Connect endpoints' `serviceDirectoryRegistrations`
  register nothing.
- gRPC `google.cloud.location.Locations` on the Compute Engine port is answered by Network
  Security, so it lists `global` beside the regions. JSON's `/servicedirectory/v1/projects/P/locations`
  lists the regions alone.

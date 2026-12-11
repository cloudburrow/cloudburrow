package alloydb

// Outbound public IP's egress path (#2573), as Google documents it
// (re-read 2026-12-07: docs.cloud.google.com/alloydb/docs/connect-public-ip
// and connection-overview):
//
//   - "Outbound public IP: Assigns two static outbound public IP addresses
//     to a primary or secondary instance so your database can initiate
//     connections to external sources, such as during a database
//     migration";
//   - "AlloyDB also supports outbound connections from your instance to
//     the public internet", to "query data from an external database
//     within AlloyDB using foreign data wrappers such as postgres_fdw or
//     oracle_fdw", and "you can add your instance's outbound IP addresses
//     to the external database's allowlist";
//   - the two addresses "remain consistent until you disable outbound
//     connectivity on your instance".
//
// Here a server's own connections (dblink, postgres_fdw, a subscription,
// any client its SQL starts) leave for any address only while its
// instance has outbound public IP (outboundOn: a primary or a secondary
// with network_config.enable_outbound_public_ip; a read pool never has
// it). Without it they reach only what the instance's network does: the
// cluster's other servers and pods, the addresses of the kind network
// that the instance's VMs and migration sources are on (all but its
// gateway, this machine), and Google's services as this machine serves
// them (its published ports: the model gateway, the search and
// BigQuery relays); DNS still answers. Everything else, this machine's
// other ports among it, stands for the internet and is not reached: the
// Engine (Egress) drops the connection, so the client waits for its
// connect timeout (PostgreSQL 17+'s dblink and postgres_fdw connect
// asynchronously and ignore connect_timeout: they wait out TCP's SYN
// retries, about two minutes, or a statement_timeout). Turning outbound public IP on or off is an update
// operation that changes the running servers at once, with no restart.
//
// UNVERIFIED (2026-12-07; connect-public-ip and connection-overview say
// nothing more):
//   - how an outbound connection without outbound public IP fails on
//     Google: no message is documented; with no route out, the client's
//     connect hangs until it times out, as here;
//   - that a connection made before outbound public IP is turned off goes
//     on (none is said to be cut);
//   - the source address a destination sees. On Google it is one of
//     outbound_public_ip_addresses; here those are documentation addresses
//     (192.0.2.0/24, publicip.go) that nothing on this machine can send
//     from, and a destination sees this machine's address for the kind
//     node's (the node's on Linux, the host loopback through Docker
//     Desktop on macOS);
//   - a Private Service Connect interface's egress into its network
//     attachment's network is not built (docs/gaps.md).

import alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"

// outboundOn is whether in's servers' own connections may leave for any
// address: it has outbound public IP, which only a primary or a
// secondary instance has (checkNetworkConfig).
func outboundOn(in *alloydbpb.Instance) bool {
	return in.GetNetworkConfig().GetEnableOutboundPublicIp() && in.GetInstanceType() != alloydbpb.Instance_READ_POOL
}

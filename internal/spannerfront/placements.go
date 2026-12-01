package spannerfront

import (
	"context"
	"slices"

	"cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Geo-partitioning's placements (#2346), as Google documents them
// (<https://docs.cloud.google.com/spanner/docs/create-manage-data-placements>
// and <https://docs.cloud.google.com/spanner/docs/geo-partitioning>, re-read
// 2026-11-30). CloudBurrow's emulator patch 0005 parses CREATE PLACEMENT in
// both dialects, keeps placements and their placement keys, refuses a row
// whose placement key names no placement (nor default) and a DROP PLACEMENT
// while a row is in the placement. The emulator knows nothing of editions or
// instance partitions, which the front serves, so the front checks a CREATE
// PLACEMENT against them before the emulator runs it:
//   - "This feature is available with the Spanner Enterprise Plus edition."
//     A lower edition is refused as the other edition gates are
//     (editions.go).
//   - The placement's instance_partition must be one of the instance's
//     partitions ("After you create your Spanner instance partitions and
//     databases ..., create your placement"): a missing one is refused with
//     GetInstancePartition's NOT_FOUND. UNVERIFIED (re-read 2026-11-30): Google
//     documents the order, not the refusal's code or message.
//   - default_leader: "You can set the default leader region of a placement
//     if its location is in a multi-region", and "The new leader region must
//     be one of the two read-write regions within the multi-region placement
//     location". A partition in a configuration the front describes (Google's
//     managed and custom configurations) is checked against its leader
//     options; the emulator's own emulator-config names no regions and is
//     not checked. UNVERIFIED (re-read 2026-11-30): the refusals' code and message.

// checkPlacementDDL refuses a CREATE PLACEMENT of stmts that instance's
// edition, partitions or their configurations don't allow.
func (s *Instances) checkPlacementDDL(ctx context.Context, method, instance string, stmts []string) error {
	var created []placement
	for _, st := range stmts {
		created = append(created, placementsFromDDL([]string{st})...)
	}
	for _, p := range created {
		if p.isDefault {
			continue
		}
		if ed := s.edition(instance); editionRank(ed) < editionRank(instancepb.Instance_ENTERPRISE_PLUS) {
			return featureNeeds(method, "geo-partitioning (CREATE PLACEMENT)", instancepb.Instance_ENTERPRISE_PLUS, ed)
		}
		var partition, leader string
		for _, o := range p.options {
			switch o[0] {
			case "instance_partition":
				partition = o[1]
			case "default_leader":
				leader = o[1]
			}
		}
		if partition == "" {
			continue // the emulator refuses a placement with no partition
		}
		part, err := s.GetInstancePartition(ctx, &instancepb.GetInstancePartitionRequest{Name: instance + "/instancePartitions/" + partition})
		if err != nil {
			return err
		}
		if leader == "" {
			continue
		}
		cfg, err := s.GetInstanceConfig(ctx, &instancepb.GetInstanceConfigRequest{Name: part.GetConfig()})
		if err != nil {
			continue
		}
		switch cfg.GetQuorumType() {
		case instancepb.InstanceConfig_MULTI_REGION:
			if !slices.Contains(cfg.GetLeaderOptions(), leader) {
				return status.Errorf(codes.InvalidArgument,
					"%s: the default_leader %q of placement %s must be one of the read-write regions of instance partition %s's configuration %s: %v.",
					method, leader, p.name, partition, part.GetConfig(), cfg.GetLeaderOptions())
			}
		case instancepb.InstanceConfig_REGION, instancepb.InstanceConfig_DUAL_REGION:
			return status.Errorf(codes.InvalidArgument,
				"%s: placement %s can have a default_leader only if instance partition %s is in a multi-region configuration; %s is not.",
				method, p.name, partition, part.GetConfig())
		}
	}
	return nil
}

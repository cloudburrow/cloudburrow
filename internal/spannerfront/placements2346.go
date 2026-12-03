package spannerfront

import (
	"context"
	"regexp"
	"slices"
	"strings"

	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Geo-partitioning's limits (#2346, round 2), as Google's Geo-partitioning
// overview lists them under "Limitations"
// (<https://docs.cloud.google.com/spanner/docs/geo-partitioning>, re-read
// 2026-12-02) and its quotas page under "Geo-partitioning limits"
// (<https://docs.cloud.google.com/spanner/docs/quotas>, re-read 2026-12-02).
// The emulator knows nothing of them; the front checks each before the
// emulator is called:
//   - "Your default instance partition must be a multi-region
//     configuration", "Your additional instance partition must be a
//     multi-region configuration", "You can't create an instance partition
//     using a dual-region configuration";
//   - "For each instance partition, the compute capacity must be at least
//     one node (1000 processing units)" (CreateInstancePartition and
//     UpdateInstancePartition);
//   - "For a given instance, you can't create more than one instance
//     partition that uses the same base instance configuration";
//   - "You can't create instance partitions in free trial instances or
//     granular-sized instances smaller than one node";
//   - 20 partitions an instance and 50 placements a database;
//   - an instance partition "can't be deleted while it is used by any
//     placement" (Create and manage instance partitions);
//   - "You can't create incremental backups or copy the backup" of a
//     database with placements;
//   - "You can't use named schemas";
//   - "You can't alter a placement": the emulator's GoogleSQL parser
//     accepts ALTER PLACEMENT ... SET OPTIONS, which Google's DDL reference
//     doesn't have, so the front refuses it.
//
// The emulator's own emulator-config names no regions, so a partition or an
// instance in it is not checked against the configuration rules (as
// default_leader isn't, placements.go). UNVERIFIED (re-read 2026-12-02):
// Google documents the rules, not the codes or messages of their refusals;
// a configuration rule is refused INVALID_ARGUMENT, a limit or a resource
// in use FAILED_PRECONDITION; whether the 20 partitions count the default
// one (here they don't: the 20 are those ListInstancePartitions lists).
//
// The placement option read_lease_regions ("[, read_lease_regions =
// {'read_lease_region_name[, ... ]' | null } ]", both dialects' DDL
// references) is refused by the emulator's parsers ("Option:
// read_lease_regions is unknown."), so the front takes it out of a CREATE
// PLACEMENT before the emulator runs it, keeps it, and prints it back in
// GetDatabaseDdl. Each region must be one of the placement's partition's
// configuration's read-write or read-only replica regions. UNVERIFIED
// (re-read 2026-12-02): that check's code and message, how Google prints
// the option, and whether PLACEMENT_OPTIONS lists it (Google's information
// schema page names only instance_partition and default_leader as
// OPTION_NAME values, so it is not listed).

const (
	maxPlacementsPerDatabase = 50
	maxPartitionsPerInstance = 20
	minPartitionUnits        = 1000
)

var (
	alterPlacementRe = regexp.MustCompile(`(?is)^\s*ALTER\s+PLACEMENT\b`)
	dropPlacementRe  = regexp.MustCompile("(?is)^\\s*DROP\\s+PLACEMENT\\s+(?:IF\\s+EXISTS\\s+)?[`\"]?(\\w+)")
	createSchemaRe   = regexp.MustCompile(`(?is)^\s*CREATE\s+SCHEMA\b`)
	createTableRe    = regexp.MustCompile("(?is)^\\s*CREATE\\s+TABLE\\s+(?:IF\\s+NOT\\s+EXISTS\\s+)?([`\"\\w.]+)\\s*\\(")
	placementKeyRe   = regexp.MustCompile(`(?is)\bPLACEMENT\s+KEY\b`)
)

// checkPlacementRules refuses statements, run on database (whose DDL is
// existing; nil for a database being created), that geo-partitioning's
// limits don't allow.
func (s *Instances) checkPlacementRules(method, database string, existing, stmts []string) error {
	count := len(placementsFromDDL(existing))
	if count > 0 {
		count-- // the default placement
	}
	hasSchema, hasPlacementTable := false, false
	for _, st := range existing {
		hasSchema = hasSchema || createSchemaRe.MatchString(st)
		hasPlacementTable = hasPlacementTable || (createTableRe.MatchString(st) && placementKeyRe.MatchString(st))
	}
	hasPlacement := count > 0
	for _, st := range stmts {
		switch {
		case alterPlacementRe.MatchString(st):
			return status.Errorf(codes.InvalidArgument, "%s: you can't alter a placement. Create a new placement, move the data to it with partitioned DML, and drop the original placement.", method)
		case createPlacement.MatchString(st):
			count++
			hasPlacement = true
			if count > maxPlacementsPerDatabase {
				return status.Errorf(codes.FailedPrecondition, "%s: database %s can't have more than %d placements.", method, database, maxPlacementsPerDatabase)
			}
		case dropPlacementRe.MatchString(st):
			count--
		case createSchemaRe.MatchString(st):
			hasSchema = true
		case createTableRe.MatchString(st) && placementKeyRe.MatchString(st):
			hasPlacementTable = true
			if strings.Contains(strings.Trim(createTableRe.FindStringSubmatch(st)[1], "`\""), ".") {
				return status.Errorf(codes.InvalidArgument, "%s: a placement table can't be in a named schema: geo-partitioning doesn't support named schemas.", method)
			}
		}
		if hasSchema && (hasPlacement || hasPlacementTable) {
			return status.Errorf(codes.FailedPrecondition, "%s: a database with placements can't use named schemas.", method)
		}
	}
	return nil
}

// --- read_lease_regions ---------------------------------------------------

// splitLease is st, a CREATE PLACEMENT, without its read_lease_regions
// option; value is the option's value ("" for NULL), and had whether st
// set it.
func splitLease(st string) (rest, value string, had bool) {
	m := createPlacement.FindStringSubmatchIndex(st)
	if m == nil || m[6] < 0 {
		return st, "", false
	}
	body := st[m[6]:m[7]]
	var others []string
	for _, o := range placementOption.FindAllStringSubmatchIndex(body, -1) {
		if strings.EqualFold(body[o[2]:o[3]], "read_lease_regions") {
			had = true
			if o[4] >= 0 {
				value = body[o[4]:o[5]]
			} else if o[6] >= 0 {
				value = body[o[6]:o[7]]
			}
			continue
		}
		others = append(others, body[o[0]:o[1]])
	}
	if !had {
		return st, "", false
	}
	return st[:m[6]] + strings.Join(others, ", ") + st[m[7]:], strings.TrimSpace(value), true
}

// leaseRegions are value's regions.
func leaseRegions(value string) []string {
	var out []string
	for _, r := range strings.Split(value, ",") {
		if r = strings.TrimSpace(r); r != "" {
			out = append(out, r)
		}
	}
	return out
}

// takeLeases is stmts with read_lease_regions taken out of each CREATE
// PLACEMENT, and the values taken, by placement name in lower case.
func takeLeases(stmts []string) ([]string, map[string]string) {
	var out []string
	var leases map[string]string
	for i, st := range stmts {
		rest, v, had := splitLease(st)
		if !had {
			continue
		}
		if out == nil {
			out = slices.Clone(stmts)
		}
		out[i] = rest
		if leases == nil {
			leases = map[string]string{}
		}
		leases[strings.ToLower(createPlacement.FindStringSubmatch(st)[2])] = v
	}
	if out == nil {
		return stmts, nil
	}
	return out, leases
}

// checkLeases checks each read_lease_regions of stmts, on instance,
// against its placement's partition's configuration.
func (s *Instances) checkLeases(ctx context.Context, method, instance string, stmts []string) error {
	for _, st := range stmts {
		_, v, had := splitLease(st)
		if !had || v == "" {
			continue
		}
		ps := placementsFromDDL([]string{st})
		if len(ps) < 2 {
			continue
		}
		p := ps[1]
		var partition string
		for _, o := range p.options {
			if o[0] == "instance_partition" {
				partition = o[1]
			}
		}
		regions := leaseRegions(v)
		if len(regions) == 0 {
			return status.Errorf(codes.InvalidArgument, "%s: read_lease_regions of placement %s names no region: set it to NULL for none.", method, p.name)
		}
		if partition == "" {
			continue
		}
		part, err := s.GetInstancePartition(ctx, &instancepb.GetInstancePartitionRequest{Name: instance + "/instancePartitions/" + partition})
		if err != nil {
			continue // checkPlacementDDL refuses it
		}
		cfg, err := s.GetInstanceConfig(ctx, &instancepb.GetInstanceConfigRequest{Name: part.GetConfig()})
		if err != nil || isEmulatorConfig(part.GetConfig()) {
			continue
		}
		var have []string
		for _, r := range cfg.GetReplicas() {
			if r.GetType() != instancepb.ReplicaInfo_WITNESS && !slices.Contains(have, r.GetLocation()) {
				have = append(have, r.GetLocation())
			}
		}
		for _, r := range regions {
			if !slices.Contains(have, r) {
				return status.Errorf(codes.InvalidArgument, "%s: read_lease_regions %q of placement %s must name read-write or read-only replica regions of instance partition %s's configuration %s: %v.",
					method, r, p.name, partition, part.GetConfig(), have)
			}
		}
	}
	return nil
}

// keepLeases records leases, taken from statements run on database, for
// the placements its DDL now has, and forgets those of its dropped
// placements.
func (s *Instances) keepLeases(ctx context.Context, database string, leases map[string]string, stmts []string) {
	var dropped []string
	for _, st := range stmts {
		if m := dropPlacementRe.FindStringSubmatch(st); m != nil {
			dropped = append(dropped, strings.ToLower(m[1]))
		}
	}
	if len(leases) == 0 && len(dropped) == 0 {
		return
	}
	ddl, err := s.emuDB.GetDatabaseDdl(ctx, &databasepb.GetDatabaseDdlRequest{Database: database})
	if err != nil {
		return
	}
	have := map[string]bool{}
	for _, p := range placementsFromDDL(ddl.GetStatements()) {
		have[strings.ToLower(p.name)] = true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.leases == nil {
		s.leases = map[string]map[string]string{}
	}
	for _, name := range dropped {
		if !have[name] {
			delete(s.leases[database], name)
		}
	}
	for name, v := range leases {
		if !have[name] || v == "" {
			continue
		}
		if s.leases[database] == nil {
			s.leases[database] = map[string]string{}
		}
		s.leases[database][name] = v
	}
	if len(s.leases[database]) == 0 {
		delete(s.leases, database)
	}
}

// withLeases is GetDatabaseDdl's statements of database with each kept
// read_lease_regions printed back in its CREATE PLACEMENT.
func (s *Instances) withLeases(database string, pg bool, stmts []string) []string {
	s.mu.Lock()
	leases := s.leases[database]
	s.mu.Unlock()
	if len(leases) == 0 {
		return stmts
	}
	out := slices.Clone(stmts)
	for i, st := range out {
		m := createPlacement.FindStringSubmatch(st)
		if m == nil {
			continue
		}
		v, ok := leases[strings.ToLower(m[2])]
		end := strings.LastIndex(st, ")")
		if !ok || end < 0 {
			continue
		}
		lit := `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(v) + `"`
		if pg || !strings.Contains(st, `"`) {
			lit = sqlString(v, pg)
		}
		head := strings.TrimRight(st[:end], " ")
		out[i] = head + ", read_lease_regions = " + lit + st[len(head):]
	}
	return out
}

// dropLeasesLocked forgets the leases of name, a database or an instance,
// and of everything under it. s.mu is held.
func (s *Instances) dropLeasesLocked(name string) {
	for db := range s.leases {
		if db == name || strings.HasPrefix(db, name+"/") {
			delete(s.leases, db)
		}
	}
}

// --- instance partitions --------------------------------------------------

func isEmulatorConfig(name string) bool {
	return strings.HasSuffix(name, "/instanceConfigs/"+emulatorConfig)
}

// baseConfig is a configuration's base: a custom configuration's
// base_config, a Google-managed one itself.
func baseConfig(c *instancepb.InstanceConfig) string {
	if b := c.GetBaseConfig(); b != "" {
		return b
	}
	return c.GetName()
}

// checkPartitionConfig refuses config, the configuration of instance's
// default partition (what says which), unless it is multi-region.
func (s *Instances) checkPartitionConfig(ctx context.Context, method, what, config string) (*instancepb.InstanceConfig, error) {
	if config == "" || isEmulatorConfig(config) {
		return nil, nil
	}
	cfg, err := s.GetInstanceConfig(ctx, &instancepb.GetInstanceConfigRequest{Name: config})
	if err != nil {
		return nil, err
	}
	switch cfg.GetQuorumType() {
	case instancepb.InstanceConfig_DUAL_REGION:
		return nil, status.Errorf(codes.InvalidArgument, "%s: you can't create an instance partition using a dual-region configuration: %s's configuration %s is dual-region.", method, what, config)
	case instancepb.InstanceConfig_MULTI_REGION:
		return cfg, nil
	}
	return nil, status.Errorf(codes.InvalidArgument, "%s: %s must be in a multi-region configuration; %s is not.", method, what, config)
}

// partitionUnits is a partition's compute capacity in processing units, 0
// for an autoscaled one.
func partitionUnits(p *instancepb.InstancePartition) int32 {
	switch c := p.GetComputeCapacity().(type) {
	case *instancepb.InstancePartition_NodeCount:
		return c.NodeCount * 1000
	case *instancepb.InstancePartition_ProcessingUnits:
		return c.ProcessingUnits
	}
	return 0
}

// checkNewPartition refuses a partition req would create that
// geo-partitioning's limits don't allow.
func (s *Instances) checkNewPartition(ctx context.Context, req *instancepb.CreateInstancePartitionRequest) error {
	const method = "CreateInstancePartition"
	in := req.GetInstancePartition()
	inst, err := s.GetInstance(ctx, &instancepb.GetInstanceRequest{Name: req.GetParent()})
	if err != nil {
		return err
	}
	if inst.GetInstanceType() == instancepb.Instance_FREE_INSTANCE {
		return status.Errorf(codes.FailedPrecondition, "%s: you can't create instance partitions in free trial instances; %s is one.", method, req.GetParent())
	}
	if pu := inst.GetProcessingUnits(); pu > 0 && pu < minPartitionUnits {
		return status.Errorf(codes.FailedPrecondition, "%s: you can't create instance partitions in instances smaller than one node (1000 processing units); %s has %d.", method, req.GetParent(), pu)
	}
	if _, err := s.checkPartitionConfig(ctx, method, "the instance's default instance partition", inst.GetConfig()); err != nil {
		return err
	}
	cfg, err := s.checkPartitionConfig(ctx, method, "instance partition "+req.GetInstancePartitionId(), in.GetConfig())
	if err != nil {
		return err
	}
	// "You can't enable asymmetric read-only autoscaling on non-default
	// instance partitions" (round 3; UpdateInstancePartition refuses it too,
	// configs.go).
	if len(in.GetAutoscalingConfig().GetAsymmetricAutoscalingOptions()) > 0 {
		return status.Errorf(codes.InvalidArgument, "Invalid %s request: asymmetric autoscaling can't be enabled on instance partitions.", method)
	}
	if in.GetAutoscalingConfig() == nil {
		if pu := partitionUnits(in); pu < minPartitionUnits || pu%1000 != 0 {
			return status.Errorf(codes.InvalidArgument, "Invalid %s request: an instance partition's compute capacity must be at least one node (1000 processing units), in multiples of 1000; got %d processing units.", method, pu)
		}
	} else if n := in.GetAutoscalingConfig().GetAutoscalingLimits().GetMinNodes(); n == 0 && in.GetAutoscalingConfig().GetAutoscalingLimits().GetMinProcessingUnits() < minPartitionUnits {
		return status.Errorf(codes.InvalidArgument, "Invalid %s request: an instance partition's autoscaling minimum must be at least one node (1000 processing units).", method)
	}
	var parts []*instancepb.InstancePartition
	token := ""
	for {
		resp, err := s.ListInstancePartitions(ctx, &instancepb.ListInstancePartitionsRequest{Parent: req.GetParent(), PageToken: token})
		if err != nil {
			return err
		}
		parts = append(parts, resp.GetInstancePartitions()...)
		if token = resp.GetNextPageToken(); token == "" {
			break
		}
	}
	if len(parts) >= maxPartitionsPerInstance {
		return status.Errorf(codes.FailedPrecondition, "%s: instance %s already has %d instance partitions, the most an instance can have.", method, req.GetParent(), maxPartitionsPerInstance)
	}
	if cfg == nil {
		return nil
	}
	for _, p := range parts {
		if isEmulatorConfig(p.GetConfig()) {
			continue
		}
		pc, err := s.GetInstanceConfig(ctx, &instancepb.GetInstanceConfigRequest{Name: p.GetConfig()})
		if err == nil && baseConfig(pc) == baseConfig(cfg) {
			return status.Errorf(codes.FailedPrecondition, "%s: instance %s already has instance partition %s in base configuration %s: an instance can't have two partitions with the same base instance configuration.",
				method, req.GetParent(), p.GetName()[strings.LastIndex(p.GetName(), "/")+1:], baseConfig(cfg))
		}
	}
	return nil
}

// partitionInUse is the first placement, as database/placement, that
// uses partition (projects/p/instances/i/instancePartitions/x), "" if none.
func (s *Instances) partitionInUse(ctx context.Context, partition string) (string, error) {
	i := strings.Index(partition, "/instancePartitions/")
	if i < 0 {
		return "", nil
	}
	instance, id := partition[:i], partition[i+len("/instancePartitions/"):]
	token := ""
	for {
		resp, err := s.emuDB.ListDatabases(ctx, &databasepb.ListDatabasesRequest{Parent: instance, PageToken: token})
		if err != nil {
			return "", err
		}
		for _, db := range resp.GetDatabases() {
			ddl, err := s.emuDB.GetDatabaseDdl(ctx, &databasepb.GetDatabaseDdlRequest{Database: db.GetName()})
			if err != nil {
				continue
			}
			for _, p := range placementsFromDDL(ddl.GetStatements()) {
				for _, o := range p.options {
					if o[0] == "instance_partition" && o[1] == id {
						return db.GetName()[strings.LastIndex(db.GetName(), "/")+1:] + "/" + p.name, nil
					}
				}
			}
		}
		if token = resp.GetNextPageToken(); token == "" {
			return "", nil
		}
	}
}

// --- backups --------------------------------------------------------------

// hasPlacements reports whether database has a placement.
func (s *Instances) hasPlacements(ctx context.Context, database string) bool {
	ddl, err := s.emuDB.GetDatabaseDdl(ctx, &databasepb.GetDatabaseDdlRequest{Database: database})
	return err == nil && len(placementsFromDDL(ddl.GetStatements())) > 0
}

// geoPartitionedBackup refuses method (incremental backups, a backup's
// copy) for a database with placements.
func geoPartitionedBackup(method, what, database string) error {
	return status.Errorf(codes.FailedPrecondition, "%s: %s isn't supported for a geo-partitioned database; %s has placements.", method, what, database)
}

// placementRelevant reports whether stmts hold a statement
// checkPlacementRules or checkLeases looks at.
func placementRelevant(stmts []string) bool {
	for _, st := range stmts {
		if alterPlacementRe.MatchString(st) || createPlacement.MatchString(st) || createSchemaRe.MatchString(st) ||
			(createTableRe.MatchString(st) && placementKeyRe.MatchString(st)) {
			return true
		}
	}
	return false
}

func hasDropPlacement(stmts []string) bool {
	for _, st := range stmts {
		if dropPlacementRe.MatchString(st) {
			return true
		}
	}
	return false
}

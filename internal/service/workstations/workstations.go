package workstations

import (
	"context"
	"errors"
	"strings"
	"time"

	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	pb "cloud.google.com/go/workstations/apiv1/workstationspb"
	"google.golang.org/grpc/codes"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

const (
	// defaultTokenTTL and maxTokenTTL are generateAccessToken's: "If
	// unspecified, the default is 1 hour", and "at most 24 hours".
	defaultTokenTTL = time.Hour
	maxTokenTTL     = 24 * time.Hour
	// sweepEvery is how often the timeouts are checked.
	sweepEvery = 15 * time.Second
)

var (
	wsMutable   = []string{"display_name", "annotations", "labels", "env", "persistent_directories"}
	wsImmutable = map[string]bool{"name": true, "uid": true, "create_time": true, "source_workstation": true, "kms_key": true,
		"host": true, "state": true}
)

// wsLocked is the workstation named name; the caller holds mu.
func (s *Server) wsLocked(name string) (*pb.Workstation, error) {
	if !wsRE.MatchString(name) {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}/locations/{location}/workstationClusters/{workstation_cluster}/workstationConfigs/{workstation_config}/workstations/{workstation}", name)
	}
	w, ok := s.workstations[name]
	if !ok {
		return nil, apierror.NotFound("Resource '%s' was not found", name)
	}
	return w, nil
}

func clusterOf(name string) string {
	return name[:strings.Index(name, "/workstationConfigs/")]
}

func configOf(name string) string {
	return name[:strings.Index(name, "/workstations/")]
}

// hostOf is a workstation's host: WORKSTATION.cluster-HASH.cloudworkstations.localhost:PORT,
// as Google's is WORKSTATION.cluster-HASH.cloudworkstations.dev; "" while
// the gateway is not serving. The caller holds mu.
func (s *Server) hostOf(name string) string {
	if s.opts.Gateway == nil {
		return ""
	}
	g := s.opts.Gateway()
	c := s.clusters[clusterOf(name)]
	if g == "" || c == nil {
		return ""
	}
	return name[strings.LastIndex(name, "/")+1:] + "." + clusterLabel(c) + "." + g
}

// out is the workstation as the API answers it; the caller holds mu.
func (s *Server) out(w *pb.Workstation) *pb.Workstation {
	o := clone(w)
	o.Host = s.hostOf(w.GetName())
	return o
}

func (s *Server) fillWorkstation(w *pb.Workstation) {
	w.Etag = ""
	w.Etag = etagOf(w)
}

func (s *Server) CreateWorkstation(_ context.Context, req *pb.CreateWorkstationRequest) (*longrunningpb.Operation, error) {
	m := configRE.FindStringSubmatch(req.GetParent())
	if m == nil {
		return nil, apierror.InvalidArgument("parent %q must be projects/{project}/locations/{location}/workstationClusters/{workstation_cluster}/workstationConfigs/{workstation_config}", req.GetParent())
	}
	if err := checkID("workstation_id", req.GetWorkstationId()); err != nil {
		return nil, err
	}
	in := req.GetWorkstation()
	if in == nil {
		return nil, apierror.InvalidArgument("workstation is required")
	}
	if in.GetSourceWorkstation() != "" {
		return nil, apierror.Unimplemented("workstation.source_workstation (cloning a workstation's persistent directories) is not implemented in CloudBurrow yet")
	}
	name := req.GetParent() + "/workstations/" + req.GetWorkstationId()
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg, err := s.configLocked(req.GetParent())
	if err != nil {
		return nil, err
	}
	if _, ok := s.workstations[name]; ok {
		return nil, apierror.AlreadyExists("Resource '%s' already exists", name)
	}
	// max_usable_workstations is enforced on the caller's workstations;
	// CloudBurrow has one user, whose workstations are every one in the
	// configuration, as the reference says the limit is "Only enforced on
	// CreateWorkstation API calls on the user issuing the API request". The
	// error's wording is UNVERIFIED (re-read 2026-12-23:
	// https://docs.cloud.google.com/workstations/docs/reference/rest/v1/projects.locations.workstationClusters.workstationConfigs).
	if max := cfg.GetMaxUsableWorkstations(); max > 0 && int32(len(sortedKeys(s.workstations, req.GetParent()+"/workstations/"))) >= max {
		return nil, failedPrecondition("You have reached the maximum number of usable workstations (%d) for workstation configuration %s", max, req.GetParent())
	}
	w := &pb.Workstation{Name: name, Uid: newUUID(), DisplayName: in.GetDisplayName(), Annotations: in.GetAnnotations(),
		Labels: in.GetLabels(), Env: in.GetEnv(), State: pb.Workstation_STATE_STOPPED, KmsKey: cfg.GetEncryptionKey().GetKmsKey()}
	now := ts(s.now())
	w.CreateTime, w.UpdateTime = now, now
	for _, d := range cfg.GetPersistentDirectories() {
		size := d.GetGcePd().GetSizeGb()
		if size == 0 {
			size = d.GetGceHd().GetSizeGb()
		}
		w.PersistentDirectories = append(w.PersistentDirectories, &pb.Workstation_WorkstationPersistentDirectory{MountPath: d.GetMountPath(), SizeGb: size})
	}
	s.fillWorkstation(w)
	if req.GetValidateOnly() {
		return s.previewOp(m[1], m[2], "create", name, s.out(w)), nil
	}
	s.workstations[name] = w
	return s.doneOp(m[1], m[2], "create", name, s.out(w))
}

func (s *Server) GetWorkstation(_ context.Context, req *pb.GetWorkstationRequest) (*pb.Workstation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w, err := s.wsLocked(req.GetName())
	if err != nil {
		return nil, err
	}
	return s.out(w), nil
}

// workstationsUnder are the workstations of parent, a configuration or,
// with "-", every configuration of a cluster; the caller holds mu.
func (s *Server) workstationsUnder(parent string) ([]*pb.Workstation, error) {
	prefix := parent + "/workstations/"
	if m := wildWS.FindStringSubmatch(parent); m != nil {
		prefix = strings.TrimSuffix(parent, "-")
	} else if _, err := s.configLocked(parent); err != nil {
		if apierror.From(err).Code == codes.InvalidArgument {
			return nil, apierror.InvalidArgument("parent %q must be projects/{project}/locations/{location}/workstationClusters/{workstation_cluster}/workstationConfigs/{workstation_config}", parent)
		}
		return nil, err
	}
	var all []*pb.Workstation
	for _, k := range sortedKeys(s.workstations, prefix) {
		all = append(all, s.out(s.workstations[k]))
	}
	return all, nil
}

func (s *Server) ListWorkstations(_ context.Context, req *pb.ListWorkstationsRequest) (*pb.ListWorkstationsResponse, error) {
	s.mu.Lock()
	all, err := s.workstationsUnder(req.GetParent())
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	out, next, err := listPage("ws-workstations:"+req.GetParent(), req.GetFilter(), all, req.GetPageToken(), req.GetPageSize())
	if err != nil {
		return nil, err
	}
	return &pb.ListWorkstationsResponse{Workstations: out, NextPageToken: next}, nil
}

// ListUsableWorkstations lists the workstations the caller may use: IAM
// enforcement (cmd/cloudburrow) filters them by workstations.workstations.use;
// without it every one is usable.
func (s *Server) ListUsableWorkstations(_ context.Context, req *pb.ListUsableWorkstationsRequest) (*pb.ListUsableWorkstationsResponse, error) {
	s.mu.Lock()
	all, err := s.workstationsUnder(req.GetParent())
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	out, next, err := listPage("ws-usable:"+req.GetParent(), "", all, req.GetPageToken(), req.GetPageSize())
	if err != nil {
		return nil, err
	}
	return &pb.ListUsableWorkstationsResponse{Workstations: out, NextPageToken: next}, nil
}

func (s *Server) UpdateWorkstation(ctx context.Context, req *pb.UpdateWorkstationRequest) (*longrunningpb.Operation, error) {
	in := req.GetWorkstation()
	if in == nil {
		return nil, apierror.InvalidArgument("workstation is required")
	}
	m := wsRE.FindStringSubmatch(in.GetName())
	if m == nil {
		return nil, apierror.InvalidArgument("workstation.name %q must be projects/{project}/locations/{location}/workstationClusters/{workstation_cluster}/workstationConfigs/{workstation_config}/workstations/{workstation}", in.GetName())
	}
	s.mu.Lock()
	_, ok := s.workstations[in.GetName()]
	s.mu.Unlock()
	if !ok && req.GetAllowMissing() {
		return s.CreateWorkstation(ctx, &pb.CreateWorkstationRequest{Parent: configOf(in.GetName()), WorkstationId: m[5],
			Workstation: in, ValidateOnly: req.GetValidateOnly()})
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, err := s.wsLocked(in.GetName())
	if err != nil {
		return nil, err
	}
	if err := checkEtag(in.GetEtag(), cur.GetEtag()); err != nil {
		return nil, err
	}
	next := clone(cur)
	if err := applyMask(next, in, req.GetUpdateMask().GetPaths(), wsMutable, wsImmutable); err != nil {
		return nil, err
	}
	// A persistent directory grows; its mount path is the configuration's.
	if len(next.GetPersistentDirectories()) != len(cur.GetPersistentDirectories()) {
		return nil, apierror.InvalidArgument("persistent_directories: a workstation's persistent directories are its configuration's; only their size_gb can change")
	}
	for i, d := range next.GetPersistentDirectories() {
		was := cur.GetPersistentDirectories()[i]
		if d.GetMountPath() != was.GetMountPath() {
			return nil, apierror.InvalidArgument("persistent_directories.mount_path cannot change")
		}
		if d.GetSizeGb() < was.GetSizeGb() {
			return nil, apierror.InvalidArgument("persistent_directories.size_gb cannot shrink (%d GB to %d GB)", was.GetSizeGb(), d.GetSizeGb())
		}
	}
	next.UpdateTime = ts(s.now())
	s.fillWorkstation(next)
	if req.GetValidateOnly() {
		return s.previewOp(m[1], m[2], "update", next.Name, s.out(next)), nil
	}
	s.workstations[next.Name] = next
	return s.doneOp(m[1], m[2], "update", next.Name, s.out(next))
}

func (s *Server) DeleteWorkstation(_ context.Context, req *pb.DeleteWorkstationRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	w, err := s.wsLocked(req.GetName())
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	m := wsRE.FindStringSubmatch(req.GetName())
	if err := checkEtag(req.GetEtag(), w.GetEtag()); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if req.GetValidateOnly() {
		defer s.mu.Unlock()
		return s.previewOp(m[1], m[2], "delete", req.GetName(), s.out(w)), nil
	}
	done := s.out(w)
	done.DeleteTime = ts(s.now())
	op := s.startOp(m[1], m[2], "delete", req.GetName())
	out := clone(op)
	s.mu.Unlock()
	s.background(func() {
		err := s.deleteWorkstationNow(context.Background(), req.GetName())
		s.mu.Lock()
		defer s.mu.Unlock()
		s.finishOp(op.Name, done, err)
		_ = s.save()
	})
	return out, nil
}

// deleteWorkstationNow stops a workstation and deletes it, and its
// persistent directory unless that is RETAINed.
func (s *Server) deleteWorkstationNow(ctx context.Context, name string) error {
	s.mu.Lock()
	if c := s.cancels[name]; c != nil {
		c()
	}
	disk := s.disks[name]
	retain := false
	if cfg := s.configs[configOf(name)]; cfg != nil {
		for _, d := range cfg.GetPersistentDirectories() {
			if d.GetGcePd().GetReclaimPolicy() == pb.WorkstationConfig_PersistentDirectory_GceRegionalPersistentDisk_RETAIN ||
				d.GetGceHd().GetReclaimPolicy() == pb.WorkstationConfig_PersistentDirectory_GceHyperdiskBalancedHighAvailability_RETAIN {
				retain = true
			}
		}
	}
	s.mu.Unlock()
	if b := s.opts.Backend; b != nil {
		if err := b.Stop(ctx, key(name)); err != nil {
			return apierror.Wrap(err)
		}
		if disk != "" && !retain {
			if err := b.DeleteDisk(ctx, disk); err != nil {
				return apierror.Wrap(err)
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if disk != "" && retain {
		s.retained = append(s.retained, disk)
	}
	delete(s.workstations, name)
	delete(s.disks, name)
	delete(s.active, name)
	delete(s.cancels, name)
	s.dropPolicies(name)
	for t, a := range s.tokens {
		if a.workstation == name {
			delete(s.tokens, t)
		}
	}
	return s.save()
}

// spec is what the backend runs for w; the caller holds mu.
func (s *Server) spec(w *pb.Workstation, cfg *pb.WorkstationConfig, boost string) (Spec, error) {
	g := cfg.GetHost().GetGceInstance()
	machine := g.GetMachineType()
	accels := g.GetAccelerators()
	if boost != "" {
		found := false
		for _, b := range g.GetBoostConfigs() {
			if b.GetId() == boost {
				machine, accels, found = b.GetMachineType(), b.GetAccelerators(), true
			}
		}
		if !found {
			return Spec{}, apierror.InvalidArgument("boost_config %q is not one of workstation configuration %s's boost configurations", boost, cfg.GetName())
		}
	}
	mt, ok := LookupMachineType(machine)
	if !ok {
		return Spec{}, apierror.InvalidArgument("machine type %q is not supported", machine)
	}
	ct := cfg.GetContainer()
	env := map[string]string{}
	for k, v := range ct.GetEnv() {
		env[k] = v
	}
	for k, v := range w.GetEnv() {
		env[k] = v
	}
	labels := map[string]string{}
	for _, m := range []map[string]string{s.clusters[clusterOf(w.GetName())].GetLabels(), cfg.GetLabels(), w.GetLabels()} {
		for k, v := range m {
			labels[k] = v
		}
	}
	sp := Spec{Key: key(w.GetName()), Name: w.GetName(), Image: ct.GetImage(), Command: ct.GetCommand(), Args: ct.GetArgs(),
		Env: env, WorkingDir: ct.GetWorkingDir(), RunAsUser: ct.GetRunAsUser(), Machine: mt, GPUs: mt.GPUs, Labels: labels}
	for _, a := range accels {
		sp.GPUs += int(a.GetCount())
	}
	for _, d := range cfg.GetPersistentDirectories() {
		sp.MountPath = d.GetMountPath()
		sp.DiskGb = d.GetGcePd().GetSizeGb()
		if sp.DiskGb == 0 {
			sp.DiskGb = d.GetGceHd().GetSizeGb()
		}
		for _, wd := range w.GetPersistentDirectories() {
			if wd.GetMountPath() == sp.MountPath && wd.GetSizeGb() > sp.DiskGb {
				sp.DiskGb = wd.GetSizeGb()
			}
		}
		sp.DiskKey = s.disks[w.GetName()]
		if sp.DiskKey == "" {
			sp.DiskKey = "wsd-" + sp.Key[len("ws-"):]
		}
	}
	for _, d := range cfg.GetEphemeralDirectories() {
		sp.Ephemeral = append(sp.Ephemeral, d.GetMountPath())
	}
	for _, r := range cfg.GetReadinessChecks() {
		sp.Readiness = append(sp.Readiness, Probe{Path: r.GetPath(), Port: r.GetPort()})
	}
	// The workstation's host, as Google's predefined images read it for
	// their preview URLs (PORT-$WEB_HOST).
	if h := s.hostOf(w.GetName()); h != "" {
		if _, set := sp.Env["WEB_HOST"]; !set {
			sp.Env["WEB_HOST"] = h
		}
	}
	return sp, nil
}

func (s *Server) StartWorkstation(_ context.Context, req *pb.StartWorkstationRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w, err := s.wsLocked(req.GetName())
	if err != nil {
		return nil, err
	}
	m := wsRE.FindStringSubmatch(req.GetName())
	if err := checkEtag(req.GetEtag(), w.GetEtag()); err != nil {
		return nil, err
	}
	cfg, err := s.configLocked(configOf(w.GetName()))
	if err != nil {
		return nil, err
	}
	sp, err := s.spec(w, cfg, req.GetBoostConfig())
	if err != nil {
		return nil, err
	}
	switch w.GetState() {
	case pb.Workstation_STATE_RUNNING:
		// Already running: the operation answers it as it is.
		if req.GetValidateOnly() {
			return s.previewOp(m[1], m[2], "start", w.GetName(), s.out(w)), nil
		}
		return s.doneOp(m[1], m[2], "start", w.GetName(), s.out(w))
	case pb.Workstation_STATE_STARTING, pb.Workstation_STATE_STOPPING:
		return nil, failedPrecondition("Workstation %s is %s; wait for it to finish", w.GetName(), w.GetState())
	}
	if s.opts.Backend == nil {
		return nil, failedPrecondition("Workstations cannot run on this CloudBurrow instance: it has no cluster to run them on")
	}
	if req.GetValidateOnly() {
		return s.previewOp(m[1], m[2], "start", w.GetName(), s.out(w)), nil
	}
	w.State, w.Reconciling = pb.Workstation_STATE_STARTING, true
	w.UpdateTime = ts(s.now())
	s.fillWorkstation(w)
	if sp.DiskKey != "" {
		s.disks[w.GetName()] = sp.DiskKey
	}
	op := s.startOp(m[1], m[2], "start", w.GetName())
	out := clone(op)
	if err := s.save(); err != nil {
		return nil, apierror.Wrap(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.cancels[w.GetName()] = cancel
	zone := m[2] + "-a"
	if z := cfg.GetReplicaZones(); len(z) > 0 {
		zone = z[0]
	}
	project, name := m[1], w.GetName()
	s.background(func() {
		defer cancel()
		err := s.opts.Backend.Start(ctx, sp)
		var short *ShortageError
		if errors.As(err, &short) {
			err = stockout(project, zone, short)
		} else if err != nil && ctx.Err() != nil {
			err = &apierror.Error{Code: codes.Aborted, Message: "The start of workstation " + name + " was interrupted: it was stopped or deleted"}
		} else if err != nil {
			err = &apierror.Error{Code: codes.Internal, Message: "Workstation " + name + " failed to start: " + err.Error()}
		}
		if err != nil {
			// Nothing is left running.
			_ = s.opts.Backend.Stop(context.Background(), sp.Key)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.cancels, name)
		cur := s.workstations[name]
		if cur == nil {
			s.finishOp(op.Name, nil, err)
			return
		}
		if err == nil && cur.State != pb.Workstation_STATE_STARTING {
			// Stopped while it started: the stop decides its state.
			s.finishOp(op.Name, nil, &apierror.Error{Code: codes.Aborted, Message: "The start of workstation " + name + " was interrupted: it was stopped"})
			return
		}
		cur.Reconciling = false
		cur.UpdateTime = ts(s.now())
		if err != nil {
			if cur.State == pb.Workstation_STATE_STARTING {
				cur.State = pb.Workstation_STATE_STOPPED
			}
		} else {
			cur.State = pb.Workstation_STATE_RUNNING
			cur.StartTime = ts(s.now())
			cur.RuntimeHost = &pb.Workstation_RuntimeHost{HostType: &pb.Workstation_RuntimeHost_GceInstanceHost_{
				GceInstanceHost: &pb.Workstation_RuntimeHost_GceInstanceHost{Name: sp.Key, Id: stableID(cur.GetUid()), Zone: zone}}}
			s.active[name] = s.now()
		}
		s.fillWorkstation(cur)
		if err != nil {
			s.finishOp(op.Name, nil, err)
		} else {
			s.finishOp(op.Name, s.out(cur), nil)
		}
		_ = s.save()
	})
	return out, nil
}

// stableID is a numeric ID derived from uid, as a Compute Engine
// instance's is a number.
func stableID(uid string) string {
	var n uint64
	for _, c := range uid {
		n = n*131 + uint64(c)
	}
	n &= (1 << 62) - 1
	b := make([]byte, 0, 20)
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	if len(b) == 0 {
		return "0"
	}
	return string(b)
}

func (s *Server) StopWorkstation(_ context.Context, req *pb.StopWorkstationRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w, err := s.wsLocked(req.GetName())
	if err != nil {
		return nil, err
	}
	m := wsRE.FindStringSubmatch(req.GetName())
	if err := checkEtag(req.GetEtag(), w.GetEtag()); err != nil {
		return nil, err
	}
	switch w.GetState() {
	case pb.Workstation_STATE_STOPPED:
		if req.GetValidateOnly() {
			return s.previewOp(m[1], m[2], "stop", w.GetName(), s.out(w)), nil
		}
		return s.doneOp(m[1], m[2], "stop", w.GetName(), s.out(w))
	case pb.Workstation_STATE_STOPPING:
		return nil, failedPrecondition("Workstation %s is already stopping", w.GetName())
	}
	if req.GetValidateOnly() {
		return s.previewOp(m[1], m[2], "stop", w.GetName(), s.out(w)), nil
	}
	op := s.startOp(m[1], m[2], "stop", w.GetName())
	out := clone(op)
	s.stopLocked(w, op.Name)
	return out, nil
}

// stopLocked stops a running or starting workstation in the background,
// finishing op (when not "") once it is STOPPED; the caller holds mu.
func (s *Server) stopLocked(w *pb.Workstation, op string) {
	name := w.GetName()
	if c := s.cancels[name]; c != nil {
		c()
	}
	w.State, w.Reconciling = pb.Workstation_STATE_STOPPING, true
	w.UpdateTime = ts(s.now())
	s.fillWorkstation(w)
	_ = s.save()
	s.background(func() {
		var err error
		if b := s.opts.Backend; b != nil {
			err = b.Stop(context.Background(), key(name))
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		cur := s.workstations[name]
		if cur == nil {
			if op != "" {
				s.finishOp(op, nil, err)
			}
			return
		}
		cur.Reconciling = false
		cur.UpdateTime = ts(s.now())
		if err == nil {
			cur.State = pb.Workstation_STATE_STOPPED
			cur.RuntimeHost = nil
			delete(s.active, name)
		} else {
			cur.State = pb.Workstation_STATE_RUNNING
		}
		s.fillWorkstation(cur)
		if op != "" {
			if err != nil {
				s.finishOp(op, nil, apierror.Wrap(err))
			} else {
				s.finishOp(op, s.out(cur), nil)
			}
		}
		_ = s.save()
	})
}

func (s *Server) GenerateAccessToken(_ context.Context, req *pb.GenerateAccessTokenRequest) (*pb.GenerateAccessTokenResponse, error) {
	if req.GetPort() < 0 || req.GetPort() > 65535 {
		return nil, apierror.InvalidArgument("port must be within the range [1 - 65535]")
	}
	now := s.now()
	expires := now.Add(defaultTokenTTL)
	switch {
	case req.GetExpireTime() != nil:
		if err := req.GetExpireTime().CheckValid(); err != nil {
			return nil, apierror.InvalidArgument("expire_time: %v", err)
		}
		expires = req.GetExpireTime().AsTime()
		if !expires.After(now) {
			return nil, apierror.InvalidArgument("expire_time must be in the future")
		}
		if expires.Sub(now) > maxTokenTTL {
			return nil, apierror.InvalidArgument("expire_time must be at most 24 hours in the future")
		}
	case req.GetTtl() != nil:
		if err := req.GetTtl().CheckValid(); err != nil {
			return nil, apierror.InvalidArgument("ttl: %v", err)
		}
		d := req.GetTtl().AsDuration()
		if d <= 0 || d > maxTokenTTL {
			return nil, apierror.InvalidArgument("ttl must be positive and at most 24 hours")
		}
		expires = now.Add(d)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.wsLocked(req.GetWorkstation()); err != nil {
		return nil, err
	}
	tok := "cbws1." + randomHex(32)
	s.tokens[tok] = accessToken{workstation: req.GetWorkstation(), port: req.GetPort(), expires: expires}
	return &pb.GenerateAccessTokenResponse{AccessToken: tok, ExpireTime: ts(expires)}, nil
}

// ---- timeouts and restarts ----

// Touch records user traffic to a workstation, which its idle timeout
// counts from.
func (s *Server) Touch(name string) {
	s.mu.Lock()
	if w := s.workstations[name]; w != nil && w.GetState() == pb.Workstation_STATE_RUNNING {
		s.active[name] = s.now()
	}
	s.mu.Unlock()
}

// Sweep stops the running workstations whose idle or running timeout has
// passed: idle_timeout counts from the last user traffic, running_timeout
// from the start ("regardless of whether or not the VMs are idle"); 0s
// is never.
func (s *Server) Sweep() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	// Tokens that have expired are forgotten.
	for t, a := range s.tokens {
		if !now.Before(a.expires) {
			delete(s.tokens, t)
		}
	}
	for _, k := range sortedKeys(s.workstations, "") {
		w := s.workstations[k]
		if w.GetState() != pb.Workstation_STATE_RUNNING {
			continue
		}
		cfg := s.configs[configOf(k)]
		if cfg == nil {
			continue
		}
		stop := false
		if d := cfg.GetRunningTimeout().AsDuration(); d > 0 && w.GetStartTime() != nil && !now.Before(w.GetStartTime().AsTime().Add(d)) {
			stop = true
		}
		last, ok := s.active[k]
		if !ok && w.GetStartTime() != nil {
			last = w.GetStartTime().AsTime()
		}
		if d := cfg.GetIdleTimeout().AsDuration(); d > 0 && !last.IsZero() && !now.Before(last.Add(d)) {
			stop = true
		}
		if stop {
			s.stopLocked(w, "")
		}
	}
}

// Run sweeps the timeouts every sweepEvery until Close.
func (s *Server) Run() {
	s.background(func() {
		t := time.NewTicker(sweepEvery)
		defer t.Stop()
		for {
			select {
			case <-s.stopped:
				return
			case <-t.C:
				s.Sweep()
			}
		}
	})
}

// Resume reconciles the workstations with the backend after CloudBurrow
// started again: one whose container still runs stays RUNNING, and any
// other is STOPPED; an operation that was running when CloudBurrow stopped
// ends ABORTED.
func (s *Server) Resume(ctx context.Context) {
	s.mu.Lock()
	var names []string
	for _, k := range sortedKeys(s.workstations, "") {
		if s.workstations[k].GetState() != pb.Workstation_STATE_STOPPED {
			names = append(names, k)
		}
	}
	for _, op := range s.ops {
		if !op.GetDone() {
			s.finishOp(op.GetName(), nil, &apierror.Error{Code: codes.Aborted, Message: "The operation was interrupted: CloudBurrow stopped while it ran"})
		}
	}
	s.mu.Unlock()
	for _, name := range names {
		running := false
		if b := s.opts.Backend; b != nil {
			running, _ = b.Running(ctx, key(name))
		}
		s.mu.Lock()
		if w := s.workstations[name]; w != nil {
			w.Reconciling = false
			if running && w.GetState() == pb.Workstation_STATE_RUNNING {
				s.active[name] = s.now()
			} else {
				w.State, w.RuntimeHost = pb.Workstation_STATE_STOPPED, nil
				if running && s.opts.Backend != nil {
					_ = s.opts.Backend.Stop(ctx, key(name))
				}
			}
			s.fillWorkstation(w)
		}
		s.mu.Unlock()
	}
	s.mu.Lock()
	_ = s.save()
	s.mu.Unlock()
}

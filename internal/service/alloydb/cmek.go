package alloydb

// Customer-managed encryption keys (#2313), as Google documents them
// (docs.cloud.google.com/alloydb/docs/cmek and /use-cmek, re-read
// 2026-11-30):
//
//   - "The key must be in the same location as your AlloyDB cluster", and
//     the AlloyDB service agent,
//     service-PROJECT_NUMBER@gcp-sa-alloydb.iam.gserviceaccount.com, needs
//     roles/cloudkms.cryptoKeyEncrypterDecrypter on it; the key is given at
//     the cluster's creation and cannot be changed;
//   - "Clusters are encrypted by the primary version of the CMEK at the time
//     of cluster creation", and do not re-encrypt themselves after a
//     rotation;
//   - an on-demand backup with an encryption_config is encrypted with its
//     key, one without with Google's default encryption; automated and
//     continuous backups use their policy's key, and without one "AlloyDB
//     uses the cluster encryption configuration"; a backup is encrypted
//     with "the primary version of the Cloud KMS key at the time of backup
//     creation", and "to restore a CMEK-enabled backup, both the key and
//     key version that was used to encrypt the backup must be available";
//     "the restored cluster defaults to using Google-managed encryption,
//     but you can specify a CMEK key";
//   - "If AlloyDB detects that your Cloud KMS key has been disabled or
//     destroyed, AlloyDB begins an operation to make your cluster's data
//     inaccessible"; "Re-enabling the key brings the instances back up";
//     AlloyDB checks the key "about every five minutes".
//
// Here each cluster with a key has a 256-bit data key of its own, kept only
// as Cloud KMS wrapped it (cmek.Seal, under the service agent), and
// encryption_info names the version that wrapped it. Every instance's
// volume is encrypted with a key derived from it (ServerSpec.DataKey: the
// Engine keeps the volume a dm-crypt image, so its bytes on this machine
// are ciphertext), and a backup's dump is sealed file by file with the
// backup's own data key (SealWriter), never written in the clear. The keys
// are checked every Options.KeyCheckEvery: while a cluster's data key
// cannot be unwrapped its instances are stopped and their volumes closed,
// and they start again on their own once it can.

import (
	"context"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"strings"
	"time"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/cmek"
)

// AgentDomain is the AlloyDB service agent's domain.
const AgentDomain = "gcp-sa-alloydb.iam.gserviceaccount.com"

// AgentOf is project's AlloyDB service agent, which uses the keys.
func AgentOf(project string) string { return cmek.ServiceAgent(project, AgentDomain) }

// DefaultKeyCheckEvery is how often the keys are checked unless the
// instance says otherwise (--alloydb-key-check-interval, for tests): as
// Google does, which calls Cloud KMS "about every five minutes" (docs
// re-read 2026-11-30: <https://docs.cloud.google.com/alloydb/docs/cmek>).
// UNVERIFIED (docs re-read 2026-11-30: same page) how soon after a failed
// check Google takes the instances down ("within 30 minutes"); here it is
// at that check.
const DefaultKeyCheckEvery = 5 * time.Minute

// dataKey is a data key sealed with a customer-managed key: the cluster's,
// its continuous backup's, a backup's, or the one a restored cluster's
// primary loads its data with.
type dataKey struct {
	Sealed  cmek.Sealed `json:"sealed"`
	Project string      `json:"project"`
	// AAD is what the key was sealed for (a resource's name).
	AAD string `json:"aad"`
}

// keyDown is a cluster stopped because its key could not be used.
type keyDown struct {
	Message string    `json:"message"`
	Since   time.Time `json:"since"`
	// Instances were READY, and start again with the key.
	Instances []string `json:"instances,omitempty"`
}

// Data keys' names in Server.dataKeys, beside a cluster's and a backup's
// own name.
func continuousKeyName(cluster string) string { return cluster + "#continuous" }
func restoreKeyName(cluster string) string    { return cluster + "#restore" }

// SetKeys gives the server Cloud KMS: without it a cluster or backup with
// a key is refused.
func (s *Server) SetKeys(k *cmek.Keys) { s.keys.Store(k) }

func projectOfName(name string) string {
	parts := strings.SplitN(name, "/", 3)
	if len(parts) < 2 {
		return ""
	}
	return parts[1]
}

// keyError is a key refusal as the API answers it.
func keyError(field string, err error) error {
	if e := cmek.As(err); e != nil {
		// UNVERIFIED wording (re-read 2026-11-30): Google's CMEK pages
		// quote no error (docs.cloud.google.com/alloydb/docs/use-cmek).
		out := apierror.InvalidArgument("%s %s cannot be used: %s", field, e.Key, e.Msg)
		out.Code = e.Code()
		return out
	}
	return err
}

// checkKey checks that key, given in field for a resource in location of
// project, can be used by the project's AlloyDB service agent.
func (s *Server) checkKey(ctx context.Context, project, location, field, key string) error {
	k := s.keys.Load()
	if k == nil {
		return apierror.FailedPrecondition("%s needs Cloud KMS, which this CloudBurrow instance does not serve: start it with kms in --services", field)
	}
	if err := cmek.CheckName(field, key, location); err != nil {
		return keyError(field, err)
	}
	return keyError(field, k.Usable(ctx, project, AgentOf(project), key))
}

// newDataKey makes a data key and seals it with key for aad, after
// checking the key.
func (s *Server) newDataKey(ctx context.Context, project, location, field, key, aad string) (*dataKey, error) {
	if err := s.checkKey(ctx, project, location, field, key); err != nil {
		return nil, err
	}
	dek := make([]byte, 32)
	if _, err := rand.Read(dek); err != nil {
		return nil, err
	}
	sealed, err := s.keys.Load().Seal(ctx, project, AgentOf(project), key, dek, []byte(aad))
	if err != nil {
		return nil, keyError(field, err)
	}
	return &dataKey{Sealed: sealed, Project: project, AAD: aad}, nil
}

// open unwraps dk's data key: Cloud KMS refuses while the version that
// wrapped it is disabled or destroyed, or the agent may not use the key.
func (s *Server) open(ctx context.Context, dk *dataKey) ([]byte, error) {
	if dk == nil {
		return nil, nil
	}
	k := s.keys.Load()
	if k == nil {
		return nil, &cmek.Error{Kind: cmek.NoKMS, Key: dk.Sealed.Key(),
			Msg: "Cloud KMS is not served by this CloudBurrow instance: start it with kms in --services"}
	}
	return k.Open(ctx, dk.Project, AgentOf(dk.Project), dk.Sealed, []byte(dk.AAD))
}

// openNamed unwraps the data key called name, nil when there is none; the
// caller holds mu.
func (s *Server) openNamed(name string) ([]byte, error) {
	dk := s.dataKeys[name]
	if dk == nil {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dek, err := s.open(ctx, dk)
	if err != nil {
		e := cmek.As(err)
		if e == nil {
			return nil, err
		}
		// UNVERIFIED wording (re-read 2026-11-30: docs.cloud.google.com/alloydb/docs/cmek).
		return nil, apierror.FailedPrecondition("The customer-managed encryption key version %s cannot be used, so the data it encrypts is inaccessible: %s",
			dk.Sealed.KeyVersion, e.Msg)
	}
	return dek, nil
}

// encryptionInfo is what a resource whose data key is dk answers.
func encryptionInfo(dk *dataKey) *alloydbpb.EncryptionInfo {
	if dk == nil {
		return &alloydbpb.EncryptionInfo{EncryptionType: alloydbpb.EncryptionInfo_GOOGLE_DEFAULT_ENCRYPTION}
	}
	return &alloydbpb.EncryptionInfo{EncryptionType: alloydbpb.EncryptionInfo_CUSTOMER_MANAGED_ENCRYPTION,
		KmsKeyVersions: []string{dk.Sealed.KeyVersion}}
}

// VolumeKey is server's volume key, derived from its cluster's data key.
func VolumeKey(dek []byte, server string) []byte {
	k, err := hkdf.Key(sha256.New, dek, nil, "cloudburrow alloydb volume "+server, 32)
	if err != nil {
		panic(err) // only for a length hkdf refuses, which 32 is not
	}
	return k
}

// applyKey gives spec its volume key when cluster has a customer-managed
// key; the caller holds mu.
func (s *Server) applyKey(spec *ServerSpec, cluster string) error {
	if s.dataKeys[cluster] == nil {
		return nil
	}
	spec.Encrypted = true
	dek, err := s.openNamed(cluster)
	if err != nil {
		return err
	}
	spec.DataKey = VolumeKey(dek, spec.Server)
	return nil
}

// keyBlocks refuses work on a cluster its key stopped; the caller holds
// mu.
func (s *Server) keyBlocks(cluster string) error {
	if d := s.down[cluster]; d != nil {
		// UNVERIFIED wording (re-read 2026-11-30: docs.cloud.google.com/alloydb/docs/cmek).
		return apierror.FailedPrecondition("cluster %s is STOPPED: its customer-managed encryption key cannot be used (%s); "+
			"its instances start again once the key can be used", cluster, d.Message)
	}
	return nil
}

// sealConfig gives cluster c's data keys: its own, from encryption_config,
// and its continuous backup's, from continuous_backup_config's or else its
// own key; the automated backup policy's key is checked. Called before mu
// is held.
func (s *Server) sealConfig(ctx context.Context, project, location, name string, c *alloydbpb.Cluster) (own, continuous *dataKey, err error) {
	if k := c.GetEncryptionConfig().GetKmsKeyName(); k != "" {
		if own, err = s.newDataKey(ctx, project, location, "cluster.encryption_config.kms_key_name", k, name); err != nil {
			return nil, nil, err
		}
	}
	if continuous, err = s.continuousKey(ctx, project, location, name, c); err != nil {
		return nil, nil, err
	}
	if k := c.GetAutomatedBackupPolicy().GetEncryptionConfig().GetKmsKeyName(); k != "" {
		if err := s.checkKey(ctx, project, location, "cluster.automated_backup_policy.encryption_config.kms_key_name", k); err != nil {
			return nil, nil, err
		}
	}
	return own, continuous, nil
}

// continuousKey is the data key of c's continuous backup: sealed with
// continuous_backup_config's key, or the cluster's.
func (s *Server) continuousKey(ctx context.Context, project, location, name string, c *alloydbpb.Cluster) (*dataKey, error) {
	field, k := "cluster.continuous_backup_config.encryption_config.kms_key_name", c.GetContinuousBackupConfig().GetEncryptionConfig().GetKmsKeyName()
	if k == "" {
		field, k = "cluster.encryption_config.kms_key_name", c.GetEncryptionConfig().GetKmsKeyName()
	}
	if k == "" {
		return nil, nil
	}
	if cb := c.GetContinuousBackupConfig(); cb != nil && cb.Enabled != nil && !cb.GetEnabled() {
		return nil, nil // continuous backup is off: it keeps nothing to encrypt
	}
	return s.newDataKey(ctx, project, location, field, k, continuousKeyName(name))
}

// backupKeyOf is the key a new backup b of cluster c is encrypted with:
// its own encryption_config's; an automated backup's policy's, else the
// cluster's; an on-demand backup without one has Google's default.
func backupKeyOf(b *alloydbpb.Backup, c *alloydbpb.Cluster) string {
	if k := b.GetEncryptionConfig().GetKmsKeyName(); k != "" {
		return k
	}
	if b.GetType() == alloydbpb.Backup_ON_DEMAND {
		return ""
	}
	if k := c.GetAutomatedBackupPolicy().GetEncryptionConfig().GetKmsKeyName(); k != "" && b.GetType() == alloydbpb.Backup_AUTOMATED {
		return k
	}
	return c.GetEncryptionConfig().GetKmsKeyName()
}

// KeyCheckEvery is how often RunKeyChecks checks the keys.
func (s *Server) keyCheckEvery() time.Duration {
	if s.opts.KeyCheckEvery > 0 {
		return s.opts.KeyCheckEvery
	}
	return DefaultKeyCheckEvery
}

// RunKeyChecks checks the clusters' keys until stop is closed.
func (s *Server) RunKeyChecks(stop <-chan struct{}) {
	t := time.NewTicker(s.keyCheckEvery())
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			s.CheckKeys(context.Background())
		}
	}
}

// CheckKeys checks each cluster's key once: a cluster whose data key
// cannot be unwrapped has its instances stopped (their volumes closed) and
// is STOPPED; one stopped so whose key can be used again has them started
// and is READY. A Cloud KMS that does not answer changes nothing.
// UNVERIFIED: the states; Google's pages say only that the instances
// "experience downtime" and come back up (re-read 2026-11-30:
// docs.cloud.google.com/alloydb/docs/cmek).
func (s *Server) CheckKeys(ctx context.Context) {
	if s.keys.Load() == nil {
		return
	}
	s.mu.Lock()
	type job struct {
		cluster string
		dk      *dataKey
	}
	var jobs []job
	for _, name := range sortedKeys(s.clusters, "") {
		if dk := s.dataKeys[name]; dk != nil {
			jobs = append(jobs, job{name, dk})
		}
	}
	s.mu.Unlock()
	for _, j := range jobs {
		_, err := s.open(ctx, j.dk)
		if e := cmek.As(err); err != nil && (e == nil || e.Kind == cmek.Unavailable) {
			continue
		}
		if err != nil {
			s.stopForKey(ctx, j.cluster, cmek.As(err).Msg)
		} else {
			s.startForKey(ctx, j.cluster)
		}
	}
}

// busyStates are an instance's states while an operation works on it.
var busyStates = map[alloydbpb.Instance_State]bool{alloydbpb.Instance_CREATING: true, alloydbpb.Instance_DELETING: true,
	alloydbpb.Instance_MAINTENANCE: true, alloydbpb.Instance_BOOTSTRAPPING: true, alloydbpb.Instance_PROMOTING: true}

// stopForKey stops cluster's instances, which its key no longer lets
// read their data.
func (s *Server) stopForKey(ctx context.Context, cluster, msg string) {
	s.mu.Lock()
	c, ok := s.clusters[cluster]
	if !ok || s.down[cluster] != nil || c.GetState() != alloydbpb.Cluster_READY {
		s.mu.Unlock()
		return
	}
	var servers []string
	d := &keyDown{Message: msg, Since: s.now()}
	for _, k := range sortedKeys(s.instances, cluster+"/instances/") {
		in := s.instances[k]
		if busyStates[in.GetState()] {
			// An operation is at work on it: checked again next time.
			s.mu.Unlock()
			return
		}
		if in.GetState() == alloydbpb.Instance_READY {
			d.Instances = append(d.Instances, k)
		}
	}
	for _, k := range d.Instances {
		// Each node's server of a read pool (nodes.go).
		servers = append(servers, serversOf(s.instances[k])...)
	}
	// The key's loss is recorded first, which refuses work on the cluster;
	// its states say STOPPED once its servers are, their volumes closed.
	s.down[cluster] = d
	if err := s.save(); err != nil {
		s.logf("alloydb: saving the state: %v", err)
	}
	s.mu.Unlock()
	if s.opts.Engine != nil {
		// The read pools first, then the primary.
		for i := len(servers) - 1; i >= 0; i-- {
			if err := s.opts.Engine.Stop(ctx, servers[i]); err != nil {
				s.logf("alloydb: stopping %s for its key: %v", servers[i], err)
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok = s.clusters[cluster]; !ok || s.down[cluster] != d {
		return
	}
	for _, k := range d.Instances {
		if in, ok := s.instances[k]; ok {
			in.State = alloydbpb.Instance_STOPPED
			in.UpdateTime = timestamppb.New(s.now())
		}
	}
	c.State = alloydbpb.Cluster_STOPPED
	c.UpdateTime = timestamppb.New(s.now())
	if err := s.save(); err != nil {
		s.logf("alloydb: saving the state: %v", err)
	}
	s.logf("alloydb: cluster %s's customer-managed key cannot be used (%s): its instances are stopped", cluster, msg)
}

// startForKey starts again the instances of a cluster its key stopped.
func (s *Server) startForKey(ctx context.Context, cluster string) {
	s.mu.Lock()
	d := s.down[cluster]
	c, ok := s.clusters[cluster]
	if d == nil || !ok {
		s.mu.Unlock()
		return
	}
	type job struct {
		name string
		spec ServerSpec
	}
	var jobs []job
	for _, k := range d.Instances {
		in, ok := s.instances[k]
		// READY too: the key was lost while its servers were stopping, and
		// CloudBurrow restarted before they were marked STOPPED.
		if !ok || (in.GetState() != alloydbpb.Instance_STOPPED && in.GetState() != alloydbpb.Instance_READY) ||
			in.GetActivationPolicy() == alloydbpb.Instance_NEVER {
			continue
		}
		specs, err := s.nodeSpecs(in)
		if err != nil {
			s.mu.Unlock()
			s.logf("alloydb: starting %s again with its key: %v", k, err)
			return
		}
		in.State = alloydbpb.Instance_BOOTSTRAPPING
		// Each node's server of a read pool (nodes.go).
		for _, spec := range specs {
			jobs = append(jobs, job{k, spec})
		}
	}
	c.State = alloydbpb.Cluster_BOOTSTRAPPING
	s.mu.Unlock()
	// The primary first: the read pools stream from it.
	var failed error
	for _, j := range jobs {
		if s.opts.Engine == nil {
			break
		}
		if err := s.opts.Engine.Start(ctx, j.spec); err != nil {
			failed = fmt.Errorf("instance %s: %w", j.name, err)
			break
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := timestamppb.New(s.now())
	for _, j := range jobs {
		if in, ok := s.instances[j.name]; ok {
			in.State, in.UpdateTime = alloydbpb.Instance_READY, now
			if failed != nil {
				in.State = alloydbpb.Instance_STOPPED
			}
		}
	}
	if c, ok := s.clusters[cluster]; ok {
		c.UpdateTime = now
		if failed != nil {
			c.State = alloydbpb.Cluster_STOPPED
			s.logf("alloydb: starting cluster %s again with its key: %v", cluster, failed)
		} else {
			c.State = alloydbpb.Cluster_READY
			delete(s.down, cluster)
			s.logf("alloydb: cluster %s's customer-managed key can be used again: its instances are started", cluster)
		}
	}
	if err := s.save(); err != nil {
		s.logf("alloydb: saving the state: %v", err)
	}
}

// forgetKeys drops the data keys of a deleted cluster; the caller holds
// mu.
func (s *Server) forgetKeys(cluster string) {
	delete(s.dataKeys, cluster)
	delete(s.dataKeys, continuousKeyName(cluster))
	delete(s.dataKeys, restoreKeyName(cluster))
	delete(s.down, cluster)
	delete(s.vaultRestores, cluster)
}

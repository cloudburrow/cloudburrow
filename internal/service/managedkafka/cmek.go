package managedkafka

// Customer-managed encryption keys (#2358 round 3), as Google documents
// them (docs.cloud.google.com/managed-service-for-apache-kafka/docs/encryption
// and troubleshooting/troubleshoot-clusters, read 2026-12-02):
//
//   - gcp_config.kms_key is a Cloud KMS CryptoKey of the instance's own
//     Cloud KMS, "located in the same region as the cluster", and
//     immutable ("You can't change the key associated with a cluster");
//   - the project's service agent,
//     service-PROJECT_NUMBER@gcp-sa-managedkafka.iam.gserviceaccount.com,
//     needs roles/cloudkms.cryptoKeyEncrypterDecrypter on it, or the
//     create fails with Google's "Service agent ... has not been granted
//     the required role cloudkms.cryptoKeyEncrypterDecrypter to encrypt
//     data using the KMS key.";
//   - the key "acts as a key-encryption key": each cluster has a 256-bit
//     data key, kept only as Cloud KMS's Encrypt wrapped it. It is wrapped
//     again by the key's primary version whenever a broker starts ("the
//     new KEK takes effect only after a broker is restarted"), so while the
//     primary version is disabled or destroyed, or the agent's role
//     revoked, "broker restarts will fail": a create, a resize's rolling
//     restart or the instance's restart fails to start the brokers;
//   - "When Managed Service for Apache Kafka cannot access a Cloud KMS
//     key, message publishing and delivery fails with errors": the key is
//     checked every KeyCheck (15 seconds by default), and while its primary
//     version cannot be used, or the agent may not use it, the front
//     answers every Produce and Fetch with KAFKA_STORAGE_ERROR, and
//     carries on once the key can be used again. Google takes up to 12
//     hours for publishing and 2 for delivery to resume; this is sooner.
//
// A disabled non-primary version changes nothing ("local disks continue
// working with no change"). The brokers' volumes are not themselves
// encrypted with the data key (docs/managedkafka.md), as Cloud SQL's are
// not; topics have no tiered storage here.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"google.golang.org/grpc/codes"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/cmek"
)

// DefaultKeyCheck is how often a cluster's customer-managed key is
// checked.
const DefaultKeyCheck = 15 * time.Second

// keyError is a key Google refuses, as its API answers it. The role's
// wording is Google's (troubleshoot-clusters); the codes and the other
// cases' wording are UNVERIFIED. Docs re-read 2026-12-02, still unanswered:
// https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/encryption.
func keyError(project string, err error) error {
	e := cmek.As(err)
	if e == nil {
		return apierror.Internal(err, "check gcp_config.kms_key: %v", err)
	}
	switch e.Kind {
	case cmek.PermissionDenied:
		return apiError(codes.FailedPrecondition, "Service agent %s has not been granted the required role cloudkms.cryptoKeyEncrypterDecrypter to encrypt data using the KMS key.", serviceAgent(project))
	case cmek.Invalid:
		return apierror.InvalidArgument("gcp_config.kms_key %s: %s", e.Key, e.Msg)
	case cmek.NotFound:
		return apiError(codes.FailedPrecondition, "gcp_config.kms_key %s: %s", e.Key, e.Msg)
	case cmek.Unavailable:
		return apiError(codes.Unavailable, "gcp_config.kms_key %s: %s", e.Key, e.Msg)
	}
	return apiError(e.Code(), "gcp_config.kms_key %s: %s", e.Key, e.Msg)
}

// checkKMSKey checks a new cluster's key: its name, its region, and that
// the service agent may encrypt with its primary version.
func (s *Server) checkKMSKey(ctx context.Context, project, region, key string) error {
	if err := cmek.CheckName("gcp_config.kms_key", key, region); err != nil {
		return keyError(project, err)
	}
	if s.opts.Keys == nil {
		return apiError(codes.FailedPrecondition, "gcp_config.kms_key needs Cloud KMS, which this CloudBurrow instance does not serve: start it with kms in --services")
	}
	if err := s.opts.Keys.Usable(ctx, project, serviceAgent(project), key); err != nil {
		return keyError(project, err)
	}
	return nil
}

// projectOf is a cluster name's project.
func projectOf(cluster string) string {
	if m := clusterRE.FindStringSubmatch(cluster); m != nil {
		return m[1]
	}
	return ""
}

// wrapKey wraps a data key for the cluster with its key's primary
// version, as a broker starts (cmek.Seal: a fresh 256-bit key, Cloud KMS's
// Encrypt), and keeps the wrapped key and its version: it fails while the
// primary version cannot be used or the agent may not use it. A cluster
// without a key needs nothing.
func (s *Server) wrapKey(ctx context.Context, spec *Spec) error {
	if spec.KMSKey == "" {
		return nil
	}
	if s.opts.Keys == nil {
		return errors.New("the cluster's customer-managed key needs Cloud KMS, which this instance does not serve")
	}
	project := projectOf(spec.Cluster)
	agent := serviceAgent(project)
	sealed, err := s.opts.Keys.Seal(ctx, project, agent, spec.KMSKey, nil, []byte(spec.Cluster))
	if err != nil {
		if e := cmek.As(err); e != nil && e.Kind == cmek.PermissionDenied {
			return errors.New("Service agent " + agent + " has not been granted the required role cloudkms.cryptoKeyEncrypterDecrypter to encrypt data using the KMS key.")
		}
		return err
	}
	spec.KMSKeyVersion, spec.WrappedKey = sealed.KeyVersion, sealed.Wrapped
	return nil
}

// keyUsable is whether a cluster's key can be used now: its primary
// version enabled and the service agent allowed.
func (s *Server) keyUsable(ctx context.Context, cluster, key string) bool {
	if key == "" {
		return true
	}
	if s.opts.Keys == nil {
		return false
	}
	project := projectOf(cluster)
	return s.opts.Keys.Usable(ctx, project, serviceAgent(project), key) == nil
}

// KeyBlocked is whether a cluster's customer-managed key cannot be used,
// which stops its publishing and delivery.
func (s *Server) KeyBlocked(cluster string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.keyBlocked[cluster]
}

// KeyVersion is the key version a cluster's brokers last wrapped their
// data key with, "" without a key.
func (s *Server) KeyVersion(cluster string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.clusters[cluster]; ok {
		return r.Spec.KMSKeyVersion
	}
	return ""
}

// watchKeys checks every cluster's key each KeyCheck, until the server
// closes.
func (s *Server) watchKeys() {
	every := s.opts.KeyCheck
	if every <= 0 {
		every = DefaultKeyCheck
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		s.checkKeys()
		select {
		case <-s.bg.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Server) checkKeys() {
	s.mu.Lock()
	keys := map[string]string{}
	for name, r := range s.clusters {
		if k := r.C.GetGcpConfig().GetKmsKey(); k != "" {
			keys[name] = k
		}
	}
	s.mu.Unlock()
	blocked := map[string]bool{}
	for name, key := range keys {
		ctx, cancel := context.WithTimeout(s.bg, 10*time.Second)
		if !s.keyUsable(ctx, name, key) {
			blocked[name] = true
		}
		cancel()
	}
	if s.bg.Err() != nil {
		return
	}
	s.mu.Lock()
	for name := range keys {
		was := s.keyBlocked[name]
		if blocked[name] != was && s.opts.Logf != nil {
			if blocked[name] {
				s.opts.Logf("managedkafka: %s: its Cloud KMS key %s cannot be used: publishing and delivery fail until it can", name, keys[name])
			} else {
				s.opts.Logf("managedkafka: %s: its Cloud KMS key %s can be used again", name, keys[name])
			}
		}
	}
	s.keyBlocked = blocked
	s.mu.Unlock()
}

// apiError is an error of code.
func apiError(code codes.Code, format string, a ...any) error {
	return &apierror.Error{Code: code, Message: fmt.Sprintf(format, a...)}
}

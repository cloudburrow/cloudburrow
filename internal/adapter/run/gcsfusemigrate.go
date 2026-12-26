package run

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"sort"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/metadata"
)

// The Cloud Storage mounts of releases before #3413.
//
// Such a mounter ran anonymously, under a name that says nothing of an
// account (gcsLegacyMountName), and every workload of the project that
// mounted the bucket with the same options shares it, whatever account
// each runs as. Cloud Storage now refuses it, and its users name its node
// directory, or its claim, in pod specs that are not changed in place: a
// revision is immutable, and nothing here makes the user deploy again. So
// at every start of the adapter RefreshGCSFuse gives the mounter itself an
// identity, under its own name (gcsSharedIdentity):
//
//   - all its users run as one account: that account, as a mounter made now
//     would have;
//   - they run as several, and IAM enforcement is off: one of them, the
//     first by name. Cloud Storage then serves every credential of the
//     instance alike, so each user reads and writes what it did before;
//   - they run as several, or one's account cannot be told, and
//     enforcement is on: none. The mounter stays anonymous, which reads a
//     public bucket only. Any of the accounts would give the others'
//     workloads its access, so the workloads are named in a warning: each
//     has a mounter of its own account once it is deployed again.
//
// The identity is the pod's account host (GCSFuseAccountHostEnv), as every
// mounter's: no token is in the pod. It is worked out again at each start,
// as enforcement and the mount's users change, and a mounter whose identity
// is no longer the right one is stopped before anything else is waited for.

// WithIAMEnforced tells the adapter IAM enforcement is on: a mounter that
// workloads of several accounts share is then given none of them.
func (s *Server) WithIAMEnforced(on bool) *Server {
	s.iamEnforced = on
	return s
}

// gcsMountUsers are the workloads that use one mount, by name, and the
// accounts they run as, "" standing for one that cannot be told. A service
// is one workload, whose revisions may run as different accounts.
type gcsMountUsers struct {
	workloads, accounts map[string]bool
}

// gcsUsersByMount reads the cluster for every mount's users.
func (s *Server) gcsUsersByMount(ctx context.Context) (map[string]*gcsMountUsers, error) {
	out := map[string]*gcsMountUsers{}
	emails := map[string]string{}   // by alias label
	services := map[string]string{} // resource names, by Knative Service
	err := s.eachVolumeHolder(ctx, func(h volumeHolder, spec holderPodSpec) {
		// Its Cloud Run resource name, a revision's its service's.
		name := h.Metadata.Annotations[annRunName]
		if svc := h.Metadata.Labels[labelKService]; svc != "" {
			name = services[svc]
		} else if name == "" {
			name = h.Metadata.Name
		}
		services[h.Metadata.Name] = name
		refs := map[string]bool{}
		spec.Volumes.addRefs(refs)
		for ref := range refs {
			mount, ok := strings.CutPrefix(ref, refMount)
			if !ok {
				continue
			}
			if out[mount] == nil {
				out[mount] = &gcsMountUsers{workloads: map[string]bool{}, accounts: map[string]bool{}}
			}
			out[mount].workloads[name] = true
			out[mount].accounts[strings.ToLower(s.holderAccount(ctx, spec, emails))] = true
		}
	})
	return out, err
}

// holderAccount is the account a deployed workload runs as: the one its
// containers' GCE_METADATA_HOST names, by an alias of this release or of
// one before #3388. "" when they name none, or two.
func (s *Server) holderAccount(ctx context.Context, spec holderPodSpec, emails map[string]string) string {
	account := ""
	for _, c := range append(append([]holderContainer(nil), spec.InitContainers...), spec.Containers...) {
		for _, e := range c.Env {
			if e.Name != "GCE_METADATA_HOST" {
				continue
			}
			host := e.Value
			if h, _, err := net.SplitHostPort(host); err == nil {
				host = h
			}
			label, _, _ := strings.Cut(strings.ToLower(host), ".")
			if !strings.HasPrefix(label, metadata.AccountHostPrefix) {
				continue
			}
			email, ok := emails[label]
			if !ok {
				email = s.aliasAccount(ctx, label)
				emails[label] = email
			}
			if email == "" || (account != "" && !strings.EqualFold(account, email)) {
				return ""
			}
			account = email
		}
	}
	return account
}

// aliasAccount is the account the alias Service label was made for, with
// this release's label or an earlier one's; "" for anything else. Unlike
// MetadataAccount it is not an answer to a request that sends the label.
func (s *Server) aliasAccount(ctx context.Context, label string) string {
	out, err := s.kn.Kube.Get(ctx, "service", label, "json")
	if err != nil {
		return ""
	}
	var svc struct {
		Metadata struct {
			Annotations map[string]string `json:"annotations"`
			Labels      map[string]string `json:"labels"`
		} `json:"metadata"`
	}
	if json.Unmarshal([]byte(out), &svc) != nil || svc.Metadata.Labels[labelMetadataAlias] != "true" {
		return ""
	}
	email := svc.Metadata.Annotations[annMetadataAccount]
	if email == "" || (metadataAliasLabel(email) != label && metadata.LegacyAccountHostLabel(email) != label) {
		return ""
	}
	return email
}

// gcsSharedIdentity is the account the shared mounter pod name, of bucket
// in project, gets for its users, "" for none (above).
func (s *Server) gcsSharedIdentity(name, bucket, project string, users *gcsMountUsers) string {
	if users == nil {
		users = &gcsMountUsers{}
	}
	var known []string
	for a := range users.accounts {
		if a != "" {
			known = append(known, a)
		}
	}
	sort.Strings(known)
	switch {
	case len(known) > 0 && (len(users.accounts) == 1 || !s.iamEnforced):
		return known[0]
	case !s.iamEnforced && project != "":
		return DefaultComputeAccount(project)
	case len(users.workloads) == 0:
		// Nothing to serve or to name: a collection removes it.
		return ""
	}
	slog.Warn("Cloud Run: a Cloud Storage mount made by an earlier release is shared by workloads whose service accounts differ or are not known; it is given none of them and reads only a public bucket. Deploy each of the workloads again to mount the bucket as its own account",
		"bucket", bucket, "workloads", strings.Join(sortedKeys(users.workloads), ", "), "pod", name)
	return ""
}

// useSharedIdentity prepares account to be a mounter's before its pod is
// applied: its alias label is known to this process, and its alias Service
// applied where the metadata server's host is known already.
func (s *Server) useSharedIdentity(ctx context.Context, project, account string) error {
	if account == "" {
		return nil
	}
	s.aliases.remember(metadataAliasLabel(account), account)
	return s.ensureWorkloadMetadata(ctx, project, account)
}

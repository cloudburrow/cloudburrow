package main

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"cloud.google.com/go/kms/apiv1/kmspb"

	"github.com/cloudburrow/cloudburrow/internal/iameval"
	"github.com/cloudburrow/cloudburrow/internal/service/dlp"
	"github.com/cloudburrow/cloudburrow/internal/service/resourcemanager"
	"github.com/cloudburrow/cloudburrow/internal/transport/rest"
)

// dlpCollections are the DLP API v2's collections and custom methods,
// which no other API on the Resource Manager port has under /v2/.
var dlpCollections = []string{"/deidentifyTemplates", "/inspectTemplates", "/content:", "/infoTypes", "/image:redact",
	"/dlpJobs", "/jobTriggers", "/storedInfoTypes", "/discoveryConfigs", "/connections", "/fileStoreDataProfiles",
	"/tableDataProfiles", "/columnDataProfiles", "/projectDataProfiles", "/dlpJobs:search"}

// isDLPPath matches the DLP API v2 (#2571): /v2/infoTypes,
// /v2/locations/L/infoTypes and /v2/{projects|organizations}/...
func isDLPPath(r *http.Request) bool {
	p, ok := strings.CutPrefix(r.URL.Path, "/v2/")
	if !ok {
		return false
	}
	if p == "infoTypes" {
		return true
	}
	for _, c := range dlpCollections {
		if strings.Contains("/"+p, c) {
			return true
		}
	}
	return false
}

// serveDLP mounts Sensitive Data Protection's DLP API (#2571) on the
// Resource Manager port: gRPC through HandleService, JSON through
// HandleJSON so IAM enforcement wraps it. Its templates live in the
// registry's store; a kms_wrapped key is unwrapped by the instance's Cloud
// KMS, in process.
func serveDLP(rm *resourcemanager.Server, reg *resourcemanager.Registry, e *iameval.Enforcer, kms *kmsService) *dlp.Server {
	s := dlp.NewServer(reg.Backing())
	if kms != nil {
		s.Unwrap = func(ctx context.Context, key string, wrapped []byte) ([]byte, error) {
			api := kms.API()
			if api == nil {
				return nil, errors.New("Cloud KMS has not started yet")
			}
			r, err := api.Decrypt(ctx, &kmspb.DecryptRequest{Name: key, Ciphertext: wrapped})
			if err != nil {
				return nil, err
			}
			return r.GetPlaintext(), nil
		}
	}
	never := func(*http.Request) bool { return false }
	rm.HandleService(dlp.Package, never, resourcemanager.Impl{Desc: dlp.Desc(), Impl: s})
	if e != nil && e.On != nil && e.On() {
		rm.Interpose(e.Interceptor(iameval.DLP))
	}
	tr := &rest.Transcoder{Packages: []string{dlp.Package}}
	tr.RegisterService(dlp.Desc(), s)
	var h http.Handler = tr
	if e != nil && e.On != nil && e.On() {
		h = jsonEnforcer(e, iameval.DLP, nil)(h)
	}
	rm.HandleJSON(isDLPPath, h)
	return s
}

// dlpResetter deletes each project's DLP templates (#2571).
type dlpResetter struct{ srv func() *dlp.Server }

func (r *dlpResetter) Name() string { return "dlp" }

func (r *dlpResetter) Reset(ctx context.Context) error { return r.ResetProject(ctx, "") }

func (r *dlpResetter) ResetProject(_ context.Context, project string) error {
	if s := r.srv(); s != nil {
		return s.ResetProject(project)
	}
	return nil
}

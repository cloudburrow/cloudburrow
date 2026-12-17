package main

import (
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"strings"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/genproto/googleapis/api/annotations"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/iameval"
	"github.com/cloudburrow/cloudburrow/internal/service/dataplex"
	"github.com/cloudburrow/cloudburrow/internal/service/resourcemanager"
	"github.com/cloudburrow/cloudburrow/internal/transport/rest"
)

// dataplexCollections are the Dataplex API v1's collections under
// projects/P/locations/L, which no other API on the Resource Manager port
// has under /v1/.
var dataplexCollections = map[string]bool{"lakes": true, "operations": true, "dataScans": true, "entryGroups": true,
	"entryTypes": true, "aspectTypes": true, "metadataJobs": true, "entryLinks": true, "metadataFeeds": true,
	"dataTaxonomies": true, "dataAttributeBindings": true, "glossaries": true, "dataProducts": true,
	"encryptionConfigs": true, "dataScanJobs": true}

// isDataplexPath matches the Dataplex API v1 (#3041):
// /v1/projects/P/locations/L/COLLECTION... and the location's custom
// methods (:searchEntries, :lookupEntry, :lookupContext,
// :lookupEntryLinks).
func isDataplexPath(r *http.Request) bool {
	p, ok := strings.CutPrefix(r.URL.Path, "/v1/")
	if !ok {
		return false
	}
	parts := strings.Split(p, "/")
	if len(parts) < 4 || (parts[0] != "projects" && parts[0] != "organizations") || parts[2] != "locations" {
		return false
	}
	if len(parts) == 4 {
		_, m, _ := strings.Cut(parts[3], ":")
		switch m {
		case "searchEntries", "lookupEntry", "lookupContext", "lookupEntryLinks":
			return true
		}
		return false
	}
	return dataplexCollections[parts[4]]
}

// dataplexOperationMixins are the Operations bindings Dataplex's service
// config gives (projects/*/locations/*/operations/*).
var dataplexOperationMixins = []*annotations.HttpRule{
	{Selector: "google.longrunning.Operations.GetOperation", Pattern: &annotations.HttpRule_Get{Get: "/v1/{name=projects/*/locations/*/operations/*}"}},
	{Selector: "google.longrunning.Operations.ListOperations", Pattern: &annotations.HttpRule_Get{Get: "/v1/{name=projects/*/locations/*}/operations"}},
	{Selector: "google.longrunning.Operations.DeleteOperation", Pattern: &annotations.HttpRule_Delete{Delete: "/v1/{name=projects/*/locations/*/operations/*}"}},
	{Selector: "google.longrunning.Operations.CancelOperation", Pattern: &annotations.HttpRule_Post{Post: "/v1/{name=projects/*/locations/*/operations/*}:cancel"}, Body: "*"},
}

// serveDataplex mounts the Dataplex API (#3041) on the Resource Manager
// port: gRPC through HandleService, JSON through HandleJSON so IAM
// enforcement wraps it, and its operations through the port's one
// Operations service (resourcemanager.AddOperations). Its resources live
// in the registry's store.
func serveDataplex(rm *resourcemanager.Server, reg *resourcemanager.Registry, e *iameval.Enforcer) *dataplex.Server {
	s := dataplex.NewServer(reg.Backing(), appHubProjects{registry: func() *resourcemanager.Registry { return reg }})
	never := func(*http.Request) bool { return false }
	var impls []resourcemanager.Impl
	for _, i := range s.Services() {
		impls = append(impls, resourcemanager.Impl{Desc: i.Desc, Impl: i.Impl})
	}
	rm.HandleService(dataplex.Package, never, impls...)
	resourcemanager.AddOperations(dataplex.Service, dataplex.OwnsOperation, s.Operations())
	if e != nil && e.On != nil && e.On() {
		rm.Interpose(e.Interceptor(iameval.Dataplex))
	}
	tr := &rest.Transcoder{Packages: []string{dataplex.Package}, Mixins: dataplexOperationMixins}
	for _, i := range s.Services() {
		tr.RegisterService(i.Desc, i.Impl)
	}
	tr.RegisterService(&longrunningpb.Operations_ServiceDesc, s.Operations())
	var h http.Handler = tr
	if e != nil && e.On != nil && e.On() {
		h = jsonEnforcer(e, iameval.Dataplex, nil)(h)
	}
	rm.HandleJSON(isDataplexPath, gunzipRequests(h))
	return s
}

// gunzipRequests decodes a request body sent with Content-Encoding: gzip
// before h reads it, as Google's front ends accept: the Java API client
// Google's Dataplex templates use (google-api-client's
// AbstractGoogleClientRequest) gzips every request's content unless told
// not to (#3041: their entities.create was a 400 without this).
func gunzipRequests(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(strings.TrimSpace(r.Header.Get("Content-Encoding")), "gzip") {
			zr, err := gzip.NewReader(r.Body)
			if err != nil {
				apierror.WriteJSON(w, apierror.InvalidArgument("the request body is not gzip: %v", err))
				return
			}
			defer zr.Close()
			r2 := r.Clone(r.Context())
			r2.Body = io.NopCloser(io.LimitReader(zr, 32<<20))
			r2.Header.Del("Content-Encoding")
			r2.Header.Del("Content-Length")
			r2.ContentLength = -1
			h.ServeHTTP(w, r2)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// dataplexResetter deletes each project's lakes and what is in them
// (#3041).
type dataplexResetter struct{ srv func() *dataplex.Server }

func (r *dataplexResetter) Name() string { return "dataplex" }

func (r *dataplexResetter) Reset(ctx context.Context) error { return r.ResetProject(ctx, "") }

func (r *dataplexResetter) ResetProject(_ context.Context, project string) error {
	if s := r.srv(); s != nil {
		return s.ResetProject(project)
	}
	return nil
}

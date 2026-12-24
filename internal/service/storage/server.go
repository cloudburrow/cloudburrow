// Package storage is CloudBurrow's Cloud Storage server, built to Google's
// spec (#485; the ADR-0005 evaluation amendment says why), and the only
// Cloud Storage backend (#519). One handler serves every Cloud Storage surface on one host, as
// storage.googleapis.com does:
//
//   - the JSON API under /storage/v1/, its uploads under /upload/storage/v1/
//     and /resumable/upload/storage/v1/, and media under /download/storage/v1/;
//   - the batch endpoint, /batch/storage/v1;
//   - the XML API, path-style (/{bucket}/{object}) and virtual-hosted
//     ({bucket}.<host>);
//   - the gRPC API, google.storage.v2.Storage, as h2c (grpc.go, #1321).
//
// Every JSON API method comes from Google's discovery document. One that is
// not built yet answers 501 notImplemented naming it, never a stub.
package storage

import (
	"compress/gzip"
	"context"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"

	"github.com/cloudburrow/cloudburrow/internal/apiauth"
	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/grpchttp"
	"github.com/cloudburrow/cloudburrow/internal/hostguard"
	"github.com/cloudburrow/cloudburrow/internal/iamcheck"
	"github.com/cloudburrow/cloudburrow/internal/iampolicy"
	"github.com/cloudburrow/cloudburrow/internal/sysparams"
)

// Server serves Cloud Storage.
type Server struct {
	methods  []method
	handlers map[string]http.HandlerFunc
	hosts    []string
	meta     MetaStore
	blobs    BlobStore
	now      func() time.Time
	genMu    sync.Mutex
	lastGen  int64
	// publisher and notify deliver Pub/Sub notifications (#506); nil
	// without a Pub/Sub emulator.
	publisher Publisher
	notify    *notifier
	// numbers are the project numbers the host sent (#1544).
	numbers projectNumbers
	// signingKeys verify RSA signed URLs, by service account (#509).
	signingKeys map[string]*rsa.PublicKey
	// certSources and certClient read the other accounts' certificates
	// (signingcerts.go, #1786).
	certSources map[string]string
	certClient  *http.Client
	// observe, faults and ring measure and fault requests (#513).
	observe func(Call)
	faults  Faulter
	ring    callRing
	// requests is the request log (requestlog.go, #1979).
	requests requestLog
	// noRequestLog turns the request log off (benchmarks only).
	noRequestLog bool
	// allowOrigins are the origins, beyond loopback, whose browser requests
	// are served (#677).
	allowOrigins map[string]bool
	// chans delivers object change notification channels (#1281).
	chans channelDispatch
	// relayChannels hands channel messages to a relay (#1290) instead of
	// POSTing them.
	relayChannels bool
	// hierarchy reads a project's and a folder's parent (#1532), or nil.
	hierarchy Hierarchy
	// grpc serves google.storage.v2.Storage (#1321) on the same port, as
	// h2c, through ServeHTTP; Stop stops it.
	grpc *grpc.Server
	// iamCheck is the host's evaluator, nil unless `up
	// --iam-enforcement=on` (iamenforce.go, #1879).
	iamCheck *iamcheck.Client
	// anonCheck evaluates what allUsers holds for a request with no
	// credential, whatever enforcement (authn.go, #3413); nil refuses
	// every anonymous request.
	anonCheck *iamcheck.Client
	// credentials says whether a bearer credential is one the instance
	// issued, which an HMAC key's secret needs (#3386); nil accepts none.
	credentials CredentialChecker
	// kms is the instance's Cloud KMS, for customer-managed keys (cmek.go,
	// #1938), or nil.
	kms KeyService
}

// Options configure a Server.
type Options struct {
	// Hosts are the names clients reach the server by, for virtual-hosted
	// XML requests (<bucket>.<host>); a request to any other host is
	// path-style.
	Hosts []string
	// Meta and Blobs hold the state; nil means in memory.
	Meta  MetaStore
	Blobs BlobStore
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// Publisher delivers Pub/Sub notifications (#506). Without one,
	// notificationConfigs cannot be created.
	Publisher Publisher
	// SigningKeys are the registered public keys RSA signed URLs are
	// verified against, by service account email (#509). A signed URL for
	// any other account is refused.
	SigningKeys map[string]*rsa.PublicKey
	// CertSources are where the certificates of accounts not in
	// SigningKeys are read (http://host:port, serving
	// /service_accounts/v1/metadata/x509/EMAIL), by the email's domain
	// (#1786); an account of no domain here is refused.
	CertSources map[string]string
	// Observe is told of every request once it is served (#513); nil means
	// none. It never sees a query string or a body.
	Observe func(Call)
	// Faults may fail or delay requests before they are served (#513).
	Faults Faulter
	// CORSAllowOrigins are the web origins, beyond loopback ones, whose
	// browser requests are served (#677); any other Origin is refused with
	// 403. Each is scheme://host[:port], as hostguard.ParseOrigin accepts.
	CORSAllowOrigins []string
	// RelayChannels hands object change notification messages to a relay at
	// ChannelOutboxPath instead of POSTing them (#1290): in the cluster, the
	// CLI delivers them on the developer's machine, so the pod needs no
	// egress.
	RelayChannels bool
	// Hierarchy reads the parents Storage Intelligence inheritance walks
	// (#1532); nil means none: what inherits inherits the local
	// organization's configuration.
	Hierarchy Hierarchy
	// IAMCheck, when set, checks every request with the host's evaluator
	// (#1879).
	IAMCheck *iamcheck.Client
	// AnonymousCheck is the host's evaluator, asked what allUsers holds
	// for a request that presents no credential, whatever IAM enforcement
	// (#3413): an object granted to allUsers is read anonymously, as on
	// Google. Under enforcement IAMCheck is asked instead. With neither,
	// every anonymous request is refused with 401.
	AnonymousCheck *iamcheck.Client
	// Credentials says whether the instance issued a bearer credential:
	// hmacKeys.create, which answers a secret, needs one, whatever IAM
	// enforcement (#3386). Under `up` it asks the host
	// (*iamcheck.Credentials); standalone, `storage-server --credentials`
	// checks in process. Nil refuses every caller.
	Credentials CredentialChecker
	// KMS is the instance's Cloud KMS, which objects with customer-managed
	// keys are encrypted through (#1938); nil refuses those keys.
	KMS KeyService

	// grpcOptions are extra options for the gRPC server (tests: a stats
	// handler).
	grpcOptions []grpc.ServerOption
}

// NewServer returns the server.
func NewServer(o Options) (*Server, error) {
	ms, err := discoveryMethods()
	if err != nil {
		return nil, err
	}
	s := &Server{methods: ms, handlers: map[string]http.HandlerFunc{}, hosts: o.Hosts, meta: o.Meta, blobs: o.Blobs, now: o.Now}
	s.signingKeys, s.observe, s.faults = o.SigningKeys, o.Observe, o.Faults
	s.certSources = map[string]string{}
	for d, base := range o.CertSources {
		s.certSources[strings.ToLower(d)] = base
	}
	s.relayChannels, s.hierarchy = o.RelayChannels, o.Hierarchy
	s.iamCheck, s.kms, s.credentials, s.anonCheck = o.IAMCheck, o.KMS, o.Credentials, o.AnonymousCheck
	s.allowOrigins = map[string]bool{}
	for _, v := range o.CORSAllowOrigins {
		origin, err := hostguard.ParseOrigin(v)
		if err != nil {
			return nil, fmt.Errorf("CORS allowed origin: %w", err)
		}
		s.allowOrigins[origin] = true
	}
	if o.Publisher != nil {
		s.publisher, s.notify = o.Publisher, &notifier{wake: make(chan struct{}, 1)}
	}
	if s.meta == nil {
		s.meta = NewMemMetaStore()
	}
	if s.blobs == nil {
		s.blobs = NewMemBlobStore(Limits{})
	}
	if s.now == nil {
		s.now = time.Now
	}
	// Before any request, so no lookup made in a transaction reads the
	// store (#1630).
	s.loadProjectNumbers()
	s.handlers["storage.buckets.insert"] = s.bucketsInsert
	s.handlers["storage.buckets.get"] = s.bucketsGet
	s.handlers["storage.buckets.list"] = s.bucketsList
	s.handlers["storage.buckets.patch"] = s.bucketsModify(false)
	s.handlers["storage.buckets.update"] = s.bucketsModify(true)
	s.handlers["storage.buckets.delete"] = s.bucketsDelete
	s.handlers["storage.objects.insert"] = s.metadataOnlyInsert
	s.handlers["storage.objects.get"] = s.objectsGet
	s.handlers["storage.objects.delete"] = s.objectsDelete
	s.handlers["storage.objects.patch"] = s.objectsModify(false)
	s.handlers["storage.objects.update"] = s.objectsModify(true)
	s.handlers["storage.objects.list"] = s.objectsList
	s.handlers["storage.objects.compose"] = s.objectsCompose
	s.handlers["storage.objects.copy"] = s.objectsCopy
	s.handlers["storage.objects.rewrite"] = s.objectsRewrite
	s.handlers["storage.objects.move"] = s.objectsMove
	s.handlers["storage.objects.restore"] = s.objectsRestore
	s.handlers["storage.objects.bulkRestore"] = s.objectsBulkRestore
	s.handlers["storage.buckets.restore"] = s.bucketsRestore
	s.handlers["storage.buckets.lockRetentionPolicy"] = s.bucketsLockRetentionPolicy
	s.handlers["storage.buckets.getIamPolicy"] = s.bucketsGetIamPolicy
	s.handlers["storage.buckets.getStorageLayout"] = s.bucketsGetStorageLayout
	s.handlers["storage.managedFolders.list"] = s.managedFoldersList
	s.handlers["storage.managedFolders.insert"] = s.managedFoldersInsert
	s.handlers["storage.managedFolders.get"] = s.managedFoldersGet
	s.handlers["storage.managedFolders.delete"] = s.managedFoldersDelete
	s.handlers["storage.managedFolders.getIamPolicy"] = s.managedFoldersGetIamPolicy
	s.handlers["storage.managedFolders.setIamPolicy"] = s.managedFoldersSetIamPolicy
	s.handlers["storage.managedFolders.testIamPermissions"] = s.managedFoldersTestIamPermissions
	s.handlers["storage.folders.insert"] = s.foldersInsert
	s.handlers["storage.folders.get"] = s.foldersGet
	s.handlers["storage.folders.list"] = s.foldersList
	s.handlers["storage.folders.delete"] = s.foldersDelete
	s.handlers["storage.folders.deleteRecursive"] = s.foldersDeleteRecursive
	s.handlers["storage.folders.rename"] = s.foldersRename
	s.handlers["storage.buckets.operations.get"] = s.operationsGet
	s.handlers["storage.buckets.operations.list"] = s.operationsList
	s.handlers["storage.buckets.operations.cancel"] = s.operationsCancel
	s.handlers["storage.buckets.operations.advanceRelocateBucket"] = s.operationsAdvanceRelocateBucket
	s.handlers["storage.buckets.relocate"] = s.bucketsRelocate
	s.handlers["storage.managedFolders.update"] = s.managedFoldersUpdate
	s.handlers["storage.rapidCaches.insert"] = s.rapidCachesInsert
	s.handlers["storage.rapidCaches.update"] = s.rapidCachesUpdate
	s.handlers["storage.rapidCaches.get"] = s.rapidCachesGet
	s.handlers["storage.rapidCaches.list"] = s.rapidCachesList
	s.handlers["storage.rapidCaches.disable"] = s.rapidCachesDisable
	s.handlers["storage.anywhereCaches.insert"] = s.anywhereCachesInsert
	s.handlers["storage.anywhereCaches.update"] = s.anywhereCachesUpdate
	s.handlers["storage.anywhereCaches.get"] = s.anywhereCachesGet
	s.handlers["storage.anywhereCaches.list"] = s.anywhereCachesList
	s.handlers["storage.anywhereCaches.resume"] = s.anywhereCachesState(cacheRunning, cachePaused, cacheDisabled)
	s.handlers["storage.anywhereCaches.disable"] = s.anywhereCachesState(cacheDisabled, cacheRunning, cachePaused)
	s.handlers["storage.buckets.setIamPolicy"] = s.bucketsSetIamPolicy
	s.handlers["storage.buckets.testIamPermissions"] = s.bucketsTestIamPermissions
	s.handlers["storage.projects.hmacKeys.create"] = s.hmacKeysCreate
	s.handlers["storage.projects.hmacKeys.get"] = s.hmacKeysGet
	s.handlers["storage.projects.hmacKeys.update"] = s.hmacKeysUpdate
	s.handlers["storage.projects.hmacKeys.delete"] = s.hmacKeysDelete
	s.handlers["storage.projects.hmacKeys.list"] = s.hmacKeysList
	s.handlers["storage.projects.serviceAccount.get"] = s.serviceAccountGet
	s.handlers["storage.notifications.insert"] = s.notificationsInsert
	s.handlers["storage.notifications.get"] = s.notificationsGet
	s.handlers["storage.notifications.list"] = s.notificationsList
	s.handlers["storage.notifications.delete"] = s.notificationsDelete
	s.handlers["storage.objects.viewFullContext"] = s.objectsViewFullContext
	s.registerACL()
	s.grpc = newGRPCServer(s, o.grpcOptions...)
	for id := range s.handlers {
		if methodStatus[id] != built {
			return nil, fmt.Errorf("%s has a handler but methodStatus does not say it is built", id)
		}
	}
	return s, nil
}

// uploadPathRE is objects.insert's media path, b/{bucket}/o.
var uploadPathRE = pathRE("b/{bucket}/o")

const (
	jsonPrefix      = "/storage/v1/"
	uploadPrefix    = "/upload/storage/v1/"
	resumablePrefix = "/resumable/upload/storage/v1/"
	downloadPrefix  = "/download/storage/v1/"
	batchPath       = "/batch/storage/v1"
)

// Stop stops the gRPC API, once the HTTP server s is served by has shut
// down: a gRPC call's handler can outlive ServeHTTP, and Stop waits for
// every one to return, until ctx ends (#1804), so none is still at the
// stores when they are closed.
func (s *Server) Stop(ctx context.Context) error {
	defer s.stopRequestLog()
	return grpchttp.Stop(ctx, s.grpc)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if isGRPC(r) {
		// Every call presents a credential the instance issued (#3413).
		if err := checkGRPC(r); err != nil {
			apiauth.WriteGRPC(w, err)
			return
		}
		s.grpc.ServeHTTP(w, r)
		return
	}
	defer s.wakeNotifier()
	defer s.wakeChannels()
	s.observed(w, r, s.route)
}

// gunzipJSONBody decodes a JSON API request body sent with
// Content-Encoding: gzip, as Cloud Storage accepts it: Google's HTTP
// client for Java gzips request bodies (the Cloud Storage connector for
// Hadoop's objects.rewrite, #2162). A JSON API body is never an object's
// data (uploads are under /upload/), so the encoding is the transport's.
// A multipart upload's body (multipart/related: the metadata part, then
// the media part) is never an object's data either: Google's HTTP client
// for Java gzips it whole (google-cloud-storage's Storage.create of a
// byte array, as Google's Bigtable change streams to Cloud Storage
// template checks its output directory with, #2256).
func gunzipJSONBody(r *http.Request) {
	if r.Body == nil || !strings.EqualFold(r.Header.Get("Content-Encoding"), "gzip") {
		return
	}
	multipartUpload := strings.HasPrefix(r.URL.Path, "/upload/storage/v1/") && r.URL.Query().Get("uploadType") == "multipart" &&
		strings.HasPrefix(strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type"))), "multipart/")
	if !multipartUpload && !strings.HasPrefix(r.URL.Path, "/storage/v1/") && !strings.HasPrefix(r.URL.Path, "/batch/") {
		return
	}
	zr, err := gzip.NewReader(r.Body)
	if err != nil {
		return
	}
	r.Body = struct {
		io.Reader
		io.Closer
	}{zr, r.Body}
	r.Header.Del("Content-Encoding")
	r.ContentLength = -1
}

// route dispatches one request.
func (s *Server) route(w http.ResponseWriter, r *http.Request) {
	path := r.URL.EscapedPath()
	gunzipJSONBody(r)
	if s.serveCORS(w, r) {
		return
	}
	// The credential check (authn.go, #3413). A gRPC call's in-process
	// JSON request was checked as the call.
	if !fromGRPC(r) {
		var ok bool
		if r, ok = s.authenticate(w, r); !ok {
			return
		}
	}
	if s.cloudBuildLogsGuard(w, r) {
		return
	}
	if s.ipFilterGuard(w, r) {
		return
	}
	switch {
	case path == CloudBuildLogsPath:
		s.serveCloudBuildLog(w, r)
	case strings.HasPrefix(path, controlPrefix):
		// No bucket is named "v2" (bucket names are 3 to 63 characters), so
		// the Storage Control API's paths take nothing from the XML API.
		s.serveControl(w, r)
	case strings.HasPrefix(path, jsonPrefix+"v2/") && isIntelligencePath(strings.TrimPrefix(r.URL.Path, jsonPrefix+"v2/")):
		// gcloud storage intelligence-configs, under the override
		// gcloud-setup writes (intelligence.go).
		s.serveIntelligence(w, r, strings.TrimPrefix(r.URL.Path, jsonPrefix+"v2/"))
	case strings.HasPrefix(path, jsonPrefix):
		if err := checkSystemParams(r); err != nil {
			apierror.WriteStorageJSON(w, err)
			return
		}
		s.serveJSON(w, r, strings.TrimPrefix(path, jsonPrefix), false)
	case strings.HasPrefix(path, uploadPrefix), strings.HasPrefix(path, resumablePrefix):
		if err := checkSystemParams(r); err != nil {
			apierror.WriteStorageJSON(w, err)
			return
		}
		rest := strings.TrimPrefix(strings.TrimPrefix(path, resumablePrefix), uploadPrefix)
		if uploadPathRE.MatchString(rest) {
			q := r.URL.Query()
			if q.Get("upload_id") == "" && r.Method == http.MethodPost {
				if err := s.authorizeJSON(r, "storage.objects.insert", strings.TrimSuffix(path, rest), rest); err != nil {
					writeError(w, err)
					return
				}
			}
			switch {
			case q.Get("upload_id") != "":
				s.resumableChunk(w, r, q.Get("upload_id"))
				return
			case r.Method == http.MethodPost && q.Get("uploadType") == "resumable":
				s.resumableStart(w, r, pathVar(r, strings.TrimSuffix(path, rest), 1))
				return
			case r.Method == http.MethodPost:
				s.objectsInsertUpload(w, r)
				return
			}
		}
		s.serveJSON(w, r, rest, true)
	case strings.HasPrefix(path, downloadPrefix):
		s.serveDownload(w, r)
	case path == batchPath || strings.HasPrefix(path, batchPath+"/"):
		s.serveBatch(w, r)
	case path == lifecyclePath:
		s.serveLifecycle(w, r)
	case path == resetPath:
		s.serveReset(w, r)
	case path == ProjectNumbersPath:
		s.serveProjectNumbers(w, r)
	case path == iampolicy.RewriteMemberPath:
		s.serveRewriteMember(w, r)
	case path == statePath:
		s.serveState(w, r)
	case path == ChannelsPath:
		s.serveChannels(w, r)
	case path == ChannelOutboxPath:
		s.serveChannelOutbox(w, r)
	case path == eventsPath:
		s.serveEvents(w, r)
	default:
		s.serveXML(w, r)
	}
}

// serveJSON routes a JSON API request by the discovery document. upload
// restricts the match to methods that take media.
func (s *Server) serveJSON(w http.ResponseWriter, r *http.Request, rest string, upload bool) {
	// objects.watchAll and channels.stop are no longer in the discovery
	// document (channels.go).
	if !upload && r.Method == http.MethodPost && watchAllRE.MatchString(rest) {
		if err := s.authorizeJSON(r, "storage.objects.watchAll", jsonPrefix, rest); err != nil {
			writeError(w, err)
			return
		}
		s.objectsWatchAll(w, r)
		return
	}
	if !upload && r.Method == http.MethodPost && rest == channelsStopPath {
		if anonymous(r) {
			// channels.stop names no permission to check allUsers for.
			writeError(w, loginRequired())
			return
		}
		s.channelsStop(w, r)
		return
	}
	// anywhereCaches.pause left the document in revision 20261107: only
	// Storage Control's PauseAnywhereCache reaches it (anywherecache.go).
	if !upload && r.Method == http.MethodPost && fromGRPC(r) && anywhereCachesPauseRE.MatchString(rest) {
		if err := s.authorizeJSON(r, "storage.anywhereCaches.pause", jsonPrefix, rest); err != nil {
			writeError(w, err)
			return
		}
		s.anywhereCachesState(cachePaused, cacheRunning)(w, r)
		return
	}
	for _, m := range s.methods {
		if m.Verb != r.Method || !m.re.MatchString(rest) || (upload && !m.Upload) {
			continue
		}
		if h, ok := s.handlers[m.ID]; ok && methodStatus[m.ID] == built {
			prefix := jsonPrefix
			if upload {
				prefix = strings.TrimSuffix(r.URL.EscapedPath(), rest)
			}
			if err := s.authorizeJSON(r, m.ID, prefix, rest); err != nil {
				writeError(w, err)
				return
			}
			h(w, r)
			return
		}
		what := m.ID
		if upload {
			what += " (media upload)"
		}
		if why, ok := unimplementedReason[m.ID]; ok {
			apierror.WriteStorageJSON(w, apierror.Unimplemented("%s is not implemented: %s", what, why))
			return
		}
		apierror.WriteStorageJSON(w, apierror.Unimplemented("%s is not implemented", what))
		return
	}
	// Terraform's google_storage_anywhere_cache creates its cache with a
	// POST to b/{bucket}/anywhereCaches/, a trailing slash the discovery
	// path has not, and the provider's create works against Google (#1304).
	if !upload && r.Method == http.MethodPost && anywhereCachesSlashRE.MatchString(rest) {
		s.serveJSON(w, r, strings.TrimSuffix(rest, "/"), false)
		return
	}
	apierror.WriteStorageJSON(w, apierror.NotFound("no Cloud Storage JSON API method is bound to %s %s", r.Method, r.URL.Path))
}

// anywhereCachesSlashRE is anywhereCaches.insert's path with a trailing slash.
var anywhereCachesSlashRE = pathRE("b/{bucket}/anywhereCaches/")

// checkSystemParams accepts the system parameters the discovery document
// lists. alt is json or media (media only where a method serves it); fields
// is applied by writeResponse; prettyPrint, quotaUser, userProject, key,
// oauth_token and userIp are accepted and change nothing, since CloudBurrow
// authenticates and bills nothing.
func checkSystemParams(r *http.Request) error {
	switch alt := r.URL.Query().Get("alt"); alt {
	case "", "json", "media":
	default:
		return apierror.InvalidArgument("alt=%s is not supported: use json or media", alt)
	}
	return nil
}

// writeResponse writes v as the JSON API does, under the request's system
// parameters (internal/sysparams, #1954): trimmed to fields, $fields or
// X-Goog-FieldMask when the request names one, indented unless
// prettyPrint=false, and wrapped in a JSONP callback when one is named.
func writeResponse(w http.ResponseWriter, r *http.Request, status int, v any) {
	p, err := sysparams.FromRequest(r)
	if err != nil {
		apierror.WriteStorageJSON(w, err)
		return
	}
	sysparams.MarkHandled(r)
	// The JSON API indents unless prettyPrint=false.
	p.PrettySet = true
	raw, _ := json.Marshal(v)
	b, ct := p.Body(raw, true)
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

// baseURL is the scheme and host the request reached this server by. Every
// link in a response (selfLink, mediaLink) is built from it, never from
// storage.googleapis.com, so a link works from wherever the client is: a
// host tool, or a pod in the cluster.
// baseURL is where the request reached the server. Without a request (a
// notification's payload, built after the fact) it is Google's, as the
// payloads Google sends carry it.
func baseURL(r *http.Request) string {
	if r == nil {
		return "https://storage.googleapis.com"
	}
	// A Dataflow job's relay sends the requests its containers make to
	// https://storage.googleapis.com with the instance's Host and names
	// the host they dialed in X-Forwarded-Host (internal/beamrun's
	// relay.py): their URLs are Google's, which the job reaches through
	// the relay. Only Google's own name is taken, so a client can get no
	// other host into a URL.
	if r.Header.Get("X-Forwarded-Host") == "storage.googleapis.com" {
		return "https://storage.googleapis.com"
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

// selfLink and mediaLink are an object's links, as the JSON API spells them.
func selfLink(r *http.Request, bucket, object string) string {
	return fmt.Sprintf("%s%sb/%s/o/%s", baseURL(r), jsonPrefix, escape(bucket), escape(object))
}

func mediaLink(r *http.Request, bucket, object string, generation int64) string {
	return fmt.Sprintf("%s%sb/%s/o/%s?generation=%d&alt=media", baseURL(r), downloadPrefix, escape(bucket), escape(object), generation)
}

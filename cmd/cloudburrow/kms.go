package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	"google.golang.org/grpc"

	"github.com/cloudburrow/cloudburrow/internal/apienable"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/k8s"
	"github.com/cloudburrow/cloudburrow/internal/lifecycle"
	"github.com/cloudburrow/cloudburrow/internal/sched"
	"github.com/cloudburrow/cloudburrow/internal/service/kms"
	"github.com/cloudburrow/cloudburrow/internal/service/kmsinventory"
	"github.com/cloudburrow/cloudburrow/internal/service/resourcemanager"
	"github.com/cloudburrow/cloudburrow/internal/store"
	"github.com/cloudburrow/cloudburrow/internal/telemetry"
	grpctransport "github.com/cloudburrow/cloudburrow/internal/transport/grpc"
	"github.com/cloudburrow/cloudburrow/internal/transport/rest"
)

// kmsService serves the Cloud KMS resource API (#309) in the CLI process.
// Key material is kept in owned Kubernetes Secrets in the managed namespace
// when there is a cluster, as Secret Manager's payloads are, so it persists
// the same way and /admin/reset deletes it by label.
type kmsService struct {
	cfg   config.Config
	calls grpctransport.Observer
	// tracing, when on, spans gRPC calls (#393). The JSON API is not traced.
	tracing *telemetry.Tracing
	// interpose run inside the call observer, in order: the request log
	// (#314), then fault injection (#306), so the log sees injected faults
	// (#392).
	interpose []grpc.UnaryServerInterceptor
	// apiGate refuses calls in a project where the API is disabled
	// (#1914); nil refuses none.
	apiGate apienable.Decider
	// requests reports each JSON request to the admin event log (#414).
	requests func(rest.Request)
	// wrapJSON wraps the JSON API (IAM enforcement, #1879); nil is none.
	wrapJSON func(http.Handler) http.Handler
	server   *grpctransport.Server
	db       store.Store
	kube     *kms.KubeStore
	// api is the KMS server; its sweep moves versions to DESTROYED at their
	// destroy_time (#403), and runs from Start until Stop.
	api       *kms.Server
	stopSweep context.CancelFunc
	swept     chan struct{}
	// clock is the sweep's clock; nil means the real one. Tests set it.
	clock sched.Clock
	// backend names where the key material is kept, for the warning.
	backend string
	// hierarchy is Resource Manager's registry, which Autokey resolves
	// folder configs through (#1452); nil means project configs only.
	hierarchy *resourcemanager.Registry
	// inventory is the Cloud KMS Inventory API (#2053), served on this
	// port; inventorySources are what it reads usage from.
	inventory        *kmsinventory.Server
	inventorySources *kmsInventoryWiring
}

// Inventory is the Inventory API's key tracking, nil before Start.
func (s *kmsService) Inventory() kmsinventory.Tracker {
	if s == nil || s.inventory == nil {
		return nil
	}
	return s.inventory
}

// useHierarchy makes Autokey see the registry's folders. Call it before
// Start.
func (s *kmsService) useHierarchy(reg *resourcemanager.Registry) {
	if s != nil {
		s.hierarchy = reg
	}
}

// kmsHierarchy is kms.Hierarchy over Resource Manager's registry.
type kmsHierarchy struct{ reg *resourcemanager.Registry }

func (h kmsHierarchy) Ancestors(project string) ([]string, error) {
	chain, err := h.reg.Ancestry(strings.TrimPrefix(project, "projects/"))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, a := range chain[1:] {
		out = append(out, a.Type+"s/"+a.ID)
	}
	return out, nil
}

func (h kmsHierarchy) FolderExists(name string) error {
	_, err := h.reg.Folder(name)
	return err
}

func newKMSService(cfg config.Config) *kmsService {
	if !serviceEnabled(cfg, config.ServiceKMS) {
		return nil
	}
	return &kmsService{cfg: cfg}
}

func (s *kmsService) register(coord *lifecycle.Coordinator) {
	if s != nil {
		coord.Register(s)
	}
}

func (s *kmsService) Name() string { return "kms" }

// kmsForget makes Cloud KMS honour --mode (#481). The KMS Secrets live in the
// managed namespace, which survives `stop` and an ephemeral `up`, so an
// ephemeral run deletes what earlier runs left, and a persistent run deletes
// what an ephemeral run left. It is registered after the cluster, which the
// KMS service itself starts before, and before `up` reports ready.
type kmsForget struct{ svc *kmsService }

func (f kmsForget) Name() string { return "kms-forget" }

func (f kmsForget) Start(context.Context) error {
	if f.svc.kube == nil {
		return nil
	}
	return f.svc.kube.Forget()
}

func (f kmsForget) Stop(context.Context) error { return nil }

// registerForget registers kmsForget; call it after the cluster component.
func (s *kmsService) registerForget(coord *lifecycle.Coordinator) {
	if s != nil {
		coord.Register(kmsForget{svc: s})
	}
}

// Addr is the API's bound address.
func (s *kmsService) Addr() string {
	if s == nil || s.server == nil {
		return ""
	}
	return s.server.Addr()
}

// API is the KMS server the gRPC and JSON transports serve, available after
// Start. The console reads and acts through it, so a console operation is the
// same call an SDK makes.
func (s *kmsService) API() *kms.Server {
	if s == nil {
		return nil
	}
	return s.api
}

func (s *kmsService) Start(ctx context.Context) error {
	switch {
	case s.db != nil:
		// Already chosen: a test hands the service its store.
		if s.backend == "" {
			s.backend = "memory"
		}
	case s.cfg.KubeconfigPath() != "":
		s.kube = kms.NewKubeStore(k8s.New(s.cfg.KubeconfigPath(), "", s.cfg.Cluster.Namespace), s.cfg.Name)
		if s.cfg.Mode == config.ModeEphemeral {
			// This run's writes carry its epoch, so kmsForget can delete what
			// earlier runs left without touching them (#481).
			epoch := make([]byte, 8)
			_, _ = rand.Read(epoch)
			s.kube.SetEpoch(hex.EncodeToString(epoch))
		}
		s.db = s.kube
		s.backend = fmt.Sprintf("Kubernetes Secrets labelled cloudburrow.dev/service=kms in namespace %s", s.cfg.Cluster.Namespace)
	case s.cfg.Mode == config.ModePersistent:
		d, err := store.OpenDurable(filepath.Join(s.cfg.StateDir, s.cfg.Name, "kms"))
		if err != nil {
			return fmt.Errorf("open Cloud KMS state: %w", err)
		}
		s.db = d
		s.backend = filepath.Join(s.cfg.StateDir, s.cfg.Name, "kms")
	default:
		s.db = store.NewMemory()
		s.backend = "memory"
	}
	addr := net.JoinHostPort(s.cfg.BindAddress, strconv.Itoa(s.cfg.Endpoints.KMS))
	s.server = grpctransport.New(addr)
	if l := takeHeldPort(addr); l != nil { // pinKMSPort's
		s.server.UseListener(l)
	}
	s.server.Gate(s.apiGate, "cloudkms.googleapis.com")
	s.server.Observe(s.calls)
	for _, i := range s.interpose {
		s.server.Interpose(i)
	}
	if s.tracing != nil {
		s.server.ServerOptions(s.tracing.ServerOptions()...)
	}
	clock := s.clock
	if clock == nil {
		clock = sched.RealClock{}
	}
	s.api = kms.NewServerWithClock(s.db, clock)
	if s.hierarchy != nil {
		s.api.UseHierarchy(kmsHierarchy{reg: s.hierarchy})
	}
	// Sweep once before serving, so a version that fell due while nothing
	// was running is stored DESTROYED at once; Run keeps it so. The store may
	// not be reachable yet: this service starts before the cluster its
	// Secrets live in, so a failed sweep is left to Run, which retries.
	// Nothing depends on it meanwhile, since every read computes the
	// effective state itself.
	_, _ = s.api.Sweep()
	// One port for gRPC and JSON, as cloudkms.googleapis.com (#414).
	s.inventory = &kmsinventory.Server{KMS: func() kmsinventory.Keys {
		if s.api == nil {
			return nil
		}
		return s.api
	}}
	if w := s.inventorySources; w != nil {
		s.inventory.Sources = w.sources
	}
	if s.hierarchy != nil {
		s.inventory.Projects = inventoryProjects{reg: s.hierarchy}
	}
	kmsJSON, inventoryJSON := kms.NewRESTHandler(s.api), kmsinventory.NewRESTHandler(s.inventory)
	var jsonAPI http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if kmsinventory.Owns(r) {
			inventoryJSON.ServeHTTP(w, r)
			return
		}
		kmsJSON.ServeHTTP(w, r)
	})
	if s.wrapJSON != nil {
		jsonAPI = s.wrapJSON(jsonAPI)
	}
	if s.requests != nil {
		jsonAPI = rest.Observe(jsonAPI, s.requests)
	}
	s.server.ServeHTTP(jsonAPI)
	if err := s.server.Register(func(g *grpc.Server) { s.api.Register(g); s.api.Operations().Register(g); s.inventory.Register(g) }); err != nil {
		return err
	}
	if err := s.server.Start(ctx); err != nil {
		return err
	}
	sweepCtx, cancel := context.WithCancel(context.Background())
	s.stopSweep, s.swept = cancel, make(chan struct{})
	go func() {
		defer close(s.swept)
		s.api.Run(sweepCtx)
	}()
	return nil
}

func (s *kmsService) Stop(ctx context.Context) error {
	if s.stopSweep != nil {
		s.stopSweep()
		select {
		case <-s.swept:
		case <-ctx.Done():
		}
	}
	var err error
	if s.server != nil {
		err = s.server.Stop(ctx)
	}
	if s.db != nil {
		if cerr := s.db.Close(); err == nil {
			err = cerr
		}
	}
	return err
}

// kmsResetter deletes every key ring, key and version.
type kmsResetter struct{ svc *kmsService }

func (r *kmsResetter) Name() string { return "kms" }

func (r *kmsResetter) Reset(context.Context) error {
	s := r.svc
	if s == nil || s.db == nil {
		return errors.New("Cloud KMS has not started")
	}
	return r.exclusive(func() error {
		if s.kube != nil {
			return s.kube.DeleteAll()
		}
		keys, err := s.db.List("kms/")
		if err != nil {
			return err
		}
		for _, k := range keys {
			if err := s.db.Delete(k); err != nil {
				return err
			}
		}
		return nil
	})
}

// exclusive runs fn with the KMS server held, so no request or sweep writes
// back a record the reset deletes; with no server yet, there is none to hold.
func (r *kmsResetter) exclusive(fn func() error) error {
	if api := r.svc.api; api != nil {
		return api.Exclusive(fn)
	}
	return fn()
}

// ResetProject deletes project's key rings, keys and versions and nothing
// else (#387). Records are keyed by kind then resource name, with "/" stored
// as "~", so a project's records are the ones whose name starts
// "projects~<project>~". A failed list or delete is returned, never taken to
// mean there was nothing left.
func (r *kmsResetter) ResetProject(_ context.Context, project string) error {
	s := r.svc
	if s == nil || s.db == nil {
		return errors.New("Cloud KMS has not started")
	}
	if project == "" || strings.ContainsAny(project, "/~") {
		return fmt.Errorf("invalid project %q", project)
	}
	return r.exclusive(func() error {
		keys, err := s.db.List("kms/")
		if err != nil {
			return err
		}
		want := "projects~" + project + "~"
		for _, k := range keys {
			// kms/<kind>/<name>
			parts := strings.SplitN(k, "/", 3)
			if len(parts) != 3 || !strings.HasPrefix(parts[2], want) {
				continue
			}
			if err := s.db.Delete(k); err != nil {
				return err
			}
		}
		return nil
	})
}

// printKMSWarning says, when Cloud KMS is enabled, that it is not a security
// boundary: key material is not encrypted at rest, and anyone with access to
// the backend holding it can read it (#391).
func printKMSWarning(w io.Writer, s *kmsService) {
	if s == nil {
		return
	}
	backend := s.backend
	if backend == "" {
		backend = "the KMS store"
	}
	fmt.Fprintf(w, "\n  WARNING: Cloud KMS is not a security boundary. Key material is kept\n")
	fmt.Fprintf(w, "  in %s (encrypted only at rest in etcd), and anyone with access to it\n", backend)
	fmt.Fprintf(w, "  can read it. Never use CloudBurrow's KMS to protect real data.\n")
}

// firestoreKMS reports whether the Firestore front checks customer-managed
// keys against this process's Cloud KMS (#1881): both are served.
func firestoreKMS(cfg config.Config) bool {
	return serviceEnabled(cfg, config.ServiceFirestore) && serviceEnabled(cfg, config.ServiceKMS)
}

// storageKMS reports whether Cloud Storage's customer-managed keys (#1938)
// encrypt through this instance's Cloud KMS.
func storageKMS(cfg config.Config) bool {
	return serviceEnabled(cfg, config.ServiceStorage) && serviceEnabled(cfg, config.ServiceKMS)
}

// spannerKMS reports whether Spanner's customer-managed keys (#1950)
// encrypt through this instance's Cloud KMS.
func spannerKMS(cfg config.Config) bool {
	return serviceEnabled(cfg, config.ServiceSpanner) && serviceEnabled(cfg, config.ServiceKMS)
}

// memorystoreCMEK reports whether a Memorystore server's pod unwraps its
// customer-managed key's data key with this instance's Cloud KMS (#2113).
func memorystoreCMEK(cfg config.Config) bool {
	return serviceEnabled(cfg, config.ServiceMemorystore) && serviceEnabled(cfg, config.ServiceKMS)
}

// pinKMSPort chooses Cloud KMS's port now when it is OS-assigned (0), so
// the Firestore front can be told it before the API binds.
func pinKMSPort(cfg *config.Config) error {
	if cfg.Endpoints.KMS != 0 {
		return nil
	}
	port, err := holdPort(cfg.BindAddress) // kept bound until the API serves it
	if err != nil {
		return fmt.Errorf("choose a port for Cloud KMS: %w", err)
	}
	cfg.Endpoints.KMS = port
	return nil
}

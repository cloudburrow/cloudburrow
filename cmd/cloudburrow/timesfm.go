package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/hostguard"
	"github.com/cloudburrow/cloudburrow/internal/modelgarden"
)

// BigQuery's TimesFM (#2293): AI.FORECAST, AI.DETECT_ANOMALIES and
// AI.EVALUATE run on a TimesFM the instance manages, as BigQuery's run on
// the one built into BigQuery ML, with no endpoint for the user to deploy
// (internal/modelgarden's TimesFMService). Its broker is bound with
// BigQuery on a port chosen when `up` starts, and published to the cluster
// through cloudburrow-host, where the BigQuery front reaches it
// (--timesfm); the workload itself starts on the cluster the first time
// one of the functions runs. CloudBurrow's own API, not a Google one.

// timesFMEnabled is whether `up` serves BigQuery's TimesFM.
func timesFMEnabled(cfg config.Config) bool {
	return serviceEnabled(cfg, config.ServiceBigQuery)
}

// timesFMService serves the broker on loopback, behind hostguard.
type timesFMService struct {
	addr string
	out  io.Writer
	h    *modelgarden.TimesFMService
	srv  *http.Server
	ln   net.Listener
}

// pinTimesFMPort chooses the broker's port and holds it until the broker
// binds it, so the BigQuery front's arguments can name it.
func pinTimesFMPort(cfg config.Config) (string, error) {
	port, err := holdPort(cfg.BindAddress)
	if err != nil {
		return "", fmt.Errorf("choose a port for BigQuery's TimesFM: %w", err)
	}
	return net.JoinHostPort(cfg.BindAddress, strconv.Itoa(port)), nil
}

// newTimesFMService is the broker on addr, or nil when timesFMEnabled is
// false or addr is empty.
func newTimesFMService(cfg config.Config, addr string, out io.Writer) *timesFMService {
	if !timesFMEnabled(cfg) || addr == "" {
		return nil
	}
	return &timesFMService{addr: addr, out: out, h: &modelgarden.TimesFMService{
		Cluster: &modelgarden.KubeCluster{Kubeconfig: cfg.KubeconfigPath(), Namespace: cfg.Cluster.Namespace,
			Instance: cfg.Name, ClusterName: cfg.ClusterName()},
		Logf: func(format string, args ...any) { fmt.Fprintf(out, "cloudburrow: "+format+"\n", args...) }}}
}

func (s *timesFMService) Name() string { return "bigquery-timesfm" }

func (s *timesFMService) Start(context.Context) error {
	ln := takeHeldPort(s.addr)
	if ln == nil {
		var err error
		if ln, err = net.Listen("tcp", s.addr); err != nil {
			return fmt.Errorf("bigquery timesfm: listen on %s: %w", s.addr, err)
		}
	}
	s.ln = ln
	// Loopback-only, but a rebound or cross-site page reaches loopback
	// too (#676); the front names cloudburrow-host, which Wrap accepts.
	s.srv = &http.Server{Handler: hostguard.Wrap(s.h), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = s.srv.Serve(ln) }()
	return nil
}

func (s *timesFMService) Stop(ctx context.Context) error {
	if s.srv == nil {
		return nil
	}
	err := s.srv.Shutdown(ctx)
	// The workload stays on the cluster, which keeps it; its tunnel goes.
	s.h.Close()
	return err
}

// Addr is the bound address, "" before Start or for a nil broker.
func (s *timesFMService) Addr() string {
	if s == nil || s.ln == nil {
		return ""
	}
	return s.ln.Addr().String()
}

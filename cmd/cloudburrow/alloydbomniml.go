package main

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
)

// AlloyDB AI's model calls on the AlloyDB Omni engine (#2290): the relay
// (alloydb.OmniRelay) that Omni's ML agent signs in to and calls Vertex
// AI through, published to the cluster on a Service of its own at port
// 443, whose cluster IP each Omni server's /etc/hosts gives Google's names
// (components.WithAlloyDBOmniML).

// alloyDBOmniRelayService is the relay's published name.
const alloyDBOmniRelayService = "alloydb-googleapis"

// alloyDBOmniRelayPortFile keeps the relay's port from one `up` to the
// next, and is what `env` reads it from.
func alloyDBOmniRelayPortFile(cfg config.Config) string {
	return filepath.Join(cfg.InstanceDir(), "alloydb-omni-relay-port")
}

// alloyDBOmniKeysDir is where each server's service account key is kept.
func alloyDBOmniKeysDir(cfg config.Config) string {
	return filepath.Join(cfg.InstanceDir(), "alloydb-ml-keys")
}

// alloyDBRelayWait bounds how long an Omni server's start waits for the
// relay's Service to be published.
const alloyDBRelayWait = 2 * time.Minute

// serveOmniRelay starts the relay at the port it had before when it is
// free, and gives the engine each server's settings.
func (s *alloyDBService) serveOmniRelay(api *alloydb.Server) error {
	host := s.cfg.BindAddress
	var r *alloydb.OmniRelay
	var err error
	if b, rerr := os.ReadFile(alloyDBOmniRelayPortFile(s.cfg)); rerr == nil {
		if p, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && p > 0 {
			r, err = api.ServeOmniRelay(net.JoinHostPort(host, strconv.Itoa(p)), alloyDBOmniKeysDir(s.cfg))
		}
	}
	if r == nil {
		if r, err = api.ServeOmniRelay(net.JoinHostPort(host, "0"), alloyDBOmniKeysDir(s.cfg)); err != nil {
			return err
		}
	}
	_, port, _ := net.SplitHostPort(r.Addr())
	_ = os.WriteFile(alloyDBOmniRelayPortFile(s.cfg), []byte(port+"\n"), 0o644)
	s.omniRelay = r
	s.engine.mlKey = r.Key
	s.engine.removeKey = r.RemoveKey
	s.engine.omniML = func(ctx context.Context, spec alloydb.ServerSpec) (components.AlloyDBOmniML, error) {
		key, err := r.Key(spec.Server, spec.Project)
		if err != nil {
			return components.AlloyDBOmniML{}, err
		}
		ip := ""
		deadline := time.Now().Add(alloyDBRelayWait)
		for s.host != nil && s.host() != nil {
			if ip = s.host().ServiceIP(alloyDBOmniRelayService); ip != "" || time.Now().After(deadline) {
				break
			}
			select {
			case <-ctx.Done():
				return components.AlloyDBOmniML{}, ctx.Err()
			case <-time.After(time.Second):
			}
		}
		return components.AlloyDBOmniML{RelayIP: ip, Names: alloydb.OmniRelayNames(), Key: key, CAPEM: api.CACertPEM()}, nil
	}
	return nil
}

// OmniRelayAddr is the relay's bound address, "" when it is not serving.
func (s *alloyDBService) OmniRelayAddr() string {
	if s == nil || s.omniRelay == nil {
		return ""
	}
	return s.omniRelay.Addr()
}

// recordedAlloyDBOmniRelay is the relay's address as `up` last bound it,
// for `env`: "" when it never was.
func recordedAlloyDBOmniRelay(cfg config.Config) string {
	b, err := os.ReadFile(alloyDBOmniRelayPortFile(cfg))
	if err != nil {
		return ""
	}
	p, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || p <= 0 {
		return ""
	}
	host := cfg.BindAddress
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, strconv.Itoa(p))
}

// withOmniML gives b, an Omni server's backend, its ML agent's settings;
// without the relay, or its Service, the server runs as before, and the
// log says its model calls are not served.
// A server on PostgreSQL is unchanged: its calls go to the model gateway.
func (e *alloyDBEngine) withOmniML(ctx context.Context, b components.Backend, spec alloydb.ServerSpec) components.Backend {
	omni := components.AlloyDBOmniImage(spec.Version)
	if e.omniML == nil || !spec.Omni.Accepted() || omni == "" || b.Image != omni {
		return b
	}
	ml, err := e.omniML(ctx, spec)
	if err != nil || ml.RelayIP == "" {
		e.logf("AlloyDB: %s runs AlloyDB Omni without CloudBurrow's model relay (%v): its google_ml_integration's Vertex AI calls are not served or counted",
			spec.Server, errOr(err, "the relay's Service is not published"))
		return b
	}
	return components.WithAlloyDBOmniML(b, ml)
}

func errOr(err error, msg string) string {
	if err != nil {
		return err.Error()
	}
	return msg
}

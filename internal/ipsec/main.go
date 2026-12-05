package ipsec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

// Main is the daemon's entry point. Flags: -config PATH (default
// /etc/cbvpn/config.json) and -state PATH (default /run/cbvpn/state.json).
// It listens on UDP 0.0.0.0:IKEPort and 0.0.0.0:NATTPort, re-reads the
// config file every 2 s (applying it when its content changed; a missing
// file means no tunnels) and writes the state file atomically every 2 s.
func Main() {
	fl := flag.NewFlagSet("cbvpn", flag.ExitOnError)
	configPath := fl.String("config", "/etc/cbvpn/config.json", "configuration file (JSON)")
	statePath := fl.String("state", "/run/cbvpn/state.json", "state file written every 2 s (JSON)")
	fl.Parse(os.Args[1:])
	logger := log.New(os.Stderr, "cbvpn: ", log.LstdFlags)

	raw, cfg, err := readConfig(*configPath)
	if err != nil {
		// Start with no tunnels; the loop below applies the file once it
		// parses.
		logger.Printf("config: %v", err)
		raw = nil
	}
	ikePort, nattPort := cfg.IKEPort, cfg.NATTPort
	if ikePort <= 0 {
		ikePort = DefaultIKEPort
	}
	if nattPort <= 0 {
		nattPort = DefaultNATTPort
	}
	ike, err := net.ListenUDP("udp4", &net.UDPAddr{Port: ikePort})
	if err != nil {
		logger.Fatalf("listen on UDP %d: %v", ikePort, err)
	}
	natt, err := net.ListenUDP("udp4", &net.UDPAddr{Port: nattPort})
	if err != nil {
		logger.Fatalf("listen on UDP %d: %v", nattPort, err)
	}
	logger.Printf("listening on UDP %d (IKE) and %d (NAT-T)", ikePort, nattPort)

	// Each reply leaves from the address its peer reached (#2451).
	d := NewDaemon(withPktinfo(ike), withPktinfo(natt), OpenTUN)
	d.log = logger
	d.Apply(cfg)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()

	tk := time.NewTicker(2 * time.Second)
	defer tk.Stop()
	for {
		select {
		case err := <-done:
			writeState(*statePath, d.State(), logger)
			if err != nil {
				logger.Fatalf("%v", err)
			}
			return
		case <-tk.C:
			b, c, err := readConfig(*configPath)
			switch {
			case err != nil:
				if !bytes.Equal(b, raw) {
					logger.Printf("config: %v (keeping the previous one)", err)
					raw = b
				}
			case !bytes.Equal(b, raw):
				if (c.IKEPort > 0 && c.IKEPort != ikePort) || (c.NATTPort > 0 && c.NATTPort != nattPort) {
					logger.Printf("config: a port change takes effect at the next restart")
				}
				raw = b
				d.Apply(c)
			}
			writeState(*statePath, d.State(), logger)
		}
	}
}

// readConfig reads and parses the config file; a missing file is an
// empty config (its raw content is then nil).
func readConfig(path string) ([]byte, Config, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, Config{}, nil
	}
	if err != nil {
		return nil, Config{}, err
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return b, Config{}, fmt.Errorf("%s: %w", path, err)
	}
	return b, c, nil
}

// writeState writes the state file through a temporary file and a
// rename, so readers never see a partial file.
func writeState(path string, s State, logger *log.Logger) {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		logger.Printf("state: %v", err)
		return
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		logger.Printf("state: %v", err)
		return
	}
	f, err := os.CreateTemp(dir, ".state-*.json")
	if err != nil {
		logger.Printf("state: %v", err)
		return
	}
	_, werr := f.Write(append(b, '\n'))
	cerr := f.Close()
	if werr != nil || cerr != nil {
		os.Remove(f.Name())
		logger.Printf("state: writing %s failed", f.Name())
		return
	}
	if err := os.Rename(f.Name(), path); err != nil {
		os.Remove(f.Name())
		logger.Printf("state: %v", err)
	}
}

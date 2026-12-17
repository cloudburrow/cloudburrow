package main

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/netfwd"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
	"github.com/cloudburrow/cloudburrow/internal/service/redisadmin"
)

var _ redisadmin.NodeRetirer = (*memorystoreProvisioner)(nil)

// Retire implements redisadmin.NodeRetirer (#3109): a replaced cluster
// node's server is removed, as Remove does, and for drain its host
// address, every family its tunnel listened on, carries each connection
// to the same family's address of to's tunnel, as Memorystore keeps a
// replaced node "around for a certain drain period" redirecting its
// clients (redisadmin/clusterdrain.go). The tunnel is stopped and the
// address listened on again at once, so a client finds it refusing for
// no more than that moment; the server is deleted only then.
//
// Its in-cluster address, its Service's cluster IP, which the node
// announced to in-cluster clients, drains too (#3112): the Service is
// kept, and selects to's pod at to's port for drain, before the node's
// pod is deleted, so it never refuses; it is deleted when the drain ends.
func (p *memorystoreProvisioner) Retire(ctx context.Context, server, to string, drain time.Duration) error {
	p.mu.Lock()
	f := p.tunnels[server]
	delete(p.tunnels, server)
	v6 := p.byFamily() && p.clusterIPs[server] != ""
	toPort := tunnelPort(p.tunnels[to])
	p.mu.Unlock()
	var addrs []string
	port := 0
	if f != nil {
		port = tunnelPort(f)
		if a := f.HostAddr(); a != "" {
			addrs = append(addrs, a)
			if _, ps, err := net.SplitHostPort(a); err == nil && v6 {
				addrs = append(addrs, net.JoinHostPort("::1", ps))
			}
		}
		_ = f.Stop(ctx)
	}
	if len(addrs) > 0 {
		p.drainTo(server, to, addrs, drain)
	}
	kept := false
	if port != 0 && toPort != 0 {
		if err := p.drainService(ctx, server, to, toPort, time.Now().Add(drain)); err != nil {
			log.Printf("memorystore: %s: drain: its Service is deleted at once: %v", server, err)
		} else {
			kept = true
		}
	}
	return p.removeServer(ctx, server, true, kept)
}

// tunnelPort is f's host port, the node's port in the cluster as on the
// host (StartClusterNode); 0 without f.
func tunnelPort(f *netfwd.Forwarder) int {
	if f == nil {
		return 0
	}
	_, ps, err := net.SplitHostPort(f.HostAddr())
	if err != nil {
		return 0
	}
	port, _ := strconv.Atoi(ps)
	return port
}

// The labels of a replaced node's Service while it drains (#3112): its
// instance's, and the drain's end, in Unix seconds, so the run after this
// one, should this one end first, deletes it (tidyDrains).
const (
	drainUntilLabel    = "cloudburrow.dev/memorystore-drain-until"
	drainInstanceLabel = "cloudburrow.dev/instance"
)

// serviceDrain is a replaced node's Service draining to the node to.
type serviceDrain struct {
	to   string
	stop chan struct{}
}

// drainService points server's Service at to's pod, at port, to's port,
// until until, then deletes it (#3112). A Service that drains to server
// itself is pointed at to as well, to drain until its own end.
func (p *memorystoreProvisioner) drainService(ctx context.Context, server, to string, port int, until time.Time) error {
	select {
	case <-p.ready:
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := p.pointService(ctx, server, to, port, until); err != nil {
		return err
	}
	p.mu.Lock()
	var chained []string
	for old, d := range p.drains {
		if d.to == server {
			chained = append(chained, old)
		}
	}
	p.mu.Unlock()
	for _, old := range chained {
		// Its end stays the one its labels name; only its node changes.
		if err := p.repointService(ctx, old, to, port); err != nil {
			log.Printf("memorystore: %s: drain: its Service is deleted, as %s it led to goes: %v", old, server, err)
			p.endDrain(old)
			continue
		}
		p.mu.Lock()
		if d := p.drains[old]; d != nil {
			d.to = to
		}
		p.mu.Unlock()
	}
	p.watchDrain(server, to, until)
	log.Printf("memorystore: %s: replaced; its Service leads to %s until %s (drain)", server, to, until.Format(time.RFC3339))
	return nil
}

// pointService patches server's Service to select to's pod, at port, and
// labels it with its instance and the drain's end.
func (p *memorystoreProvisioner) pointService(ctx context.Context, server, to string, port int, until time.Time) error {
	patch, err := json.Marshal([]map[string]any{
		{"op": "replace", "path": "/spec/selector", "value": map[string]string{"app": to}},
		{"op": "replace", "path": "/spec/ports/0/targetPort", "value": port},
		{"op": "add", "path": "/metadata/labels/" + jsonPointerEscape(drainInstanceLabel), "value": p.cfg.Name},
		{"op": "add", "path": "/metadata/labels/" + jsonPointerEscape(drainUntilLabel), "value": strconv.FormatInt(until.Unix(), 10)},
	})
	if err != nil {
		return err
	}
	_, err = p.installer.Kubectl(ctx, "-n", p.cfg.Cluster.Namespace, "patch", "service/"+server, "--type=json", "-p", string(patch))
	return err
}

// repointService patches a draining Service to select to's pod, at port.
func (p *memorystoreProvisioner) repointService(ctx context.Context, server, to string, port int) error {
	patch, err := json.Marshal([]map[string]any{
		{"op": "replace", "path": "/spec/selector", "value": map[string]string{"app": to}},
		{"op": "replace", "path": "/spec/ports/0/targetPort", "value": port},
	})
	if err != nil {
		return err
	}
	_, err = p.installer.Kubectl(ctx, "-n", p.cfg.Cluster.Namespace, "patch", "service/"+server, "--type=json", "-p", string(patch))
	return err
}

// jsonPointerEscape escapes s as a JSON Pointer's reference token.
func jsonPointerEscape(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "~", "~0"), "/", "~1")
}

// watchDrain records server's Service draining to to, and deletes it at
// until, or when endDrain ends it first. As this run stops, it is left to
// the next run's tidy. It takes over a drain of server recorded before.
func (p *memorystoreProvisioner) watchDrain(server, to string, until time.Time) {
	d := &serviceDrain{to: to, stop: make(chan struct{})}
	p.mu.Lock()
	if p.drains == nil {
		p.drains = map[string]*serviceDrain{}
	}
	if prev := p.drains[server]; prev != nil {
		close(prev.stop)
	}
	p.drains[server] = d
	p.mu.Unlock()
	go func() {
		t := time.NewTimer(time.Until(until))
		defer t.Stop()
		select {
		case <-t.C:
		case <-d.stop:
		case <-p.bg.Done():
			return
		}
		// A drain that a later one of the same Service took over
		// (tidyDrains) leaves the Service to that one.
		p.mu.Lock()
		cur := p.drains[server]
		if cur == d {
			delete(p.drains, server)
		}
		p.mu.Unlock()
		if cur != nil && cur != d {
			return
		}
		p.deleteDrained(server)
	}()
}

// endDrain ends server's Service's drain now: it is deleted.
func (p *memorystoreProvisioner) endDrain(server string) {
	p.mu.Lock()
	d := p.drains[server]
	delete(p.drains, server)
	p.mu.Unlock()
	if d != nil {
		close(d.stop)
	}
}

// endDrainsTo ends the drains of the Services that lead to server, which
// goes without a node to drain to (an instance deleted or suspended).
func (p *memorystoreProvisioner) endDrainsTo(server string) {
	p.mu.Lock()
	var ends []string
	for old, d := range p.drains {
		if d.to == server {
			ends = append(ends, old)
		}
	}
	p.mu.Unlock()
	for _, old := range ends {
		p.endDrain(old)
	}
}

// deleteDrained deletes a drained Service.
func (p *memorystoreProvisioner) deleteDrained(server string) {
	ctx, cancel := context.WithTimeout(p.bg, time.Minute)
	defer cancel()
	if _, err := p.installer.Kubectl(ctx, "-n", p.cfg.Cluster.Namespace, "delete", "service/"+server,
		"--ignore-not-found", "--wait=false"); err != nil {
		log.Printf("memorystore: %s: drain ended: delete its Service: %v", server, err)
		return
	}
	log.Printf("memorystore: %s: drain ended; its Service is deleted", server)
}

// tidyDrains deletes the Services a drain had kept when the last run
// ended (#3112), or keeps one until its drain ends while the node it
// leads to is kept: the run that started the drain is not there to end
// it.
func (p *memorystoreProvisioner) tidyDrains(ctx context.Context, kept map[string]bool) {
	out, err := p.installer.Kubectl(ctx, "-n", p.cfg.Cluster.Namespace, "get", "services",
		"-l", drainInstanceLabel+"="+p.cfg.Name+","+drainUntilLabel, "-o", "json")
	if err != nil {
		log.Printf("memorystore: drained Services: %v", err)
		return
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name   string            `json:"name"`
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
			Spec struct {
				Selector map[string]string `json:"selector"`
			} `json:"spec"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		log.Printf("memorystore: drained Services: %v", err)
		return
	}
	for _, it := range list.Items {
		name, to := it.Metadata.Name, it.Spec.Selector["app"]
		secs, err := strconv.ParseInt(it.Metadata.Labels[drainUntilLabel], 10, 64)
		if until := time.Unix(secs, 0); err == nil && until.After(time.Now()) && kept[to] {
			p.watchDrain(name, to, until)
			continue
		}
		p.deleteDrained(name)
	}
}

// drainTo listens on addrs, server's tunnel's addresses, and for drain
// copies each connection to to's tunnel at the address of the same host
// (127.0.0.1 or ::1): the family a node announces its peers in follows
// the one a client came in over. The listeners close after drain, or as
// the instance stops; a connection carried then is closed with them.
func (p *memorystoreProvisioner) drainTo(server, to string, addrs []string, drain time.Duration) {
	_, ps, _ := net.SplitHostPort(addrs[0])
	port, _ := strconv.Atoi(ps)
	// The port is the instance's, from its range (ReserveKept, when the
	// node started): the stopped tunnel gave it back to the range, so it
	// is claimed again at once, and kept from anything else the range
	// hands out until the drain ends, when it is freed.
	claimed := port != 0 && portrange.Claim(port)
	var lns []net.Listener
	for _, a := range addrs {
		ln, err := listenAgain(a)
		if err != nil {
			log.Printf("memorystore: %s: drain: no listener on %s: %v", server, a, err)
			continue
		}
		lns = append(lns, ln)
	}
	if len(lns) == 0 {
		if claimed {
			portrange.Free(port)
		}
		return
	}
	ctx, cancel := context.WithTimeout(p.bg, drain)
	var mu sync.Mutex
	conns := map[net.Conn]bool{}
	track := func(on bool, cs ...net.Conn) bool {
		mu.Lock()
		defer mu.Unlock()
		if on && ctx.Err() != nil {
			return false
		}
		for _, c := range cs {
			if on {
				conns[c] = true
			} else {
				delete(conns, c)
			}
		}
		return true
	}
	var wg sync.WaitGroup
	for _, ln := range lns {
		wg.Add(1)
		go func(ln net.Listener) {
			defer wg.Done()
			host, _, _ := net.SplitHostPort(ln.Addr().String())
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go p.carryDrained(c, host, to, track)
			}
		}(ln)
	}
	go func() {
		<-ctx.Done()
		cancel()
		for _, ln := range lns {
			_ = ln.Close()
		}
		wg.Wait()
		mu.Lock()
		for c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
		if claimed {
			portrange.Free(port)
		}
	}()
	log.Printf("memorystore: %s: replaced; its address leads to %s for %s (drain)", server, to, drain)
}

// carryDrained copies c to to's tunnel at host, both ways, until either
// side ends; track keeps both connections closable when the drain ends.
func (p *memorystoreProvisioner) carryDrained(c net.Conn, host, to string, track func(bool, ...net.Conn) bool) {
	defer c.Close()
	p.mu.Lock()
	f := p.tunnels[to]
	p.mu.Unlock()
	if f == nil {
		return
	}
	_, port, err := net.SplitHostPort(f.HostAddr())
	if err != nil {
		return
	}
	up, err := net.DialTimeout("tcp", net.JoinHostPort(host, port), 5*time.Second)
	if err != nil {
		return
	}
	defer up.Close()
	if !track(true, c, up) {
		return
	}
	defer track(false, c, up)
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(up, c); done <- struct{}{} }()
	go func() { _, _ = io.Copy(c, up); done <- struct{}{} }()
	<-done
}

// listenAgain listens on addr, which a tunnel that has just stopped held:
// its listener may take a moment to close. Its port is fixed, the range's
// (drainTo claims it), so portrange.Listen binds it as it is.
func listenAgain(addr string) (net.Listener, error) {
	for i := 0; ; i++ {
		ln, err := portrange.Listen("tcp", addr)
		if err == nil || i == 40 {
			return ln, err
		}
		time.Sleep(25 * time.Millisecond)
	}
}

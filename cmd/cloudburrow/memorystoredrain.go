package main

import (
	"context"
	"io"
	"log"
	"net"
	"strconv"
	"sync"
	"time"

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
func (p *memorystoreProvisioner) Retire(ctx context.Context, server, to string, drain time.Duration) error {
	p.mu.Lock()
	f := p.tunnels[server]
	delete(p.tunnels, server)
	v6 := p.byFamily() && p.clusterIPs[server] != ""
	p.mu.Unlock()
	var addrs []string
	if f != nil {
		if a := f.HostAddr(); a != "" {
			addrs = append(addrs, a)
			if _, port, err := net.SplitHostPort(a); err == nil && v6 {
				addrs = append(addrs, net.JoinHostPort("::1", port))
			}
		}
		_ = f.Stop(ctx)
	}
	if len(addrs) > 0 {
		p.drainTo(server, to, addrs, drain)
	}
	return p.remove(ctx, server, true)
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

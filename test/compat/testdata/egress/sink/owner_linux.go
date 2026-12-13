package main

import (
	"bufio"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A refusal from one of the node's own addresses (#2756) is a process of
// the node's, not a pod the watch can name from containerd: the sink names
// the process that holds the packet's source port, as gocage names the
// process behind each of its EGRESS lines. The socket is looked up in the
// network namespace's socket tables (/proc/net/tcp, udp and their IPv6
// twins) by its local port, and its inode among the open files of every
// process in the node's PID namespace, which holds the node's systemd
// units and every pod's processes:
//
//	process kubelet[812]          the process (comm[pid]) that holds the socket
//	process outside the node      a socket in the node's network namespace that
//	                              no process of the node holds: Docker's
//	                              embedded resolver, which forwards a name it
//	                              does not know to the host's upstream server
//	                              from inside the container's namespace
//	process ? (socket closed)     a socket gone before the packet was read
//
// An ICMP error (port unreachable, time exceeded) is the kernel's, and is
// said so without a lookup (parseRefused).

// localAddrs are the node's own addresses, read again every 10 s.
var localAddrs struct {
	mu    sync.Mutex
	addrs map[netip.Addr]bool
	read  time.Time
}

func isLocal(a netip.Addr) bool {
	localAddrs.mu.Lock()
	defer localAddrs.mu.Unlock()
	if time.Since(localAddrs.read) > 10*time.Second {
		localAddrs.read = time.Now()
		localAddrs.addrs = map[netip.Addr]bool{}
		if as, err := net.InterfaceAddrs(); err == nil {
			for _, x := range as {
				if p, err := netip.ParsePrefix(x.String()); err == nil {
					localAddrs.addrs[p.Addr().Unmap()] = true
				}
			}
		}
	}
	return localAddrs.addrs[a.Unmap()]
}

// owners caches socketOwner's answers for a few seconds: a flood of one
// socket's packets is looked up once.
var owners struct {
	mu sync.Mutex
	m  map[string]ownerEntry
}

type ownerEntry struct {
	who string
	at  time.Time
}

// ownerOf names the process of the node that sent a refused tcp or udp
// packet from src:sport, or "" when src is not the node's own address (a
// pod's, which the watch names).
func ownerOf(proto string, src netip.Addr, sport uint16) string {
	if (proto != "tcp" && proto != "udp") || sport == 0 || !isLocal(src) {
		return ""
	}
	key := fmt.Sprintf("%s/%d", proto, sport)
	owners.mu.Lock()
	if owners.m == nil {
		owners.m = map[string]ownerEntry{}
	}
	if e, ok := owners.m[key]; ok && time.Since(e.at) < 5*time.Second {
		owners.mu.Unlock()
		return e.who
	}
	owners.mu.Unlock()
	who := socketOwner("/proc", proto, sport)
	owners.mu.Lock()
	owners.m[key] = ownerEntry{who, time.Now()}
	owners.mu.Unlock()
	return who
}

// socketOwner looks the socket of local port sport up under the proc
// file system at root.
func socketOwner(root, proto string, sport uint16) string {
	inodes := map[string]bool{}
	for _, f := range []string{proto, proto + "6"} {
		for _, ino := range socketInodes(filepath.Join(root, "net", f), sport) {
			inodes[ino] = true
		}
	}
	if len(inodes) == 0 {
		return "process ? (socket closed)"
	}
	procs, _ := os.ReadDir(root)
	for _, p := range procs {
		pid := p.Name()
		if _, err := strconv.Atoi(pid); err != nil {
			continue
		}
		fds, _ := os.ReadDir(filepath.Join(root, pid, "fd"))
		for _, fd := range fds {
			l, err := os.Readlink(filepath.Join(root, pid, "fd", fd.Name()))
			if err != nil || !strings.HasPrefix(l, "socket:[") {
				continue
			}
			if inodes[strings.TrimSuffix(strings.TrimPrefix(l, "socket:["), "]")] {
				comm, _ := os.ReadFile(filepath.Join(root, pid, "comm"))
				c := strings.TrimSpace(string(comm))
				if c == "" {
					c = "?"
				}
				return "process " + strings.ReplaceAll(c, " ", "_") + "[" + pid + "]"
			}
		}
	}
	return "process outside the node"
}

// socketInodes are the inodes of a /proc/net socket table's sockets whose
// local port is port.
func socketInodes(table string, port uint16) []string {
	f, err := os.Open(table)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	sc.Scan() // the header
	for sc.Scan() {
		// sl local_address rem_address st tx_queue:rx_queue tr:tm->when retrnsmt uid timeout inode
		fl := strings.Fields(sc.Text())
		if len(fl) < 10 {
			continue
		}
		_, hexPort, ok := strings.Cut(fl[1], ":")
		if !ok {
			continue
		}
		if p, err := strconv.ParseUint(hexPort, 16, 16); err == nil && uint16(p) == port && fl[9] != "0" {
			out = append(out, fl[9])
		}
	}
	return out
}

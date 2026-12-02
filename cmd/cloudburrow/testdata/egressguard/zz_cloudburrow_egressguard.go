package net

import (
	"context"
	"errors"
	"os"
	"runtime"
	"strings"
	"sync"
)

var errCloudBurrowEgress = errors.New("refused by the CloudBurrow egress guard: not loopback")

func init() {
	path := os.Getenv("CLOUDBURROW_EGRESS_LOG")
	if path == "" {
		return
	}
	var mu sync.Mutex
	record := func(what string) {
		buf := make([]byte, 16<<10)
		buf = buf[:runtime.Stack(buf, false)]
		mu.Lock()
		defer mu.Unlock()
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return
		}
		defer f.Close()
		f.WriteString("EGRESS pid " + cloudBurrowDecimal(os.Getpid()) + ": " + what + "\n" + string(buf) + "\n\n")
	}
	testHookDialTCP = func(ctx context.Context, network string, laddr, raddr *TCPAddr) (*TCPConn, error) {
		if raddr == nil || !raddr.IP.IsLoopback() {
			record("dial " + network + " " + raddr.String())
			return nil, &OpError{Op: "dial", Net: network, Addr: raddr, Err: errCloudBurrowEgress}
		}
		sd := &sysDialer{network: network, address: raddr.String()}
		return sd.doDialTCP(ctx, laddr, raddr)
	}
	lookup := testHookLookupIP
	testHookLookupIP = func(ctx context.Context, fn func(context.Context, string, string) ([]IPAddr, error), network, host string) ([]IPAddr, error) {
		h := strings.TrimSuffix(strings.ToLower(host), ".")
		if h != "localhost" && !strings.HasSuffix(h, ".localhost") && ParseIP(h) == nil {
			record("lookup " + host)
			return nil, &DNSError{Err: errCloudBurrowEgress.Error(), Name: host, IsNotFound: true}
		}
		return lookup(ctx, fn, network, host)
	}
}

func cloudBurrowDecimal(n int) string {
	if n <= 0 {
		return "0"
	}
	var b []byte
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}

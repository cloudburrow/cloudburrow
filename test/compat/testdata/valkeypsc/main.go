// Command valkeypsc runs inside a Compute Engine VM (#2543) and connects
// to a Memorystore for Valkey instance at one of its Private Service
// Connect auto-created endpoints, as an application on the consumer
// network does, with a Valkey/Redis client (go-redis): -cluster through a
// cluster client started at the discovery endpoint (CLUSTER mode), else
// a plain client. With -set it writes KEY=VALUE; with -get it reads KEY
// until it is VALUE (a reader endpoint's replica catches up), each within
// -wait. It prints OK, or FAIL with the error.
//
// It talks only to the address it is given: never to Google.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

func main() {
	addr := flag.String("addr", "", "the endpoint, HOST:PORT ([IPv6]:PORT)")
	cluster := flag.Bool("cluster", false, "a cluster client (CLUSTER mode's discovery endpoint)")
	set := flag.String("set", "", "KEY=VALUE to write")
	get := flag.String("get", "", "KEY=VALUE to read")
	wait := flag.Duration("wait", time.Minute, "how long to try")
	flag.Parse()
	if *addr == "" {
		fail(fmt.Errorf("-addr is required"))
	}
	ctx, cancel := context.WithTimeout(context.Background(), *wait)
	defer cancel()
	// The client's own retry log would mix with the one result line;
	// the error, if it fails, is printed after FAIL.
	redis.SetLogger(quiet{})
	var c redis.UniversalClient
	if *cluster {
		c = redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{*addr}, DialTimeout: 5 * time.Second})
	} else {
		c = redis.NewClient(&redis.Options{Addr: *addr, DialTimeout: 5 * time.Second})
	}
	defer c.Close()
	try := func(f func() error) {
		var err error
		for {
			if err = f(); err == nil {
				return
			}
			select {
			case <-ctx.Done():
				fail(err)
			case <-time.After(time.Second):
			}
		}
	}
	if k, v, ok := strings.Cut(*set, "="); ok {
		try(func() error { return c.Set(ctx, k, v, 0).Err() })
	}
	if k, v, ok := strings.Cut(*get, "="); ok {
		try(func() error {
			got, err := c.Get(ctx, k).Result()
			if err == nil && got != v {
				err = fmt.Errorf("GET %s = %q, want %q", k, got, v)
			}
			return err
		})
	}
	fmt.Println("OK")
}

func fail(err error) {
	fmt.Println("FAIL", err)
	os.Exit(1)
}

// quiet drops go-redis's log.
type quiet struct{}

func (quiet) Printf(context.Context, string, ...interface{}) {}

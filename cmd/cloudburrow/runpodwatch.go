package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
)

// The instance cluster's pods without VPC egress, kept current between
// syncs of Cloud Run's pods (#2992).
//
// Cloud DNS answers a pod it knows has no VPC egress at once, without
// syncing (#2990). A sync's list alone left a window: a pod without VPC
// egress is deleted, and a Cloud Run pod with Direct VPC egress or a
// connector is given its address before the next sync, so Cloud DNS took
// the new pod for the old one and did not answer the private zones of its
// network. On Google a revision with VPC egress resolves them from its
// first request (run/docs/configuring/vpc-direct-vpc).
//
// So the first sync's list seeds the addresses, and a watch of the
// cluster's pods from that list's resourceVersion keeps them, as a
// client-go informer does: a pod's address is forgotten when the pod is
// marked for deletion, is deleted or is done (Succeeded or Failed), and
// an address another pod is given is the other pod's. A pod's deletion
// is written to the API before its kubelet stops it and frees its
// address, so the watch sees it before any other pod can be given that
// address. While no watch runs (before the first sync, or after the
// watch failed until the next sync starts it again) each sync's list
// replaces the addresses, as before.

// watchedPod is what is read of a pod, in a list or a watch event.
type watchedPod struct {
	Metadata struct {
		Name              string            `json:"name"`
		UID               string            `json:"uid"`
		ResourceVersion   string            `json:"resourceVersion"`
		DeletionTimestamp *string           `json:"deletionTimestamp"`
		Labels            map[string]string `json:"labels"`
		Annotations       map[string]string `json:"annotations"`
	} `json:"metadata"`
	Status struct {
		Phase string `json:"phase"`
		PodIP string `json:"podIP"`
	} `json:"status"`
}

// live is whether the pod still holds its address: not marked for
// deletion and not done.
func (p *watchedPod) live() bool {
	return p.Metadata.DeletionTimestamp == nil && p.Status.Phase != "Succeeded" && p.Status.Phase != "Failed"
}

// plainAddress is the pod's address when it is a live pod without VPC
// egress.
func (p *watchedPod) plainAddress() (string, bool) {
	if p.Status.PodIP == "" || !p.live() || p.Metadata.Annotations["cloudburrow.dev/vpc-egress"] != "" {
		return "", false
	}
	return p.Status.PodIP, true
}

// listedPlainPods takes a sync's list of the pods without VPC egress: it
// replaces Cloud DNS's when no pod watch keeps them, and starts the watch
// from the list's resourceVersion.
func (e *runVPCEgress) listedPlainPods(plain map[string]string, rv string) {
	c := e.svc.cloudDNS
	if !c.seedPlainPods(plain) || rv == "" || e.ctx == nil {
		return
	}
	c.setPodWatch(true)
	go func() {
		err := e.watchPlainPods(e.ctx, rv)
		if err != nil && e.ctx.Err() == nil {
			fmt.Println("cloudburrow: Cloud Run pod watch:", err)
		}
	}()
}

// watchPlainPods applies the cluster's pod watch events from rv to Cloud
// DNS's pods without VPC egress until ctx ends or the watch fails. A watch
// the API ends (its request timeout) is started again from the last
// resourceVersion it gave, so no event is missed; on a failure the pods
// are left to the next sync's list, which starts a new watch.
func (e *runVPCEgress) watchPlainPods(ctx context.Context, rv string) error {
	c := e.svc.cloudDNS
	defer c.setPodWatch(false)
	open := e.watchPods
	if open == nil {
		open = func(ctx context.Context, rv string) (io.ReadCloser, func() error, error) {
			return e.svc.vms.installer.KubectlStream(ctx, "get", "--raw",
				"/api/v1/pods?watch=1&allowWatchBookmarks=true&resourceVersion="+url.QueryEscape(rv), "--request-timeout=0")
		}
	}
	for ctx.Err() == nil {
		out, wait, err := open(ctx, rv)
		if err != nil {
			return err
		}
		next, rerr := readPodWatch(out, c.podEvent)
		_ = out.Close()
		werr := wait()
		if next != "" {
			rv = next
		}
		if rerr != nil {
			return rerr
		}
		if werr != nil {
			return werr
		}
	}
	return ctx.Err()
}

// errPodWatch is an ERROR event: the resourceVersion is too old (410), or
// the watch failed otherwise.
var errPodWatch = errors.New("the pod watch failed")

// readPodWatch applies each pod watch event in r to apply (podEvent) and
// is the last resourceVersion seen; an ERROR event is errPodWatch.
func readPodWatch(r io.Reader, apply func(uid, ip string, plain bool)) (string, error) {
	dec := json.NewDecoder(r)
	rv := ""
	for {
		var ev struct {
			Type   string          `json:"type"`
			Object json.RawMessage `json:"object"`
		}
		if err := dec.Decode(&ev); err != nil {
			if errors.Is(err, io.EOF) {
				return rv, nil
			}
			return rv, err
		}
		if ev.Type == "ERROR" {
			return rv, fmt.Errorf("%w: %s", errPodWatch, ev.Object)
		}
		var p watchedPod
		if err := json.Unmarshal(ev.Object, &p); err != nil {
			return rv, err
		}
		if p.Metadata.ResourceVersion != "" {
			rv = p.Metadata.ResourceVersion
		}
		switch ev.Type {
		case "ADDED", "MODIFIED":
			if ip, ok := p.plainAddress(); ok {
				apply(p.Metadata.UID, ip, true)
			} else if p.live() {
				// A pod with VPC egress, or one without an address yet.
				apply(p.Metadata.UID, p.Status.PodIP, false)
			} else {
				apply(p.Metadata.UID, "", false)
			}
		case "DELETED":
			apply(p.Metadata.UID, "", false)
		}
	}
}

// seedPlainPods replaces the pods without VPC egress with a sync's list
// unless a pod watch keeps them, and is whether it did.
func (c *cloudDNS) seedPlainPods(plain map[string]string) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.podWatch {
		return false
	}
	c.plainPods, c.plainUIDs = plain, make(map[string]string, len(plain))
	for ip, uid := range plain {
		c.plainUIDs[uid] = ip
	}
	return true
}

// setPodWatch is whether a pod watch keeps the pods without VPC egress.
func (c *cloudDNS) setPodWatch(on bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.podWatch = on
	c.mu.Unlock()
}

// podEvent is what the pod watch saw of pod uid: that it has ip and no VPC
// egress (plain), that it has ip with VPC egress, or (ip "") that it has
// no address, or none any more. The pod's earlier address is forgotten,
// and an address that is now another pod's is that pod's.
func (c *cloudDNS) podEvent(uid, ip string, plain bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.plainPods == nil {
		c.plainPods, c.plainUIDs = map[string]string{}, map[string]string{}
	}
	if old, ok := c.plainUIDs[uid]; ok {
		delete(c.plainUIDs, uid)
		if c.plainPods[old] == uid {
			delete(c.plainPods, old)
		}
	}
	if ip == "" {
		return
	}
	if other, ok := c.plainPods[ip]; ok {
		delete(c.plainPods, ip)
		if c.plainUIDs[other] == ip {
			delete(c.plainUIDs, other)
		}
	}
	if plain {
		c.plainPods[ip], c.plainUIDs[uid] = uid, ip
	}
}

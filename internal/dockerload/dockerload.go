// Package dockerload loads an image tarball into Docker (`docker load`)
// safely when several callers load the same image at once.
//
// Two hyperparameter tuning trials of one Agent Platform job run the same
// image, so both loaded it from the instance's Artifact Registry at the
// same moment. With Docker's containerd image store the second `docker
// load` failed with "AlreadyExists: image ...: already exists" and its
// trial failed (#3354); Google runs parallel trials of one image without
// error. Load lets one load of an image run at a time in this process, and
// a caller that waited finds the image there and loads nothing. A load
// that another process raced (another instance on the same Docker) and
// that failed only because the image now exists counts as loaded.
package dockerload

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/cloudburrow/cloudburrow/internal/hostdocker"
	"github.com/cloudburrow/cloudburrow/internal/procpipe"
)

// lock is one image's turn to load: a slot whose holder loads it, and the
// number of callers holding or waiting for the slot.
type lock struct {
	slot    chan struct{}
	callers int
}

var (
	mu    sync.Mutex
	locks = map[string]*lock{}
)

// acquire waits for key's turn, or for ctx to be done. release ends the
// turn.
func acquire(ctx context.Context, key string) (release func(), err error) {
	mu.Lock()
	l := locks[key]
	if l == nil {
		l = &lock{slot: make(chan struct{}, 1)}
		locks[key] = l
	}
	l.callers++
	mu.Unlock()
	leave := func() {
		mu.Lock()
		if l.callers--; l.callers == 0 {
			delete(locks, key)
		}
		mu.Unlock()
	}
	select {
	case l.slot <- struct{}{}:
		return func() { <-l.slot; leave() }, nil
	case <-ctx.Done():
		leave()
		return nil, ctx.Err()
	}
}

// Present reports whether ref is in bin's Docker.
func Present(ctx context.Context, bin, ref string) bool {
	return hostdocker.CommandContext(ctx, bin, "image", "inspect", "--format", "{{.Id}}", ref).Run() == nil
}

// Load makes sure ref is in bin's Docker: unless it is there already, it
// runs `bin load` with what write writes (a tarball of ref) as its input.
// Loads of one ref through one bin run one at a time; one that waited for
// another finds ref there and returns nil without loading. A load that
// fails because ref already exists (another process loaded it meanwhile)
// returns nil when ref is there.
//
// When ctx is done Load returns ctx.Err(); a failed load's error carries
// what docker load printed. When docker load ends before the tarball does,
// write fails rather than blocking (procpipe.Feed, #3088).
func Load(ctx context.Context, bin, ref string, write func(io.Writer) error) error {
	release, err := acquire(ctx, bin+"\x00"+ref)
	if err != nil {
		return err
	}
	defer release()
	if Present(ctx, bin, ref) {
		return nil
	}
	cmd := hostdocker.CommandContext(ctx, bin, "load")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	werr, err := procpipe.Feed(cmd, write)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		msg := strings.TrimSpace(out.String())
		if strings.Contains(msg, "already exists") && Present(ctx, bin, ref) {
			return nil
		}
		return fmt.Errorf("%v: %s", err, msg)
	}
	return werr
}

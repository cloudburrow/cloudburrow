// Package metadatawait waits for the metadata server to answer a pod
// (`cloudburrow-storage wait-metadata`): the init container of a Cloud
// Storage FUSE mounter (#3452).
//
// When an instance starts again, the kubelet starts the pods of before some
// seconds before `up` serves 169.254.169.254 on the node. Google's auth
// library, as gcsfuse links it, asks for the credentials' universe domain
// once, waits a second for the answer and keeps a failure for the life of
// the process, so a gcsfuse started in those seconds never mounted its
// bucket, and its workload wrote to the node's own disk instead.
package metadatawait

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// ErrUsage is a command line Run does not take; it has said so.
var ErrUsage = errors.New("usage")

// poll is how long Run waits between two requests, and attempt how long
// for one answer.
const (
	poll    = 200 * time.Millisecond
	attempt = 2 * time.Second
)

// Run waits until the metadata server at args[0] (a host, with a port or
// without) answers the request gcsfuse's credentials begin with, or ctx
// ends.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) != 1 || args[0] == "" || strings.HasPrefix(args[0], "-") {
		fmt.Fprintln(stderr, "usage: cloudburrow-storage wait-metadata <host>")
		return ErrUsage
	}
	url := "http://" + args[0] + "/computeMetadata/v1/universe/universe-domain"
	// No proxy, and no connection kept from one try to the next.
	client := &http.Client{Timeout: attempt, Transport: &http.Transport{DisableKeepAlives: true}}
	start := time.Now()
	last := ""
	for {
		err := ask(ctx, client, url)
		if err == nil {
			fmt.Fprintf(stdout, "the metadata server at %s answers, after %s\n", args[0], time.Since(start).Round(time.Millisecond))
			return nil
		}
		if msg := err.Error(); msg != last && ctx.Err() == nil {
			fmt.Fprintln(stdout, "waiting for the metadata server:", msg)
			last = msg
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the metadata server at %s did not answer: %w", args[0], err)
		case <-time.After(poll):
		}
	}
}

func ask(ctx context.Context, client *http.Client, url string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Metadata-Flavor") != "Google" {
		return fmt.Errorf("status %d, Metadata-Flavor %q", resp.StatusCode, resp.Header.Get("Metadata-Flavor"))
	}
	return nil
}

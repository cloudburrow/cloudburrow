package pubsubfront

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/apiauth"
	"github.com/cloudburrow/cloudburrow/internal/apienable"
	"github.com/cloudburrow/cloudburrow/internal/faultgate"
	"github.com/cloudburrow/cloudburrow/internal/iamcheck"
	"github.com/cloudburrow/cloudburrow/internal/orgpolicy"
)

// ErrUsage means the arguments were refused; the reason has been written.
var ErrUsage = errors.New("usage")

// Run serves the front with the flags of `cloudburrow-storage pubsub-front`
// until ctx ends.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("pubsub-front", flag.ContinueOnError)
	fs.SetOutput(stderr)
	listen := fs.String("listen", "0.0.0.0:8085", "address the front serves Pub/Sub on")
	upstream := fs.String("upstream", "127.0.0.1:8086", "the Pub/Sub emulator's address")
	interval := fs.Duration("sweep-interval", 30*time.Second, "how often idle subscriptions are looked for")
	relay := fs.String("push-relay", "", "loopback address the push relay serves the emulator's pushes on, "+
		"such as 127.0.0.1:8087; empty: no relay, and push subscriptions never expire")
	stateFile := fs.String("state-file", "", "file the front keeps the expiration policies and labels updates set, its clock and "+
		"each subscription's activity in, and the emulator's definitions it creates again after an emulator restart (#1608), "+
		"restored when it starts (#898); empty: kept in memory only")
	bigquery := fs.String("bigquery", "", "base URL of the instance's BigQuery, which BigQuery subscriptions write to (#1874); empty: not served")
	bigqueryStorage := fs.String("bigquery-storage", "", "host:port of the instance's BigQuery Storage API (gRPC), which BigQuery subscriptions write change data capture to (#1999); empty: not served")
	storage := fs.String("storage", "", "base URL of the instance's Cloud Storage, which Cloud Storage subscriptions write to (#1874); empty: not served")
	kms := fs.String("kms", "", "base URL of the instance's Cloud KMS, which CMEK topics' keys are checked against (#1874); empty: not served")
	resourceManager := fs.String("resourcemanager", "", "http://host:port of the host's Resource Manager, asked for organization policies whatever --iam-check (what `up` passes, #1890)")
	pushTokenKey := fs.String("push-token-key", "", "the key the host's push token endpoint at --resourcemanager is called with, "+
		"so pushes of a subscription with an OIDC token carry one (#2341); empty: such pushes fail")
	iamCheck := fs.String("iam-check", "", "http://host:port of the host's IAM evaluator, which checks each call's caller when set (what `up --iam-enforcement=on` passes, #1879)")
	if err := fs.Parse(args); err != nil {
		return ErrUsage
	}
	if fs.NArg() > 0 || *interval <= 0 {
		fmt.Fprintln(stderr, "pubsub-front: unexpected arguments, or a sweep interval that is not positive")
		return ErrUsage
	}
	logger := log.New(stdout, "", log.LstdFlags|log.LUTC)
	f, err := New(*upstream, logger.Printf)
	if err != nil {
		return err
	}
	defer f.Close()
	f.UseExports(*bigquery, *storage, *kms)
	f.UseBigQueryStorage(*bigqueryStorage)
	go f.RunExports(ctx)
	if *resourceManager != "" {
		orgpolicy.Use(orgpolicy.Remote{Base: *resourceManager})
		defer orgpolicy.Use(nil)
		// Disabled APIs (#1914) are the host's too.
		apienable.Use(&apienable.Remote{Base: *resourceManager})
		defer apienable.Use(nil)
		// Whether a credential is the instance's (#3413) is the host's
		// to say; without a Resource Manager every call is refused.
		apiauth.Use(apiauth.Remote(*resourceManager))
		defer apiauth.Use(nil)
		// Fault rules (#2113) are the host's, applied here.
		faultgate.Use(&faultgate.Remote{Base: *resourceManager})
		defer faultgate.Use(nil)
	}
	if *resourceManager != "" && *pushTokenKey != "" {
		f.UsePushTokens(*resourceManager, *pushTokenKey)
	}
	if *resourceManager != "" {
		// Attaching a push account is asked of the host (#3386).
		f.UseOwnerCheck(&iamcheck.Credentials{Base: *resourceManager})
	}
	if *iamCheck != "" {
		f.UseIAMCheck(&iamcheck.Client{Base: *iamCheck})
	}
	if *stateFile != "" {
		if err := f.KeepState(*stateFile); err != nil {
			return err
		}
		logger.Printf("pubsub front: keeping its state in %s", *stateFile)
	}
	l, err := net.Listen("tcp", *listen)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", *listen, err)
	}
	if *relay != "" {
		rl, err := net.Listen("tcp", *relay)
		if err != nil {
			_ = l.Close()
			return fmt.Errorf("listen on %s: %w", *relay, err)
		}
		f.RelayPushes(ctx, rl)
		logger.Printf("pubsub front: relaying pushes through %s", rl.Addr())
	}
	logger.Printf("pubsub front: serving %s for the emulator at %s", l.Addr(), *upstream)
	return f.Serve(ctx, l, *interval)
}

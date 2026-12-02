package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/doctor"
	"github.com/cloudburrow/cloudburrow/internal/emulatorbuild"
	"github.com/cloudburrow/cloudburrow/internal/images"
	"github.com/cloudburrow/cloudburrow/internal/prefetch"
	"github.com/cloudburrow/cloudburrow/internal/spannerimage"
)

// spannerImageComponent builds the Spanner emulator's image from
// CloudBurrow's patched build this CLI embeds (#2029) and loads it into the
// cluster, between the cluster and the components that deploy it, as the
// BigQuery emulator's image is built. A CLI that embeds no build for the
// node's architecture runs Google's prebuilt image, pinned by digest, and
// warns, naming the missing archive, the command that fetches it and what
// that image gets wrong; either way the build is recorded in builds, for
// `status` and the console's Instance page (#2392).
type spannerImageComponent struct {
	kubeconfig string
	loader     *images.Loader
	build      func(ctx context.Context, arch string) (string, error)
	comps      *components.LifecycleComponent
	builds     *emulatorbuild.Registry
	out        io.Writer
}

func newSpannerImageComponent(kubeconfig, cluster, instance string, comps *components.LifecycleComponent, builds *emulatorbuild.Registry, out io.Writer) *spannerImageComponent {
	r := images.ExecRunner{}
	return &spannerImageComponent{
		kubeconfig: kubeconfig,
		loader:     &images.Loader{ClusterName: cluster, Runner: r},
		build: func(ctx context.Context, arch string) (string, error) {
			return spannerimage.Build(ctx, r, arch, instance)
		},
		comps:  comps,
		builds: builds,
		out:    out,
	}
}

func (s *spannerImageComponent) Name() string { return "spanner-image" }

// spannerStockBreaks is what Google's image gets wrong that CloudBurrow's
// patched build fixes (#2029 and the patches since).
const spannerStockBreaks = "Google's image returns a GQL query's RETURN ... ORDER BY rows out of order (its first two rows swapped), " +
	"refuses PROPERTY_EXISTS, COUNT of a group variable and ANY CHEAPEST (#2029), and has none of CloudBurrow's other " +
	"emulator patches (PostgreSQL placements and roles, placement routing, graphs in named schemas), " +
	"so those fail with the emulator's own errors"

// spannerStockBuild is the record of an instance whose Spanner pod runs
// Google's image because this CLI embeds no usable patched build for arch.
func spannerStockBuild(arch string, why error) emulatorbuild.Build {
	reason := ""
	if why != nil {
		reason = why.Error()
		var ne *spannerimage.NotEmbeddedError
		if errors.As(why, &ne) {
			reason = ne.Reason
		}
	}
	return emulatorbuild.Build{Service: string(config.ServiceSpanner), Kind: emulatorbuild.Stock,
		Version: spannerimage.Upstream, Image: components.SpannerImage, Arch: arch, Reason: reason,
		Archive: spannerimage.ArchivePath(arch), Fetch: spannerimage.FetchCommand(arch), Breaks: spannerStockBreaks}
}

// spannerPatchedBuild is the record of an instance whose Spanner pod runs
// CloudBurrow's patched build, from image ref.
func spannerPatchedBuild(arch, ref string) emulatorbuild.Build {
	return emulatorbuild.Build{Service: string(config.ServiceSpanner), Kind: emulatorbuild.Patched,
		Version: spannerimage.Version, Image: ref, Arch: arch}
}

// stockEmulatorWarning is what `up` says, in its log and, detached, on the
// terminal that started it, when an emulator runs Google's image: the
// archive that is missing, the command that fetches it, and what breaks.
func stockEmulatorWarning(b emulatorbuild.Build) string {
	why := ""
	if b.Reason != "" {
		why = " (" + b.Reason + ")"
	}
	return fmt.Sprintf("  warning: %s: running Google's stock emulator image %s, NOT CloudBurrow's patched build:\n"+
		"    this CLI embeds no usable %s%s.\n"+
		"    %s.\n"+
		"    Fix: install a release CLI, or in a CloudBurrow checkout run\n"+
		"      %s\n"+
		"    and rebuild (make build fetches it itself), then restart the instance.\n",
		b.Service, b.Image, b.Archive, why, b.Breaks, b.Fetch)
}

// spannerFallbackWarning is what `up` says when the Spanner pod runs
// Google's image.
func spannerFallbackWarning(arch string, why error) string {
	return stockEmulatorWarning(spannerStockBuild(arch, why))
}

func (s *spannerImageComponent) Start(ctx context.Context) error {
	arch, err := s.loader.NodeArchitecture(ctx, s.kubeconfig)
	if err != nil {
		return fmt.Errorf("the cluster's node architecture: %w", err)
	}
	ref, err := s.build(ctx, arch)
	if errors.Is(err, spannerimage.ErrNotEmbedded) {
		b := spannerStockBuild(arch, err)
		s.builds.Record(b)
		fmt.Fprint(s.out, stockEmulatorWarning(b))
		return nil
	}
	if err != nil {
		return fmt.Errorf("the Spanner emulator image: %w", err)
	}
	if err := s.loader.Load(ctx, ref, s.kubeconfig); err != nil {
		return fmt.Errorf("load %s: %w", ref, err)
	}
	fmt.Fprintf(s.out, "  spanner: emulator image %s (cloud-spanner-emulator %s with CloudBurrow's patches, linux/%s)\n", ref, spannerimage.Upstream, arch)
	s.comps.SetSpannerImage(ref)
	s.builds.Record(spannerPatchedBuild(arch, ref))
	return nil
}

func (s *spannerImageComponent) Stop(context.Context) error { return nil }

// spannerEmbedResult is doctor's row for the patched Spanner emulator this
// CLI embeds (#2392): a warning, not a failure, when there is none for
// nodeArch, since `up` then runs Google's image.
func spannerEmbedResult(cfg config.Config, nodeArch string) doctor.Result {
	missing := map[string]string{}
	for arch, err := range spannerimage.Check() {
		var ne *spannerimage.NotEmbeddedError
		switch {
		case err == nil:
			missing[arch] = ""
		case errors.As(err, &ne):
			missing[arch] = ne.Reason
		default:
			missing[arch] = err.Error()
		}
	}
	return doctor.EmbeddedSpanner(serviceEnabled(cfg, config.ServiceSpanner), nodeArch, spannerimage.Version,
		spannerimage.ArchivePath(nodeArch), spannerimage.FetchCommand(nodeArch), missing)
}

// printStockEmulators repeats the stock-emulator warnings after `up`'s
// startup summary, where they are seen, and on the terminal a detached
// `up` waited on, whose own output is only its log.
func printStockEmulators(w io.Writer, builds []emulatorbuild.Build) {
	for _, b := range builds {
		if b.IsStock() {
			fmt.Fprint(w, stockEmulatorWarning(b))
		}
	}
}

// printEmulatorBuilds is `status`'s emulators block (#2392): which build of
// each emulator CloudBurrow builds an image for the running instance runs,
// as its `up` recorded it, or, with none running, which this CLI would run.
func printEmulatorBuilds(w io.Writer, cfg config.Config, info runtimeInfo, live bool) {
	var builds []emulatorbuild.Build
	if live {
		builds = info.Emulators
		if len(builds) == 0 {
			return // still starting, or an up from before #2392
		}
		fmt.Fprintln(w, "\nemulators (as the running `up` built them):")
	} else {
		if !serviceEnabled(cfg, config.ServiceSpanner) {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		arch := daemonArch(ctx, prefetch.ExecRunner{})
		if tag, err := spannerimage.TagFor(arch); err != nil {
			builds = append(builds, spannerStockBuild(arch, err))
		} else {
			builds = append(builds, spannerPatchedBuild(arch, tag))
		}
		fmt.Fprintln(w, "\nemulators (what `up` would run with this CLI):")
	}
	for _, b := range builds {
		fmt.Fprintf(w, "  %-16s %s\n", b.Service, b.Summary())
		if b.IsStock() {
			if b.Reason != "" {
				fmt.Fprintf(w, "  %-16s why: %s\n", "", b.Reason)
			}
			if b.Fetch != "" {
				fmt.Fprintf(w, "  %-16s fetch: %s (in a CloudBurrow checkout), then rebuild and restart\n", "", b.Fetch)
			}
		}
	}
}

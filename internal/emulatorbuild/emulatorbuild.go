// Package emulatorbuild records which build of each emulator CloudBurrow
// builds its image from an instance runs (#2392): CloudBurrow's patched
// build the CLI embeds, or Google's stock image when the CLI embeds none.
// `up` records it, the runtime file keeps it, and `cloudburrow status` and
// the console's Instance page show it, so a stock emulator is never a
// silent one.
package emulatorbuild

import (
	"sort"
	"sync"
)

// Patched and Stock are a Build's Kind.
const (
	Patched = "patched"
	Stock   = "stock"
)

// Build is the emulator one service of an instance runs.
type Build struct {
	// Service is the CloudBurrow service id, such as "spanner".
	Service string `json:"service"`
	// Kind is Patched or Stock.
	Kind string `json:"build"`
	// Version is the build's version: CloudBurrow's for a patched build
	// (1.5.58-cb.<patch hash>), the upstream release for a stock one.
	Version string `json:"version,omitempty"`
	// Image is the image the service's pod runs.
	Image string `json:"image"`
	// Arch is the cluster's node architecture.
	Arch string `json:"arch,omitempty"`
	// Reason is why a stock build runs: why the embedded archive is
	// unusable.
	Reason string `json:"reason,omitempty"`
	// Archive is the archive a CLI built from source embeds for Arch,
	// relative to the repository, when a stock build runs.
	Archive string `json:"archive,omitempty"`
	// Fetch is the command that puts Archive in place, when a stock build
	// runs.
	Fetch string `json:"fetch,omitempty"`
	// Breaks is what the stock build gets wrong, when one runs.
	Breaks string `json:"breaks,omitempty"`
}

// IsStock reports whether b is Google's image rather than CloudBurrow's
// patched build.
func (b Build) IsStock() bool { return b.Kind == Stock }

// Summary is b on one line, as `status` prints it.
func (b Build) Summary() string {
	if b.IsStock() {
		s := "STOCK (Google's " + b.Image + ", not CloudBurrow's patched build)"
		if b.Archive != "" {
			s += "; missing " + b.Archive
		}
		return s
	}
	s := "patched " + b.Version
	if b.Arch != "" {
		s += " (linux/" + b.Arch + ")"
	}
	return s + ", image " + b.Image
}

// Registry holds the builds an `up` recorded, by service. Its methods are
// safe to call concurrently: the image components that record them start
// together.
type Registry struct {
	mu     sync.Mutex
	builds map[string]Build
}

// Record keeps b, replacing an earlier record of its service. A nil
// Registry records nothing.
func (r *Registry) Record(b Build) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.builds == nil {
		r.builds = map[string]Build{}
	}
	r.builds[b.Service] = b
}

// All is every recorded build, by service name; nil when none is.
func (r *Registry) All() []Build {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Build
	for _, b := range r.builds {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Service < out[j].Service })
	return out
}

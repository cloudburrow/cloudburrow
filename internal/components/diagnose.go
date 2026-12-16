package components

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// DiagnosticsBegin and DiagnosticsEnd frame what diagnose writes to up's
// log when a readiness wait runs out: `up --detach` prints the block, not
// only the log's last lines, so CI's job log has it (#2990).
const (
	DiagnosticsBegin = "== readiness diagnostics:"
	DiagnosticsEnd   = "== end of readiness diagnostics"
)

// Bounds of diagnose's output: the pods it describes, and the bytes or
// lines of each part.
const (
	diagPods         = 2
	diagDescribe     = 6000
	diagLogLines     = 40
	diagLogBytes     = 5000
	diagEventLines   = 25
	diagCorefile     = 5000
	diagCoreDNSLines = 15
)

// diagnose writes to the installer's log why pods of namespace did not
// turn Ready (#2990): main run 49527542965's warm restart failed with
// "knative-serving/activator did not become ready within 5m0s: 0 of 1
// new pods Ready" and nothing else, and the run's artifacts held no pod
// state. For up to two not-Ready pods of deployment (any Deployment's
// when it is "", only those of stamp's template when stamp is set) it
// writes the pod's description without its containers' environment,
// its containers' last log lines, current and previous, then the
// namespace's last events, the cluster's CoreDNS Corefile and the last
// lines its pods logged. Every part is bounded, and nothing it asks may
// fail the caller: the wait has already failed.
func (i *Installer) diagnose(ctx context.Context, namespace, deployment, stamp string) {
	if i.Out == nil {
		return
	}
	// The wait's own context may be at its end; diagnostics get their own
	// short bound.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
	defer cancel()
	var b strings.Builder
	what := namespace
	if deployment != "" {
		what += "/" + deployment
	}
	fmt.Fprintf(&b, "%s %s\n", DiagnosticsBegin, what)
	pods := i.notReadyPods(ctx, namespace, deployment, stamp)
	if len(pods) == 0 {
		b.WriteString("-- no pod of it is listed\n")
	}
	for _, p := range pods {
		fmt.Fprintf(&b, "-- kubectl describe pod %s/%s\n", namespace, p)
		if out, err := i.kubectl(ctx, "", "-n", namespace, "describe", "pod", p); err != nil {
			fmt.Fprintf(&b, "(%v)\n", err)
		} else {
			b.WriteString(truncate(withoutEnvironment(out), diagDescribe) + "\n")
		}
		for _, prev := range []bool{false, true} {
			args := []string{"-n", namespace, "logs", p, "--all-containers", "--prefix", fmt.Sprintf("--tail=%d", diagLogLines)}
			label := "current"
			if prev {
				args = append(args, "--previous")
				label = "previous"
			}
			fmt.Fprintf(&b, "-- logs of %s/%s (%s, last %d lines)\n", namespace, p, label, diagLogLines)
			out, err := i.kubectl(ctx, "", args...)
			switch {
			case err != nil:
				fmt.Fprintf(&b, "(%s)\n", truncate(err.Error(), 300))
			case strings.TrimSpace(out) == "":
				b.WriteString("(none)\n")
			default:
				b.WriteString(tailBytes(out, diagLogBytes) + "\n")
			}
		}
	}
	fmt.Fprintf(&b, "-- last events in %s\n", namespace)
	if out, err := i.kubectl(ctx, "", "-n", namespace, "get", "events", "--sort-by=.lastTimestamp"); err != nil {
		fmt.Fprintf(&b, "(%v)\n", err)
	} else {
		b.WriteString(lastLines(out, diagEventLines) + "\n")
	}
	b.WriteString("-- the cluster's CoreDNS Corefile\n")
	if out, err := i.kubectl(ctx, "", "-n", "kube-system", "get", "configmap", "coredns",
		"-o", "jsonpath={.data.Corefile}"); err != nil {
		fmt.Fprintf(&b, "(%v)\n", err)
	} else {
		b.WriteString(truncate(out, diagCorefile) + "\n")
	}
	fmt.Fprintf(&b, "-- last lines CoreDNS's pods logged (%d each)\n", diagCoreDNSLines)
	if out, err := i.kubectl(ctx, "", "-n", "kube-system", "logs", "-l", "k8s-app=kube-dns",
		"--prefix", fmt.Sprintf("--tail=%d", diagCoreDNSLines)); err != nil {
		fmt.Fprintf(&b, "(%s)\n", truncate(err.Error(), 300))
	} else {
		b.WriteString(tailBytes(out, diagLogBytes) + "\n")
	}
	b.WriteString(DiagnosticsEnd + "\n")
	// Each line indented, as up's other progress lines are.
	var out strings.Builder
	for _, l := range strings.Split(strings.TrimRight(b.String(), "\n"), "\n") {
		out.WriteString("  " + l + "\n")
	}
	i.logf("%s", out.String())
}

// notReadyPods are up to diagPods pods of namespace that are not Ready
// and not being deleted: deployment's (named <deployment>-<hash>-<id>)
// when it is set, of stamp's template when that is set; the newest last.
func (i *Installer) notReadyPods(ctx context.Context, namespace, deployment, stamp string) []string {
	out, err := i.kubectl(ctx, "", "-n", namespace, "get", "pods", "--sort-by=.metadata.creationTimestamp", "-o",
		`jsonpath={range .items[*]}{.metadata.name}|{.metadata.annotations.cloudburrow\.dev/restarted-at}|`+
			`{.status.conditions[?(@.type=="Ready")].status}|{.metadata.deletionTimestamp}{"\n"}{end}`)
	if err != nil {
		return nil
	}
	var pods []string
	for _, line := range strings.Split(out, "\n") {
		parts := append(strings.Split(strings.TrimSpace(line), "|"), "", "", "")
		name := parts[0]
		if name == "" || parts[2] == "True" || parts[3] != "" {
			continue
		}
		if deployment != "" {
			rest, ok := strings.CutPrefix(name, deployment+"-")
			if !ok || strings.Count(rest, "-") != 1 {
				continue
			}
		}
		if stamp != "" && parts[1] != stamp {
			continue
		}
		pods = append(pods, name)
	}
	if len(pods) > diagPods {
		pods = pods[len(pods)-diagPods:]
	}
	return pods
}

// withoutEnvironment is a kubectl describe without its containers'
// Environment and "Environment Variables from" sections: a backend's
// environment may hold a credential, and up's log is uploaded by CI.
func withoutEnvironment(describe string) string {
	var b strings.Builder
	skip := -1
	for _, l := range strings.Split(describe, "\n") {
		indent := len(l) - len(strings.TrimLeft(l, " "))
		if skip >= 0 {
			if strings.TrimSpace(l) == "" || indent > skip {
				continue
			}
			skip = -1
		}
		if t := strings.TrimSpace(l); strings.HasPrefix(t, "Environment:") || strings.HasPrefix(t, "Environment Variables from:") {
			skip = indent
			fmt.Fprintf(&b, "%s%s (not shown)\n", l[:indent], strings.SplitAfter(t, ":")[0])
			continue
		}
		b.WriteString(l + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// lastLines is s's last n lines, with its first line (a table's header)
// when it had to cut.
func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) <= n+1 {
		return strings.Join(lines, "\n")
	}
	return lines[0] + "\n...\n" + strings.Join(lines[len(lines)-n:], "\n")
}

// tailBytes is s's last n bytes, cut at a line's start.
func tailBytes(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	s = s[len(s)-n:]
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	return "...\n" + s
}

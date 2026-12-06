// Package mavenflags holds the Maven command-line properties CloudBurrow's
// own Maven builds run with (#2555): the Dataproc Ranger Admin image
// (internal/sparkproc/ranger/Dockerfile) and the Google-provided Dataflow
// templates (internal/beamrun), both on Maven 3.9, and reads which
// downloads a stopped build had not finished.
//
// Maven 3.9 resolves over its native transport (maven-resolver's Apache
// HttpClient transporter), whose socket read timeout is
// aether.connector.requestTimeout, 1800000 ms (30 minutes) by default. A
// download whose connection is open but returns no bytes therefore waited
// 30 minutes, silently, before an error a retry could act on. Measured in
// the pinned maven:3.9.9-eclipse-temurin-17 image on a docker network
// create --internal network, against a server that accepts every
// connection and never answers: without requestTimeout Maven sat on its
// first download until it was stopped; with requestTimeout=5000 it failed
// after 5 s ("Could not transfer artifact ...: Read timed out"), one
// connection, no retry of its own. Maven 3.8 and the Wagon transport
// (-Dmaven.resolver.transport=wagon) read maven.wagon.rto instead, so
// that is set too (PR #2554, the CI test images).
package mavenflags

import (
	"strconv"
	"strings"
)

// Timeouts bound each connection (20 s) and each read of a download
// (30 s), for Maven 3.9's native transport and for Wagon.
const Timeouts = " -Daether.connector.connectTimeout=20000 -Daether.connector.requestTimeout=30000 -Dmaven.wagon.rto=30000"

// Transfers replaces -q: Maven logs only warnings and errors, and the
// transfer listener's "Downloading from" and "Downloaded from" lines, so
// the output of a build stopped part way names the downloads it had not
// finished (Unfinished). -q (and -ntp) would drop those lines: Maven then
// installs a transfer listener that logs nothing.
const Transfers = " -Dorg.slf4j.simpleLogger.defaultLogLevel=warn" +
	" -Dorg.slf4j.simpleLogger.log.org.apache.maven.cli.transfer.Slf4jMavenTransferListener=info"

// Flags are Timeouts and Transfers.
const Flags = Timeouts + Transfers

// Unfinished are the URLs Maven's output says it started downloading
// ("Downloading from <repo>: <url>") and never finished ("Downloaded from
// <repo>: <url> (<size> at <speed>)"), in the order started. Lines may
// carry a prefix (BuildKit's "#18 12.3 ").
func Unfinished(output string) []string {
	var t Tracker
	for _, l := range strings.Split(output, "\n") {
		t.Line(l)
	}
	return t.Unfinished()
}

// Tracker follows Maven's transfers line by line, for output too long to
// keep whole (internal/sparkproc's Ranger build keeps only its start and
// end). The zero value is ready.
type Tracker struct {
	started []string
	done    map[string]bool
}

// Line reads one line of Maven's output.
func (t *Tracker) Line(l string) {
	if t.done == nil {
		t.done = map[string]bool{}
	}
	if u, ok := transferURL(l, "Downloading from "); ok {
		if _, seen := t.done[u]; !seen {
			t.started = append(t.started, u)
		}
		t.done[u] = false
	} else if u, ok := transferURL(l, "Downloaded from "); ok {
		if _, seen := t.done[u]; seen {
			t.done[u] = true
		}
	}
}

// Unfinished are the downloads started and not finished, in the order
// started.
func (t *Tracker) Unfinished() []string {
	var out []string
	for _, u := range t.started {
		if !t.done[u] {
			out = append(out, u)
		}
	}
	return out
}

// transferURL is the URL of a transfer line whose message starts with
// verb: what follows the repository id's ": ", up to the first space.
func transferURL(line, verb string) (string, bool) {
	i := strings.Index(line, verb)
	if i < 0 {
		return "", false
	}
	rest := line[i+len(verb):]
	j := strings.Index(rest, ": ")
	if j < 0 {
		return "", false
	}
	u := strings.TrimSpace(rest[j+2:])
	if k := strings.IndexByte(u, ' '); k >= 0 {
		u = u[:k]
	}
	return u, u != ""
}

// Describe is Unfinished as one line for an error ("" when none): at most
// five URLs, and how many more.
func Describe(output string) string {
	return DescribeURLs(Unfinished(output))
}

// DescribeURLs is Describe of unfinished downloads already read.
func DescribeURLs(u []string) string {
	if len(u) == 0 {
		return ""
	}
	more := ""
	if len(u) > 5 {
		more = " and " + strconv.Itoa(len(u)-5) + " more"
		u = u[:5]
	}
	return "Maven downloads not finished: " + strings.Join(u, ", ") + more
}

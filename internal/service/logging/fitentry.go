package logging

import (
	"strings"
	"unicode/utf8"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"google.golang.org/protobuf/proto"
)

// FitEntry truncates e's textPayload so the entry is within MaxEntryBytes,
// as Google's own log agents handle an over-limit line for a platform log
// (#2659): GKE's page "About GKE logs" says "Any LogEntry exceeding the
// size limit is dropped for jsonPayload logs and truncated for
// textPayload logs" (docs.cloud.google.com/kubernetes-engine/docs/
// concepts/about-logs, read 2026-12-07), and the limit is "256 KiB" a
// LogEntry (docs.cloud.google.com/logging/quotas, read 2026-12-07). The
// text is cut at a UTF-8 character's boundary, with nothing added.
// UNVERIFIED: whether Google marks a truncated entry (a suffix or a
// label); neither page says, nor AlloyDB's (re-read 2026-12-07). It
// reports whether it truncated; an entry over the limit by its other
// fields, or a jsonPayload one, is left as it is, for the API to refuse.
//
// The text kept is a copy (#2875): a cut of the line's string kept all of
// it, up to 4 MB, alive in the store for each 256 KiB entry.
func FitEntry(e *loggingpb.LogEntry) bool {
	tp, ok := e.GetPayload().(*loggingpb.LogEntry_TextPayload)
	if !ok {
		return false
	}
	cut := false
	for {
		over := proto.Size(e) - MaxEntryBytes
		if over <= 0 || tp.TextPayload == "" {
			if cut {
				tp.TextPayload = strings.Clone(tp.TextPayload)
			}
			return cut
		}
		keep := max(len(tp.TextPayload)-over, 0)
		for keep > 0 && !utf8.RuneStart(tp.TextPayload[keep]) {
			keep--
		}
		tp.TextPayload = strings.ToValidUTF8(tp.TextPayload[:keep], "")
		cut = true
	}
}

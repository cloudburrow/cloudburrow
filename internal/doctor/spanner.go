package doctor

import (
	"fmt"
	"slices"
	"strings"
)

// EmbeddedSpanner reports whether this CLI embeds CloudBurrow's patched
// Spanner emulator (#2029) for the node's architecture (#2392). missing is
// as for EmbeddedBigQuery. Unlike the BigQuery emulator, a missing build
// does not stop `up`, which runs Google's stock image instead, so it is a
// warning, naming the archive and the command that fetches it.
func EmbeddedSpanner(enabled bool, nodeArch, version, archive, fetch string, missing map[string]string) Result {
	const name = "embedded spanner"
	var present []string
	for arch, why := range missing {
		if why == "" {
			present = append(present, "linux/"+arch)
		}
	}
	slices.Sort(present)
	has := "no patched build embedded"
	if len(present) > 0 {
		has = "patched " + version + " embedded for " + strings.Join(present, ", ")
	}
	why, known := missing[nodeArch]
	if !known {
		why = "no linux/" + nodeArch + " build is ever embedded"
	}
	switch {
	case why == "":
		return Result{Name: name, Level: LevelOK, Detail: fmt.Sprintf("%s, matching the node (linux/%s)", has, nodeArch)}
	case !enabled:
		return Result{Name: name, Level: LevelOK, Detail: has + "; not needed, Spanner is not enabled"}
	default:
		return Result{Name: name, Level: LevelWarn,
			Detail: fmt.Sprintf("%s; none for the node (linux/%s): %s. `up` would run Google's stock emulator, "+
				"without CloudBurrow's patches", has, nodeArch, why),
			Remedy: fmt.Sprintf("install a release (docs/install.md), or in a CloudBurrow checkout run `%s` "+
				"(it writes %s) and rebuild; `make build` fetches it itself", fetch, archive)}
	}
}

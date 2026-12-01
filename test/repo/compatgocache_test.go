package repo

import (
	"regexp"
	"strings"
	"testing"
)

// TestCompatGoCacheOnlyWhereGoCompiles: the compat parts run the
// test-binaries job's compiled tests, so setup-go restores its module and
// build cache (up to 4m53s of a part's 15 minutes, main run 46370230558)
// only for the shards whose steps still compile Go, and every step that
// runs go run or go test (or scripts/remote-compute-shard.sh
// standin-tests without the remotehosts-binaries job's REMOTECOMPUTE_TEST
// and CLOUDBURROW_CMD_TEST, #2309, when it runs go test; its walkthrough
// runs the prebuilt browser.test and byocfakes in CI) does so only in one
// of those shards.
func TestCompatGoCacheOnlyWhereGoCompiles(t *testing.T) {
	_, jobs := workflowJobs(t, "ci.yml")
	compat := jobs["compat"]
	m := regexp.MustCompile(`(?s)uses: actions/setup-go@[^\n]*\n\s+with:\n(?:\s+[a-z-]+: [^\n]*\n)*?\s+cache: \$\{\{ contains\(fromJSON\('\[([^\]]*)\]'\), matrix\.shard\) \}\}`).FindStringSubmatch(compat)
	if m == nil {
		t.Fatal("the compat job's setup-go does not restrict its cache to the shards that compile Go (cache: ${{ contains(fromJSON('[...]'), matrix.shard) }})")
	}
	cached := map[string]bool{}
	for _, s := range strings.Split(m[1], ",") {
		cached[strings.Trim(strings.TrimSpace(s), `"`)] = true
	}
	goCmd := regexp.MustCompile(`(^|[\s;&|(])go (run|test|build) |remote-compute-shard\.sh standin-tests`)
	ifShard := regexp.MustCompile(`matrix\.shard == '([a-z0-9]+)'`)
	shardTest := regexp.MustCompile(`"\$SHARD" = ([a-z0-9]+)`)
	for _, step := range strings.Split(compat, "\n      - ")[1:] {
		lines := strings.Split(step, "\n")
		var stepShards []string
		for _, l := range lines {
			if strings.HasPrefix(strings.TrimSpace(l), "if:") {
				for _, s := range ifShard.FindAllStringSubmatch(l, -1) {
					stepShards = append(stepShards, s[1])
				}
			}
		}
		prebuilt := strings.Contains(step, "REMOTECOMPUTE_TEST=") && strings.Contains(step, "CLOUDBURROW_CMD_TEST=")
		last := ""
		for _, l := range lines {
			if s := shardTest.FindStringSubmatch(l); s != nil {
				last = s[1]
			}
			if !goCmd.MatchString(l) || (prebuilt && strings.Contains(l, "remote-compute-shard.sh standin-tests")) {
				continue
			}
			shards := stepShards
			if len(shards) == 0 && last != "" {
				shards = []string{last}
			}
			if len(shards) == 0 {
				t.Errorf("a compat step compiles Go in every shard, which setup-go caches only for %v: %s", m[1], strings.TrimSpace(l))
			}
			for _, s := range shards {
				if !cached[s] {
					t.Errorf("shard %s compiles Go (%s) but setup-go does not restore its cache there", s, strings.TrimSpace(l))
				}
			}
		}
	}
}

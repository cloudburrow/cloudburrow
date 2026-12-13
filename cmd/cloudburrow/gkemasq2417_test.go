package main

import (
	"os/exec"
	"strings"
	"testing"
)

// TestGKENodeScriptMasqueradesAsGKE2417 (#2417): a node keeps its pods'
// addresses to the IP masquerade agent's default non-masquerade
// destinations (the nonmasq lines) and masquerades the pods' other
// traffic through vpc0 to the node's address, in a chain of its own that
// ends the nat walk before kind's masquerade, and rebuilt only when it
// changes; the old blanket RETURN is removed; the script still parses.
func TestGKENodeScriptMasqueradesAsGKE2417(t *testing.T) {
	for _, want := range []string{
		`sed -n 's/^nonmasq //p' "$RUN/conf" | while read -r c; do iptables -t nat -A CLOUDBURROW-MASQ -d "$c" -j ACCEPT; done`,
		// every pod range of the cluster's, its additional ranges' too (#2665)
		`podrange=$(sed -n 's/^podrange //p' "$RUN/conf" | tr '\n' ' ')`,
		`for r in $podrange; do iptables -t nat -A CLOUDBURROW-MASQ -s "$r" -j MASQUERADE; done`,
		`iptables -t nat -A CLOUDBURROW-MASQ -j ACCEPT`,
		`while iptables -t nat -D POSTROUTING -o vpc0 -j RETURN 2>/dev/null; do :; done`,
		`iptables -t nat -I POSTROUTING 1 -o vpc0 -j CLOUDBURROW-MASQ`,
		`[ "$mkey" != "$(cat "$RUN/masq.key" 2>/dev/null)" ]`,
	} {
		if !strings.Contains(gkeNodeScript, want) {
			t.Errorf("the node script lacks %s", want)
		}
	}
	if strings.Index(gkeNodeScript, "-d \"$c\" -j ACCEPT") > strings.Index(gkeNodeScript, "-j MASQUERADE") {
		t.Error("the non-masquerade destinations must come before the masquerade")
	}
	if bash, err := exec.LookPath("bash"); err == nil {
		if out, err := exec.Command(bash, "-n", "-c", gkeNodeScript).CombinedOutput(); err != nil {
			t.Fatalf("bash -n: %v %s", err, out)
		}
	}
}

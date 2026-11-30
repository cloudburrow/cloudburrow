package sparkproc

import (
	"slices"
	"testing"
)

// TestPinnedSubnet (#2296): a High Availability cluster's masters'
// addresses are fixed low in the subnet Docker chose, and the addresses
// Docker gives the other containers are its upper half, clear of them.
func TestPinnedSubnet(t *testing.T) {
	for _, tc := range []struct {
		subnet, ipRange string
		masters         []string
	}{
		{"172.19.0.0/16", "172.19.128.0/17", []string{"172.19.0.11", "172.19.0.12", "172.19.0.13"}},
		{"192.168.32.0/20", "192.168.40.0/21", []string{"192.168.32.11", "192.168.32.12", "192.168.32.13"}},
		{"10.5.7.0/24", "10.5.7.128/25", []string{"10.5.7.11", "10.5.7.12", "10.5.7.13"}},
		{" 172.20.0.0/16\n", "172.20.128.0/17", []string{"172.20.0.11", "172.20.0.12", "172.20.0.13"}},
	} {
		masters, ipRange, err := pinnedSubnet(tc.subnet)
		if err != nil || ipRange != tc.ipRange || !slices.Equal(masters, tc.masters) {
			t.Errorf("pinnedSubnet(%q) = %v, %q, %v; want %v, %q", tc.subnet, masters, ipRange, err, tc.masters, tc.ipRange)
		}
	}
	for _, bad := range []string{"", "172.19.0.0/25", "fd00::/64", "not-a-subnet"} {
		if _, _, err := pinnedSubnet(bad); err == nil {
			t.Errorf("pinnedSubnet(%q): no error", bad)
		}
	}
}

// TestMasterHosts: only a High Availability cluster's nodes are given the
// masters' addresses, each master's node its own.
func TestMasterHosts(t *testing.T) {
	c := &Cluster{spec: ClusterSpec{Name: "ha", Masters: 3}, masterIPs: []string{"172.19.0.11", "172.19.0.12", "172.19.0.13"}}
	want := []string{"--add-host", "ha-m-0:172.19.0.11", "--add-host", "ha-m-1:172.19.0.12", "--add-host", "ha-m-2:172.19.0.13"}
	if got := c.masterHosts(); !slices.Equal(got, want) {
		t.Errorf("masterHosts() = %q; want %q", got, want)
	}
	if got := c.masterAddress(2); !slices.Equal(got, []string{"--ip", "172.19.0.13"}) {
		t.Errorf("masterAddress(2) = %q", got)
	}
	std := &Cluster{spec: ClusterSpec{Name: "std", Masters: 1}}
	if got := std.masterHosts(); got != nil {
		t.Errorf("a standard cluster's masterHosts() = %q", got)
	}
	if got := std.masterAddress(0); got != nil {
		t.Errorf("a standard cluster's masterAddress(0) = %q", got)
	}
}

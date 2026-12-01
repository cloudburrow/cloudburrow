package sparkproc

import (
	"strings"
	"testing"
)

// TestSplitSubnet (#2296): a High Availability cluster's masters' fixed
// addresses are in the upper half of the network's IPv4 subnet, outside
// the --ip-range Docker hands out to the other containers.
func TestSplitSubnet(t *testing.T) {
	for _, tc := range []struct{ in, subnet, lower, masters string }{
		{"172.21.0.0/16", "172.21.0.0/16", "172.21.0.0/17", "172.21.128.2,172.21.128.3,172.21.128.4"},
		{"fd00::/64 192.168.32.0/20", "192.168.32.0/20", "192.168.32.0/21", "192.168.40.2,192.168.40.3,192.168.40.4"},
		{"10.9.8.0/24", "10.9.8.0/24", "10.9.8.0/25", "10.9.8.130,10.9.8.131,10.9.8.132"},
	} {
		subnet, lower, masters, err := splitSubnet(tc.in)
		if err != nil || subnet != tc.subnet || lower != tc.lower || strings.Join(masters, ",") != tc.masters {
			t.Errorf("splitSubnet(%q) = %q, %q, %v, %v; want %q, %q, %s", tc.in, subnet, lower, masters, err, tc.subnet, tc.lower, tc.masters)
		}
	}
	for _, in := range []string{"", "fd00::/64", "10.0.0.0/29"} {
		if _, _, _, err := splitSubnet(in); err == nil {
			t.Errorf("splitSubnet(%q): no error", in)
		}
	}
}

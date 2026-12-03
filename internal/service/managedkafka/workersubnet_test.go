package managedkafka

import "testing"

// TestCheckWorkerSubnet: a Connect cluster's worker subnet is at least /22
// and outside 172.16.0.0/14 (create-connect-cluster, #2358 round 5).
func TestCheckWorkerSubnet(t *testing.T) {
	ranges := map[string]string{"a": "10.0.0.0/22", "b": "10.0.0.0/24", "c": "172.17.0.0/20", "d": "10.0.0.0/16"}
	s := &Server{opts: Options{SubnetRange: func(sn string) (string, bool) { r, ok := ranges[sn]; return r, ok }}}
	for sn, ok := range map[string]bool{"a": true, "b": false, "c": false, "d": true, "unknown": true} {
		if err := s.checkWorkerSubnet(0, sn); (err == nil) != ok {
			t.Errorf("%s (%s): %v", sn, ranges[sn], err)
		}
	}
}

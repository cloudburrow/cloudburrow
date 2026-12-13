package compute

import (
	"context"
	"sort"
	"strings"
)

// Encrypted are the instance's encrypted disks (a data key, or a dm-crypt
// image whose key is not at hand, #2572): the boot disk and the attached
// disks.
func (vm VMSpec) Encrypted() []DiskSpec {
	var out []DiskSpec
	if vm.BootDisk.DataKey != nil || vm.BootDisk.Crypt {
		out = append(out, vm.BootDisk)
	}
	for _, d := range vm.Disks {
		if d.Disk.DataKey != nil || d.Disk.Crypt {
			out = append(out, d.Disk)
		}
	}
	return out
}

// openElsewhereLocked is whether an instance other than self that is
// running (or suspended) has the disk d attached: its storage is then
// open, and stays so.
func (s *Server) openElsewhereLocked(d obj, self string) bool {
	for _, u := range strs(d, "users") {
		if u == self {
			continue
		}
		if o, ok := s.res[Rel(u, "")]; ok {
			switch str(o, "status") {
			case stTerminated, "":
			default:
				return true
			}
		}
	}
	return false
}

// unsealDisks opens encrypted disks for an instance to use.
func (s *Server) unsealDisks(ctx context.Context, disks []DiskSpec) error {
	for _, d := range disks {
		if err := s.opts.VMs.UnsealDisk(ctx, d); err != nil {
			return err
		}
	}
	return nil
}

// sealDisks seals encrypted disks again once no running instance has
// them, except those still in keep (by key).
func (s *Server) sealDisks(ctx context.Context, disks, keep []DiskSpec) error {
next:
	for _, d := range disks {
		for _, k := range keep {
			if k.Key == d.Key {
				continue next
			}
		}
		if d.Open {
			continue
		}
		if err := s.opts.VMs.SealDisk(ctx, d); err != nil {
			return err
		}
	}
	return nil
}

// hasCSEKDiskLocked is whether an instance has a disk with a
// customer-supplied key.
func (s *Server) hasCSEKDiskLocked(o obj) bool {
	l, _ := o["disks"].([]any)
	for _, e := range l {
		ad, _ := e.(map[string]any)
		if d, ok := s.res[Rel(str(ad, "source"), "")]; ok && isCSEK(d) {
			return true
		}
	}
	return false
}

// startKeys are the customer-supplied keys of an instances.start (none)
// or startWithEncryptionKey: InstancesStartWithEncryptionKeyRequest.disks,
// each a source and its diskEncryptionKey, by the disk's relative name.
func startKeys(c call, verb string) (map[string]map[string]any, error) {
	if verb != "startWithEncryptionKey" {
		return nil, nil
	}
	l, _ := c.body["disks"].([]any)
	if len(l) == 0 {
		return nil, required("disks")
	}
	out := map[string]map[string]any{}
	for _, e := range l {
		m, _ := e.(map[string]any)
		src := str(m, "source")
		if src == "" {
			return nil, required("disks.source")
		}
		ek, _ := m["diskEncryptionKey"].(map[string]any)
		out[Rel(src, c.project)] = ek
	}
	return out, nil
}

// OpenDiskKeys are the storage keys (DiskSpec.Key) of the disks attached to
// the instances that are not stopped: an encrypted one's storage is open
// while they run (#2536), and up's sweep of the encrypted disks' mappings
// keeps theirs.
func (s *Server) OpenDiskKeys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := map[string]bool{}
	var out []string
	for k, o := range s.res {
		if !strings.Contains(k, "/instances/") || str(o, "kind") != "compute#instance" {
			continue
		}
		switch str(o, "status") {
		case stTerminated, "":
			continue
		}
		l, _ := o["disks"].([]any)
		for _, e := range l {
			ad, _ := e.(map[string]any)
			if d, ok := s.res[Rel(str(ad, "source"), "")]; ok {
				if key := vmKey("disk", d); !seen[key] {
					seen[key] = true
					out = append(out, key)
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

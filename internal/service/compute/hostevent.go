package compute

// Encrypted disks across the CLI's restart (#2572). A disk with a
// customer-managed or customer-supplied key is ciphertext at rest
// (diskseal.go); `cloudburrow stop` closes every open one before the node
// stops, and up's sweep releases those a killed run left (#2536). The VMs
// that were RUNNING or SUSPENDED are still so in the state, so up treats
// the restart as Google treats a host event: it opens their encrypted
// disks again and restarts their guests, or, where the key is not at
// hand, terminates them. What Google documents (read 2026-12-07):
//
//   - a host error is "a hardware or software issue on the physical
//     machine or data center infrastructure caused your compute instance
//     to crash"; with scheduling.automaticRestart (true by default)
//     "Compute Engine restarts your instance on the same host or a healthy
//     host in the same zone", and the restart is the system event
//     compute.instances.automaticRestart, published to the zone's
//     operations; "If automatic restart is disabled, then you must
//     manually restart your instance"
//     (https://docs.cloud.google.com/compute/docs/instances/host-maintenance-overview,
//     https://docs.cloud.google.com/compute/docs/troubleshooting/troubleshooting-reboots);
//   - for a customer-supplied key, "Raw disk keys are stored wrapped with
//     CSEK-derived keys and with Google keys when automatic restart is
//     used" (https://docs.cloud.google.com/docs/security/encryption/customer-supplied-encryption-keys):
//     a running instance that restarts automatically keeps its disks'
//     data keys, wrapped here with restartKey, and reopens them; one that
//     does not keeps none, and its restart needs startWithEncryptionKey
//     (https://docs.cloud.google.com/compute/docs/instances/stop-start-instance#start_a_vm_that_has_encrypted_disks);
//   - for a Cloud KMS key, "You can't boot a VM if any of its attached
//     disks have revoked keys", and "If a disk was attached to a VM when
//     you revoked the disk's encryption key, the disk is still accessible
//     from the VM until the VM shuts down"
//     (https://docs.cloud.google.com/compute/docs/disks/customer-managed-encryption).
//
// So an instance whose guest still runs with every encrypted disk open (a
// run killed while the node kept running) is taken back as it is, whatever
// its keys' state now. Any other is restarted (operation
// compute.instances.automaticRestart) once each disk's key is at hand:
// Cloud KMS unwraps a customer-managed one, the kept copy a
// customer-supplied one. Where it is not (a key version disabled or
// destroyed, Cloud KMS not served, a customer-supplied key with automatic
// restart off) the instance is TERMINATED (compute.instances.hostError),
// its disks sealed, as a host error leaves an instance that cannot boot.
// UNVERIFIED (re-read 2026-12-07: the pages above): Google documents neither the status an
// instance is left in when its automatic restart cannot boot it for a
// revoked key, nor a host error's operation in the zone's list (its
// troubleshooting page names it as a system event of the audit logs); a
// SUSPENDED instance (never one with a customer-supplied key: "You can't
// suspend instances that have CSEK-protected disks attached") is
// suspended again once its guest has restarted, its memory lost here.

import (
	"context"
	"crypto/rand"
	"fmt"
	"sort"
	"strings"
	"sync"
)

// restartKeysKey are a running instance's customer-supplied data keys,
// wrapped with the Server's restartKey, by disk: kept while the instance
// runs and restarts automatically (#2572).
const restartKeysKey = "_restartKeys"

// hostEventUser is the user of the system events' operations.
const hostEventUser = "system"

// hasCrypt is whether a disk's storage is a dm-crypt image: it has a
// customer-managed or customer-supplied key.
func hasCrypt(d obj) bool { return str(d, wrappedKeyKey) != "" || str(d, googleKeyKey) != "" }

// autoRestart is an instance's scheduling.automaticRestart, true unless
// set false.
func autoRestart(o obj) bool {
	r, set := objOf(o["scheduling"])["automaticRestart"].(bool)
	return !set || r
}

func isInstance(rel string, o obj) bool {
	return strings.Contains(rel, "/instances/") && str(o, "kind") == "compute#instance"
}

// cryptDisksLocked are an instance's attached encrypted disks, by
// relative name.
func (s *Server) cryptDisksLocked(o obj) map[string]obj {
	out := map[string]obj{}
	l, _ := o["disks"].([]any)
	for _, e := range l {
		ad, _ := e.(map[string]any)
		rel := Rel(str(ad, "source"), "")
		if d, ok := s.res[rel]; ok && hasCrypt(d) {
			out[rel] = d
		}
	}
	return out
}

func (s *Server) restartKeyLocked() []byte {
	if len(s.restartKey) != 32 {
		k := make([]byte, 32)
		if _, err := rand.Read(k); err != nil {
			return nil
		}
		s.restartKey = k
	}
	return s.restartKey
}

// retainRestartKeysLocked keeps, on each running instance that restarts
// automatically, its customer-supplied disks' data keys (those this run
// has open), wrapped with restartKey, and drops them from every other.
func (s *Server) retainRestartKeysLocked() {
	for rel, o := range s.res {
		if !isInstance(rel, o) {
			continue
		}
		if st := str(o, "status"); st == stTerminated || st == "" || !autoRestart(o) {
			delete(o, restartKeysKey)
			continue
		}
		old := objOf(o[restartKeysKey])
		next := obj{}
		for dr, d := range s.cryptDisksLocked(o) {
			if !isCSEK(d) {
				continue
			}
			if w := str(old, dr); w != "" {
				next[dr] = w
				continue
			}
			dek, ok := s.openKeys[str(d, wrappedKeyKey)]
			if !ok {
				continue
			}
			k := s.restartKeyLocked()
			if k == nil {
				continue
			}
			if w, err := wrapCustomer(k, dek); err == nil {
				next[dr] = w
			}
		}
		if len(next) == 0 {
			delete(o, restartKeysKey)
		} else {
			o[restartKeysKey] = next
		}
	}
}

// reopenKeysLocked unwraps, and remembers, the data key of each of an
// instance's encrypted disks for its restart: Cloud KMS's, or the kept
// copy of a customer-supplied one. The error says which is not at hand.
func (s *Server) reopenKeysLocked(o obj) error {
	disks := s.cryptDisksLocked(o)
	names := make([]string, 0, len(disks))
	for dr := range disks {
		names = append(names, dr)
	}
	sort.Strings(names)
	kept := objOf(o[restartKeysKey])
	for _, dr := range names {
		d := disks[dr]
		if !isCSEK(d) {
			if _, err := s.diskKeyLocked(d, nil, ""); err != nil {
				return fmt.Errorf("the disk %s: %v", dr, err)
			}
			continue
		}
		if !autoRestart(o) {
			return fmt.Errorf("the disk %s has a customer-supplied encryption key, which is kept only for an instance that restarts automatically (scheduling.automaticRestart is false): start it with instances.startWithEncryptionKey", dr)
		}
		w := str(kept, dr)
		if w == "" || len(s.restartKey) != 32 {
			return fmt.Errorf("the disk %s has a customer-supplied encryption key and no copy of it was kept: start the instance with instances.startWithEncryptionKey", dr)
		}
		dek, err := unwrapCustomer(s.restartKey, w)
		if err != nil {
			return fmt.Errorf("the disk %s: the kept copy of its customer-supplied key does not open: %v", dr, err)
		}
		s.rememberKeyLocked(str(d, wrappedKeyKey), dek)
	}
	return nil
}

// VMAdopter is a VM backend whose instances can outlive the CLI's run
// (#2572, #2679): Adopt reports whether vm's guest still runs (frozen,
// when suspended) with each of its encrypted disks open beneath it, and if
// so takes it back: its open disks' node, a suspended one frozen, and a
// running one's SSH tunnel. A guest whose node is starting again (`up`
// after `cloudburrow stop`) is waited for.
type VMAdopter interface {
	Adopt(ctx context.Context, vm VMSpec, suspended bool) (bool, error)
}

// RecoverInstances handles, once at up and after the encrypted disks'
// sweep, each RUNNING or SUSPENDED instance, whatever its disks (#2572,
// #2679). The host tunnels a running instance is reached by (its SSH
// port's, which its cloudburrowSshAddress names and gcloud compute ssh and
// the console's SSH button use) are this process's, so none outlives a
// run: an instance whose guest still runs, with its encrypted disks open,
// is taken back as it is (VMAdopter), its tunnels started again; on
// Google a running VM stays reachable after a host event. Any other is a
// host event (see the top of this file): restarted with its disks opened
// again when it restarts automatically and their keys are at hand,
// TERMINATED when not. The restarts run as zonal operations, in the
// background. It returns a line for up.log for each instance.
func (s *Server) RecoverInstances(ctx context.Context) []string {
	if s.opts.VMs == nil {
		return nil
	}
	type cand struct {
		rel       string
		vm        VMSpec
		suspended bool
		crypt     bool
	}
	var cands []cand
	s.mu.Lock()
	for rel, o := range s.res {
		if !isInstance(rel, o) || isGKENodeObj(o) {
			continue
		}
		if st := str(o, "status"); st != stRunning && st != stSuspended {
			continue
		}
		cands = append(cands, cand{rel, s.vmSpecLocked(o), str(o, "status") == stSuspended, len(s.cryptDisksLocked(o)) > 0})
	}
	s.mu.Unlock()
	sort.Slice(cands, func(i, j int) bool { return cands[i].rel < cands[j].rel })
	// The guests are taken back at once: after a stop every one boots
	// again with its node, and each adoption waits for its own.
	type adoption struct {
		ok  bool
		err error
	}
	got := make([]adoption, len(cands))
	if adopter, _ := s.opts.VMs.(VMAdopter); adopter != nil {
		var wg sync.WaitGroup
		for i, c := range cands {
			wg.Add(1)
			go func(i int, c cand) {
				defer wg.Done()
				ok, err := adopter.Adopt(ctx, c.vm, c.suspended)
				got[i] = adoption{ok, err}
			}(i, c)
		}
		wg.Wait()
	}
	var lines []string
	adopted := map[string]bool{}
	for i, c := range cands {
		if err := got[i].err; err != nil {
			lines = append(lines, fmt.Sprintf("instance %s: whether its guest still runs: %v", c.rel, err))
		}
		if !got[i].ok {
			continue
		}
		adopted[c.rel] = true
		switch {
		case c.crypt:
			lines = append(lines, fmt.Sprintf("instance %s still runs with its encrypted disks open", c.rel))
		case c.suspended:
			lines = append(lines, fmt.Sprintf("instance %s is still suspended", c.rel))
		default:
			lines = append(lines, fmt.Sprintf("instance %s still runs: its SSH tunnel is up again", c.rel))
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range cands {
		o, ok := s.res[c.rel]
		if !ok || adopted[c.rel] {
			continue
		}
		status := str(o, "status")
		if status != stRunning && status != stSuspended {
			continue
		}
		// Changed since (stopped, deleted, restarted by its user): that
		// operation has the guest.
		if s.queued[c.rel] > 0 {
			continue
		}
		project := strings.Split(c.rel, "/")[1]
		scope := "zones/" + lastSeg(str(o, "zone"))
		rel := c.rel
		kerr := s.reopenKeysLocked(o)
		if kerr == nil && !autoRestart(o) {
			// "If automatic restart is disabled, then you must manually
			// restart your instance" (host-maintenance-overview).
			kerr = fmt.Errorf("its guest is gone and scheduling.automaticRestart is false: start it with instances.start")
		}
		if kerr != nil {
			vm := s.vmSpecLocked(o)
			o["status"] = stStopping
			op, err := s.runOpLocked(project, scope, "compute.instances.hostError", rel, func(ctx context.Context) error {
				if err := s.opts.VMs.Stop(ctx, vm); err != nil {
					return err
				}
				return s.sealDisks(ctx, vm.Encrypted(), nil)
			}, func(error) {
				if cur, ok := s.res[rel]; ok && s.queued[rel] == 0 {
					cur["status"], cur["lastStopTimestamp"] = stTerminated, s.stamp()
					s.releaseReservationLocked(cur)
				}
			})
			what := "its encrypted disks could not be opened again: "
			if !c.crypt {
				what = ""
			}
			if err == nil {
				s.systemEventLocked(op, "Instance terminated by Compute Engine: "+what+kerr.Error())
			}
			lines = append(lines, fmt.Sprintf("instance %s is TERMINATED: %v", rel, kerr))
			continue
		}
		vm := s.vmSpecLocked(o)
		op, err := s.runOpLocked(project, scope, "compute.instances.automaticRestart", rel, func(ctx context.Context) error {
			err := s.opts.VMs.Stop(ctx, vm)
			if err == nil {
				err = s.unsealDisks(ctx, vm.Encrypted())
			}
			if err == nil {
				err = s.startVM(ctx, rel, vm)
			}
			if err == nil && status == stSuspended {
				err = s.opts.VMs.Suspend(ctx, vm)
			}
			if err != nil {
				_ = s.opts.VMs.Stop(context.Background(), vm)
				_ = s.sealDisks(context.Background(), vm.Encrypted(), nil)
			}
			return err
		}, func(err error) {
			if cur, ok := s.res[rel]; ok && err != nil && s.queued[rel] == 0 {
				cur["status"], cur["lastStopTimestamp"] = stTerminated, s.stamp()
				s.releaseReservationLocked(cur)
			}
		})
		if err == nil {
			s.systemEventLocked(op, "")
		}
		if c.crypt {
			lines = append(lines, fmt.Sprintf("instance %s: its encrypted disks are opened again and its guest restarted", rel))
		} else {
			lines = append(lines, fmt.Sprintf("instance %s: its guest is gone and is restarted", rel))
		}
	}
	return lines
}

// systemEventLocked marks a host event's operation as the system's, with
// msg as its statusMessage when set.
func (s *Server) systemEventLocked(op obj, msg string) {
	if o, ok := s.ops[str(op, "selfLink")]; ok {
		o["user"] = hostEventUser
		if msg != "" {
			o["statusMessage"] = msg
		}
	}
}

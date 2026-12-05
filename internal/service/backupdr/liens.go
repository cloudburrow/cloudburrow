package backupdr

// The project lien Backup and DR applies (#2501). Google: "Beginning
// November 1, 2026, Backup and DR automatically applies a project-level
// lien to any project containing a backup vault with backups protected by
// enforced retention"
// (https://docs.cloud.google.com/backup-disaster-recovery/docs/cloud-console/backup-vault-create);
// "Project liens are a feature of Resource Manager that explicitly block
// the deletion of a project", "To delete a project, you must first remove
// the lien", and "If you create a new backup with enforced retention in the
// project, Backup and DR re-applies the lien automatically"
// (https://docs.cloud.google.com/backup-disaster-recovery/docs/configuration/project-liens).
//
// So a backup taken inside its enforced retention places the lien on its
// vault's project, again if the user removed it, and Resource Manager then
// refuses the project's delete. Neither page says when Backup and DR lifts
// the lien; here it goes once no backup in the project is inside its
// enforced retention any more (expired, deleted, or past its enforced
// retention end), since the lien protects exactly those backups. The
// lien's origin and reason are not documented either (re-read 2026-12-03):
// lienOrigin and lienReason are UNVERIFIED.

import (
	"strings"
	"time"
)

const (
	// lienOrigin is the origin of the lien Backup and DR places.
	// UNVERIFIED (re-read 2026-12-03:
	// https://docs.cloud.google.com/backup-disaster-recovery/docs/configuration/project-liens):
	// Google's pages show no Backup and DR lien's origin.
	lienOrigin = "backupdr.googleapis.com"
	// lienReason is its reason. UNVERIFIED (re-read 2026-12-03, the same
	// page): Google's pages show no Backup and DR lien's reason.
	lienReason = "Backup and DR: a backup vault in this project holds backups protected by enforced retention."
)

// Liens is Resource Manager's liens, as Backup and DR places and lifts its
// own.
type Liens interface {
	// PlaceLien places origin's lien restricting
	// resourcemanager.projects.delete on project ("projects/{id}" or
	// "projects/{number}"), unless the project already holds one.
	PlaceLien(project, origin, reason string) error
	// RemoveLiens removes every lien origin placed on project.
	RemoveLiens(project, origin string) error
}

// UseLiens makes a backup inside its enforced retention place its
// project's lien through l (#2501). Call it before Start; a server given
// none (unit tests, no Resource Manager) places no lien.
func (s *Server) UseLiens(l Liens) {
	s.mu.Lock()
	s.liens = l
	s.mu.Unlock()
}

// projectOfName is the project segment of a resource name
// "projects/{project}/...".
func projectOfName(name string) string {
	rest, ok := strings.CutPrefix(name, "projects/")
	if !ok {
		return ""
	}
	p, _, _ := strings.Cut(rest, "/")
	return p
}

// protectedAt is whether the backup is inside its enforced retention at
// now.
func protectedAt(b *backup, now time.Time) bool {
	end, err := time.Parse(time.RFC3339Nano, b.enforcedEnd())
	return err == nil && now.Before(end)
}

// lienForLocked asks syncLiens to place the lien on the project of a
// backup just taken, with s.mu held: a new backup with enforced retention
// re-applies it.
func (s *Server) lienForLocked(backupName string) {
	if p := projectOfName(backupName); p != "" {
		if s.lienPlace == nil {
			s.lienPlace = map[string]bool{}
		}
		s.lienPlace[p] = true
	}
}

// syncLiens places the lien on each project a backup inside its enforced
// retention was just taken in, and lifts it from each project it placed
// one on that has no such backup left. It calls Resource Manager without
// s.mu held.
func (s *Server) syncLiens() {
	s.mu.Lock()
	l := s.liens
	if l == nil {
		s.lienPlace = nil
		s.mu.Unlock()
		return
	}
	now := s.now()
	protected := map[string]bool{}
	for n, b := range s.st.Backups {
		if protectedAt(b, now) {
			protected[projectOfName(n)] = true
		}
	}
	var place, lift []string
	for _, p := range sortedKeys(s.lienPlace) {
		if protected[p] {
			place = append(place, p)
			if s.st.Liens == nil {
				s.st.Liens = map[string]bool{}
			}
			s.st.Liens[p] = true
		}
	}
	s.lienPlace = nil
	for _, p := range sortedKeys(s.st.Liens) {
		if !protected[p] {
			lift = append(lift, p)
			delete(s.st.Liens, p)
		}
	}
	if len(place) > 0 || len(lift) > 0 {
		_ = s.saveLocked()
	}
	s.mu.Unlock()
	// A project Resource Manager does not have, or one pending deletion,
	// takes no lien: there is nothing to keep from being deleted.
	for _, p := range place {
		_ = l.PlaceLien("projects/"+p, lienOrigin, lienReason)
	}
	for _, p := range lift {
		_ = l.RemoveLiens("projects/"+p, lienOrigin)
	}
}

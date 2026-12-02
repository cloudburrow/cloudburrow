package backupdr

// Encryption keys of restored Compute Engine disks, and
// clearOverridesFieldMask (#1524), as Google documents them (re-read
// 2026-12-02):
//
//   - "If the source disk used a specific CMEK, the restored disk attempts
//     to use that same CMEK"; "If the source disk used Google-managed
//     encryption, the restored disk also uses Google-managed encryption"
//     (cloud-console/compute/compute-instance-restore, disk-restore): each
//     restored disk gets its source disk's CryptoKey by default;
//   - a restore may name another key, diskRestoreProperties.diskEncryptionKey
//     or computeInstanceRestoreProperties.disks[].diskEncryptionKey (the
//     disk picked by deviceName), which Compute Engine checks as it checks
//     any disk's key;
//   - clearOverridesFieldMask: "A field mask used to clear server-side
//     default values for fields within the instance_properties oneof. When
//     a field in this mask is cleared, the server will not apply its
//     default logic", its examples
//     "computeInstanceRestoreProperties.disks.*.disk_encryption_key" and
//     "diskRestoreProperties.disk_encryption_key" (reference/rest/v1/
//     projects.locations.backupVaults.dataSources.backups/restore): the
//     disks then get Google-managed encryption, unless the request names a
//     key. The other fields a restore takes from the backup by default
//     (description, labels and the like) may be cleared the same way; a
//     path naming anything else is 400 (Google's answer to one is
//     UNVERIFIED, re-read 2026-12-02).

import (
	"strings"
)

// restoreClearMask is a parsed clearOverridesFieldMask: the fields of
// computeInstanceRestoreProperties and of diskRestoreProperties whose
// defaults are not applied, in camelCase.
type restoreClearMask struct {
	instance, disk map[string]bool
}

// clearableInstance and clearableDisk are the fields a restore defaults
// from the backup, which a mask may clear.
var (
	clearableInstance = map[string]bool{"description": true, "labels": true, "tags": true, "metadata": true, "scheduling": true,
		"canIpForward": true, "deletionProtection": true, "hostname": true, "disks.*.diskEncryptionKey": true}
	clearableDisk = map[string]bool{"description": true, "labels": true, "diskEncryptionKey": true}
)

// camelPath is a field path with each snake_case segment in camelCase,
// as a REST field mask may give it either way.
func camelPath(p string) string {
	segs := strings.Split(p, ".")
	for i, s := range segs {
		parts := strings.Split(s, "_")
		for j := 1; j < len(parts); j++ {
			if parts[j] != "" {
				parts[j] = strings.ToUpper(parts[j][:1]) + parts[j][1:]
			}
		}
		segs[i] = strings.Join(parts, "")
	}
	return strings.Join(segs, ".")
}

// restoreClears parses mask, comma-separated paths.
func restoreClears(mask string) (restoreClearMask, error) {
	m := restoreClearMask{instance: map[string]bool{}, disk: map[string]bool{}}
	for _, p := range strings.Split(mask, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		c := camelPath(p)
		switch {
		case strings.HasPrefix(c, "computeInstanceRestoreProperties.") && clearableInstance[strings.TrimPrefix(c, "computeInstanceRestoreProperties.")]:
			m.instance[strings.TrimPrefix(c, "computeInstanceRestoreProperties.")] = true
		case strings.HasPrefix(c, "diskRestoreProperties.") && clearableDisk[strings.TrimPrefix(c, "diskRestoreProperties.")]:
			m.disk[strings.TrimPrefix(c, "diskRestoreProperties.")] = true
		default:
			return m, invalid("clearOverridesFieldMask path %q is not a field of computeInstanceRestoreProperties or "+
				"diskRestoreProperties that a restore defaults: those are computeInstanceRestoreProperties.disks.*.disk_encryption_key, "+
				"diskRestoreProperties.disk_encryption_key, and the description, labels and the like a restore takes from the backup.", p)
		}
	}
	return m, nil
}

// fits refuses a mask clearing the properties of the other kind of
// restore than the request's (inst: a VM's).
func (m restoreClearMask) fits(inst bool) error {
	switch {
	case inst && len(m.disk) > 0:
		return invalid("clearOverridesFieldMask names diskRestoreProperties, and this restore is of a Compute Engine instance " +
			"(computeInstanceRestoreProperties).")
	case !inst && len(m.instance) > 0:
		return invalid("clearOverridesFieldMask names computeInstanceRestoreProperties, and this restore is of a disk " +
			"(diskRestoreProperties).")
	}
	return nil
}

// restoredDiskKey is the diskEncryptionKey a disk restored from src gets:
// the request's override, else src's CryptoKey unless cleared, else none
// (Google-managed encryption).
func restoredDiskKey(override any, src computeDisk, cleared bool) map[string]any {
	if o, ok := override.(map[string]any); ok && !setsNothing(o) {
		return o
	}
	if src.KMSKey == "" || cleared {
		return nil
	}
	return map[string]any{"kmsKeyName": src.KMSKey}
}

// setsNothing reports whether o sets nothing.
func setsNothing(o map[string]any) bool {
	for _, v := range o {
		if s, ok := v.(string); !ok || s != "" {
			return false
		}
	}
	return true
}

// cryptoKeyOf is a kmsKeyName without its /cryptoKeyVersions/N suffix,
// as a disk answers it.
func cryptoKeyOf(name string) string {
	if i := strings.Index(name, "/cryptoKeyVersions/"); i >= 0 {
		return name[:i]
	}
	return name
}

package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/backupdr"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// Backup and DR's Compute Engine VMs and disks in the console (#2075):
// Schedule backup's resources, a VM's or disk's page in Vaulted backups,
// and Restore, as Google lays them out
// (https://docs.cloud.google.com/backup-disaster-recovery/docs/cloud-console/compute/compute-instance-restore,
// https://docs.cloud.google.com/backup-disaster-recovery/docs/cloud-console/compute/disk-restore).

// bdrComputeType is whether t is one of Compute Engine's types.
func bdrComputeType(t string) bool {
	return t == backupdr.ComputeInstanceResourceType || bdrDiskType(t)
}

// bdrDiskType is whether t is a zonal or a regional disk (#2206).
func bdrDiskType(t string) bool {
	return t == backupdr.ComputeDiskResourceType || t == backupdr.ComputeRegionDiskResourceType
}

// computeRegionDisks are the project's regional disks, by name, each with
// its region.
func (p backupDRProvider) computeRegionDisks(project string) map[string]string {
	out := map[string]string{}
	api, err := p.computeAPI()
	if err != nil || project == "" {
		return out
	}
	res, err := api.Call(http.MethodGet, project, "aggregated/disks", nil, nil)
	if err != nil {
		return out
	}
	items, _ := res["items"].(map[string]any)
	for _, scoped := range items {
		m, _ := scoped.(map[string]any)
		l, _ := m["disks"].([]any)
		for _, e := range l {
			o, _ := e.(map[string]any)
			if r := str(o, "region"); r != "" {
				out[str(o, "name")] = lastSegment(r)
			}
		}
	}
	return out
}

// computeAPI is the Compute Engine API, or an error when it is not served.
func (p backupDRProvider) computeAPI() (*compute.Server, error) {
	if p.compute != nil {
		if api := p.compute(); api != nil {
			return api, nil
		}
	}
	return nil, errors.New("Compute Engine is not served by this instance: start it with compute in --services")
}

// computeResources are the project's VMs (collection "instances") or disks
// ("disks"), by name, each with its zone.
func (p backupDRProvider) computeResources(project, collection string) map[string]string {
	out := map[string]string{}
	api, err := p.computeAPI()
	if err != nil || project == "" {
		return out
	}
	res, err := api.Call(http.MethodGet, project, "aggregated/"+collection, nil, nil)
	if err != nil {
		return out
	}
	items, _ := res["items"].(map[string]any)
	for _, scoped := range items {
		m, _ := scoped.(map[string]any)
		l, _ := m[collection].([]any)
		for _, e := range l {
			o, _ := e.(map[string]any)
			if str(o, "zone") == "" {
				continue // a regional disk: computeRegionDisks
			}
			out[str(o, "name")] = lastSegment(str(o, "zone"))
		}
	}
	return out
}

// bdrResourceOptions are a select's options, "name (zone)".
func bdrResourceOptions(m map[string]string) ([]string, map[string]string) {
	labels := map[string]string{}
	keys := sortedKeysOf(m)
	for _, n := range keys {
		labels[n] = n + " (" + m[n] + ")"
	}
	return keys, labels
}

// scheduleCompute applies the plan to a VM or disk.
func (p bdrVaultedProvider) scheduleCompute(ctx context.Context, project string, v map[string]string) (string, error) {
	typ := v["resourceType"]
	coll, field := "instances", "vm"
	switch typ {
	case backupdr.ComputeDiskResourceType:
		coll, field = "disks", "disk"
	case backupdr.ComputeRegionDiskResourceType:
		coll, field = "disks", "regionDisk"
	}
	name := v[field]
	if name == "" {
		return "", fmt.Errorf("choose the %s to back up", strings.ToLower(bdrTypeLabel(typ)))
	}
	var zone, region, scope string
	var ok bool
	if typ == backupdr.ComputeRegionDiskResourceType {
		region, ok = p.api.computeRegionDisks(project)[name]
		scope = "regions/" + region
	} else {
		zone, ok = p.api.computeResources(project, coll)[name]
		if ok {
			region, scope = zone[:strings.LastIndex(zone, "-")], "zones/"+zone
		}
	}
	if !ok {
		return "", fmt.Errorf("%s %s does not exist in project %s", bdrTypeLabel(typ), name, project)
	}
	if v["region"] != "" && region != v["region"] {
		return "", fmt.Errorf("%s is in %s, not %s", name, region, v["region"])
	}
	if locationOf(v["plan"]) != region {
		return "", fmt.Errorf("backup plan %s is in %s; choose a plan in %s, the resource's region", lastSegment(v["plan"]), locationOf(v["plan"]), region)
	}
	if plan, err := p.api.get(ctx, v["plan"]); err == nil && str(plan, "resourceType") != typ {
		return "", fmt.Errorf("backup plan %s protects %s, not %s", lastSegment(v["plan"]), bdrTypeLabel(str(plan, "resourceType")), bdrTypeLabel(typ))
	}
	loc := "projects/" + project + "/locations/" + region
	_, err := p.api.call(ctx, p.api.bdr, http.MethodPost, "/v1/"+loc+"/backupPlanAssociations?backupPlanAssociationId="+bdrAssocID(name),
		map[string]any{"backupPlan": v["plan"], "resourceType": typ, "resource": "projects/" + project + "/" + scope + "/" + coll + "/" + name})
	return name, err
}

// bdrComputeSummary are a VM's or disk's rows on its Vaulted backups page.
func bdrComputeSummary(s bdrSource) []console.Property {
	g := nested(s.ds, "dataSourceGcpResource")
	if bdrDiskType(str(g, "type")) {
		d := nested(g, "diskDatasourceProperties")
		return []console.Property{{Label: "Disk type", Value: lastSegment(str(d, "type"))}, {Label: "Size", Value: str(d, "sizeGb") + " GB"}}
	}
	i := nested(g, "computeInstanceDatasourceProperties")
	return []console.Property{{Label: "Machine type", Value: lastSegment(str(i, "machineType"))},
		{Label: "Disks", Value: str(i, "totalDiskCount") + " (" + str(i, "totalDiskSizeGb") + " GB)"}}
}

// bdrRestoreName is the restored resource's default name: the source's
// "followed by a time and date stamp" (disk-restore), "-restore-" and the
// time, within 63 characters.
func bdrRestoreName(source string, now time.Time) string {
	sfx := "-restore-" + now.UTC().Format("20060102150405")
	if len(source)+len(sfx) > 63 {
		source = strings.TrimRight(source[:63-len(sfx)], "-")
	}
	return source + sfx
}

// computeRestoreAction is Restore for a VM's or disk's backup: Restore
// scope (the whole VM, or one of its disks), the restore project, then the
// new resource's properties, pre-filled from the backup.
func (p bdrVaultedProvider) computeRestoreAction(ctx context.Context, project string, s bdrSource, backups []string) console.Action {
	typ := str(nested(s.ds, "dataSourceGcpResource"), "type")
	home := s.location()
	if compute.IsRegion(home) {
		// A regional disk's: its region's first zone.
		home = compute.Zones(home)[0]
	}
	zones := computeZonesOf(home)
	fields := []console.Field{}
	if backups != nil {
		fields = append(fields, console.Field{Name: "backup", Label: "Backup creation time", Type: "select", Required: true, Options: backups,
			Section: "Choose the backup"})
	}
	name := bdrRestoreName(s.instanceName(), time.Now())
	if typ == backupdr.ComputeInstanceResourceType {
		var devices []string
		if out, err := p.api.get(ctx, str(s.ds, "name")+"/backups"); err == nil {
			seen := map[string]bool{}
			for _, b := range bdrItems(out, "backups") {
				l, _ := nested(b, "computeInstanceBackupProperties")["disk"].([]any)
				for _, e := range l {
					if dev := str(e.(map[string]any), "deviceName"); dev != "" && !seen[dev] {
						seen[dev] = true
						devices = append(devices, dev)
					}
				}
			}
		}
		sort.Strings(devices)
		fields = append(fields,
			console.Field{Name: "scope", Label: "Restore scope", Type: "radio", Required: true, Section: "Restore scope",
				Options: []string{"instance", "disk"}, Default: "instance",
				OptionLabels: map[string]string{"instance": "Entire instance", "disk": "Individual disk"}},
			console.Field{Name: "device", Label: "Disk", Type: "select", Section: "Restore scope", Options: devices, ShowWhen: "scope=disk",
				Help: "The disk of the backup to restore, by its device name, to a new disk."})
	}
	fields = append(fields,
		console.Field{Name: "project", Label: "Restore project name", Type: "text", Required: true, Section: "Choose the restore destination",
			Default: project, Help: "The project the new resource is made in."},
		console.Field{Name: "zone", Label: "Zone", Type: "select", Required: true, Section: "Choose the restore destination", Options: zones,
			Default: home, Help: "The zone of the new resource."})
	if bdrDiskType(typ) {
		// Google's disk restore: --target-zone, or --target-region with
		// --replica-zones (disk-restore).
		loc := "Single zone"
		if typ == backupdr.ComputeRegionDiskResourceType {
			loc = "Regional"
		}
		fields = append(fields,
			console.Field{Name: "location", Label: "Location", Type: "radio", Section: "Choose the restore destination",
				Options: []string{"Single zone", "Regional"}, Default: loc},
			console.Field{Name: "replicaZone", Label: "Replica zone", Type: "select", Section: "Choose the restore destination", Options: zones,
				Default: secondZone(home), ShowWhen: "location=Regional", Help: "The second zone of the regional disk, in the zone's region."})
	}
	fields = append(fields,
		console.Field{Name: "name", Label: "Name", Type: "text", Required: true, Section: "Properties", Default: name,
			Pattern: `[a-z]([a-z0-9\-]{0,61}[a-z0-9])?`, Help: "The new resource's name: lowercase letters, digits and hyphens, starting with a letter."})
	if typ == backupdr.ComputeInstanceResourceType {
		mts, _ := computeMachineTypeOptions()
		fields = append(fields, console.Field{Name: "machineType", Label: "Machine type", Type: "select", Section: "Properties",
			Options: mts, Default: lastSegment(str(nested(s.ds, "dataSourceGcpResource", "computeInstanceDatasourceProperties"), "machineType")),
			ShowWhen: "scope=instance", Help: "Pre-filled with the backed up instance's."})
	}
	// Encryption (#1524): the source disk's key by default, Google-managed
	// (clearOverridesFieldMask) or another customer-managed key, as the
	// restore pages offer (compute-instance-restore, disk-restore).
	fields = append(fields,
		console.Field{Name: "encryption", Label: "Encryption", Type: "radio", Section: "Encryption", Default: "source",
			Options: []string{"source", "google", "cmek"}, OptionLabels: map[string]string{
				"source": "Same as the source disk", "google": "Google-managed encryption key", "cmek": "Customer-managed encryption key (CMEK)"},
			Help: "A restored disk uses its source disk's key unless you choose another."},
		console.Field{Name: "kmsKeyName", Label: "Customer-managed encryption key", Type: "text", Section: "Encryption", ShowWhen: "encryption=cmek",
			Help: "projects/PROJECT/locations/LOCATION/keyRings/RING/cryptoKeys/KEY, in the restored disks' region."})
	if typ == backupdr.ComputeInstanceResourceType {
		// computeInstanceRestoreProperties.instanceEncryptionKey (#2568).
		fields = append(fields, console.Field{Name: "instanceKmsKey", Label: "Customer-managed encryption key for suspended data",
			Type: "text", Section: "Encryption", ShowWhen: "scope=instance",
			Help: "Optional: the restored instance's instanceEncryptionKey, which encrypts its suspended data; the backup keeps none."},
			// computeInstanceRestoreProperties.reservationAffinity (#3053;
			// gcloud's --reservation-affinity any|none|specific and
			// --reservation), as Create an instance's Reservations.
			console.Field{Name: "reservations", Label: "Reservations", Type: "radio", Section: "Reservations", ShowWhen: "scope=instance",
				Default: reservationAuto, Options: []string{reservationAuto, reservationChoose, reservationNone},
				Help: "Automatic selection consumes a matching reservation that VMs consume automatically, if one has room; the backup keeps none."},
			console.Field{Name: "reservation", Label: "Reservation", Type: "text", Section: "Reservations", VisibleWhen: map[string]string{"scope": "instance", "reservations": reservationChoose},
				Help: "A reservation of the target zone: its name, or projects/PROJECT/reservations/NAME for one shared by another project."})
	}
	return console.Action{ID: "restore", Label: "Restore", Submit: "Restore", Steps: "continue", Fields: fields,
		Confirm: "A new " + strings.ToLower(bdrTypeLabel(typ)) + " is made from the backup; the source is not changed."}
}

// restoreEncryption sets the restore body's keys from the console's
// Encryption choice: props are the restore's properties, field their name
// in the body, devices a VM's disks by device name (nil for a disk).
func restoreEncryption(v map[string]string, body, props map[string]any, field string, devices []string) error {
	key := strings.TrimSpace(v["kmsKeyName"])
	switch v["encryption"] {
	case "google":
		path := "diskRestoreProperties.disk_encryption_key"
		if field == "computeInstanceRestoreProperties" {
			path = "computeInstanceRestoreProperties.disks.*.disk_encryption_key"
		}
		body["clearOverridesFieldMask"] = path
	case "cmek":
		if key == "" {
			return errors.New("choose the customer-managed encryption key")
		}
		if field != "computeInstanceRestoreProperties" {
			props["diskEncryptionKey"] = map[string]any{"kmsKeyName": key}
			return nil
		}
		var disks []any
		for _, d := range devices {
			disks = append(disks, map[string]any{"deviceName": d, "diskEncryptionKey": map[string]any{"kmsKeyName": key}})
		}
		props["disks"] = disks
	}
	return nil
}

// computeZonesOf are every served zone, zone's own first: a restore may
// target any zone.
func computeZonesOf(zone string) []string {
	out := []string{}
	if zone != "" {
		out = append(out, zone)
	}
	for _, r := range compute.Regions() {
		for _, z := range compute.Zones(r) {
			if z != zone {
				out = append(out, z)
			}
		}
	}
	return out
}

// computeMachineTypeOptions are the served machine types' names.
func computeMachineTypeOptions() ([]string, map[string]string) {
	var out []string
	for _, m := range compute.MachineTypes {
		out = append(out, m.Name)
	}
	return out, nil
}

// restoreCompute sends backups.restore for a VM's or disk's backup.
func (p bdrVaultedProvider) restoreCompute(ctx context.Context, s bdrSource, v map[string]string) error {
	if v["backup"] == "" {
		return errors.New("choose the backup to restore")
	}
	if v["name"] == "" || v["zone"] == "" || v["project"] == "" {
		return errors.New("give the restore project, the zone and the new resource's name")
	}
	typ := str(nested(s.ds, "dataSourceGcpResource"), "type")
	var body map[string]any
	switch {
	case typ == backupdr.ComputeInstanceResourceType && v["scope"] != "disk":
		props := map[string]any{"name": v["name"]}
		if v["machineType"] != "" {
			props["machineType"] = "zones/" + v["zone"] + "/machineTypes/" + v["machineType"]
		}
		if k := strings.TrimSpace(v["instanceKmsKey"]); k != "" {
			props["instanceEncryptionKey"] = map[string]any{"kmsKeyName": k}
		}
		aff, err := reservationAffinityBody(v["reservations"], v["reservation"])
		if err != nil {
			return err
		}
		if aff != nil {
			props["reservationAffinity"] = aff
		}
		body = map[string]any{"computeInstanceTargetEnvironment": map[string]any{"project": v["project"], "zone": v["zone"]},
			"computeInstanceRestoreProperties": props}
	case typ == backupdr.ComputeInstanceResourceType:
		if v["device"] == "" {
			return errors.New("choose the disk to restore")
		}
		body = map[string]any{"diskTargetEnvironment": map[string]any{"project": v["project"], "zone": v["zone"]},
			"diskRestoreProperties": map[string]any{"name": v["name"], "instanceBackupSource": map[string]any{"sourceDeviceName": v["device"]}}}
	case v["location"] == "Regional":
		region := v["zone"][:strings.LastIndex(v["zone"], "-")]
		body = map[string]any{"regionDiskTargetEnvironment": map[string]any{"project": v["project"], "region": region,
			"replicaZones": []any{"zones/" + v["zone"], "zones/" + v["replicaZone"]}},
			"diskRestoreProperties": map[string]any{"name": v["name"]}}
	default:
		body = map[string]any{"diskTargetEnvironment": map[string]any{"project": v["project"], "zone": v["zone"]},
			"diskRestoreProperties": map[string]any{"name": v["name"]}}
	}
	field := "diskRestoreProperties"
	var devices []string
	if _, ok := body["computeInstanceRestoreProperties"]; ok {
		field = "computeInstanceRestoreProperties"
		if out, err := p.api.get(ctx, str(s.ds, "name")+"/backups/"+v["backup"]); err == nil {
			l, _ := nested(out, "computeInstanceBackupProperties")["disk"].([]any)
			for _, e := range l {
				if m, ok := e.(map[string]any); ok && str(m, "deviceName") != "" {
					devices = append(devices, str(m, "deviceName"))
				}
			}
		}
	}
	props, _ := body[field].(map[string]any)
	if err := restoreEncryption(v, body, props, field, devices); err != nil {
		return err
	}
	_, err := p.api.call(ctx, p.api.bdr, http.MethodPost, "/v1/"+str(s.ds, "name")+"/backups/"+v["backup"]+":restore", body)
	return err
}

// secondZone is the first zone of zone's region other than zone.
func secondZone(zone string) string {
	i := strings.LastIndex(zone, "-")
	if i < 0 {
		return ""
	}
	for _, z := range compute.Zones(zone[:i]) {
		if z != zone {
			return z
		}
	}
	return ""
}

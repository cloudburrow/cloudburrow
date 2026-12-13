package main

import (
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/workloadca"
)

// A VM guest trusts the Google API relay's CA (#2689) in its own system
// store, added at each boot, as an administrator would add a corporate CA.
//
// The guest's seed init container (podManifest) runs before every boot with
// the boot disk at /disk and the CA's ConfigMap at workloadca.MountPath. It
//
//   - places the CA where the distribution's tools take extra anchors from
//     (Debian, Ubuntu and Alpine's /usr/local/share/ca-certificates; RHEL,
//     Rocky and Fedora's /etc/pki/ca-trust/source/anchors), so the guest's
//     own update-ca-certificates or update-ca-trust (and Debian's Java
//     cacerts hook) keep it;
//   - appends it, between markers it replaces on the next boot, to the
//     combined bundle those tools last wrote, so it is trusted from the
//     first boot without waiting for them;
//   - installs a oneshot unit that runs those tools early in boot; and
//   - names the system bundle in /etc/environment for the runtimes that
//     keep their own roots (Node, Python's requests, gRPC, gcloud).
//
// Without the ConfigMap (no relay), it changes nothing.

// vmCAMarker delimits what the boot step writes into a shared file.
const vmCAMarker = "cloudburrow-googleapis-relay"

// vmCAScript is the init container's step, with the boot disk at root and
// the CA at ca.
func vmCAScript(root, ca string) string {
	lines := []string{
		`D=` + root + `; CA=` + ca,
		// drop removes what an earlier boot wrote, in place (the file's
		// inode and mode kept; no sed -i, which differs between seds).
		`drop() { sed '/^# BEGIN ` + vmCAMarker + `$/,/^# END ` + vmCAMarker + `$/d' "$1" > "$1.cb-tmp" && cat "$1.cb-tmp" > "$1"; rm -f "$1.cb-tmp"; }`,
		`if [ -s "$CA" ]; then`,
		// The anchors the distribution's own tools read.
		`  if [ -d "$D/etc/pki/ca-trust/source/anchors" ]; then cp "$CA" "$D/etc/pki/ca-trust/source/anchors/` + vmCAMarker + `.pem"; fi`,
		`  if [ -d "$D/etc/ssl/certs" ]; then mkdir -p "$D/usr/local/share/ca-certificates" && cp "$CA" "$D/usr/local/share/ca-certificates/` + vmCAMarker + `.crt"; fi`,
		// The bundles, trusted from this boot on.
		`  B=""`,
		`  for f in "$D/etc/ssl/certs/ca-certificates.crt" "$D/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem"; do`,
		`    if [ -f "$f" ] && [ ! -L "$f" ]; then`,
		`      drop "$f"`,
		`      { echo "# BEGIN ` + vmCAMarker + `"; cat "$CA"; echo "# END ` + vmCAMarker + `"; } >> "$f"`,
		`      [ -n "$B" ] || B="${f#"$D"}"`,
		`    fi`,
		`  done`,
		// The distribution's tools, early in each boot.
		`  if [ -d "$D/etc/systemd/system" ]; then`,
		`    printf '%s\n' '[Unit]' 'Description=Trust the CloudBurrow Google API relay CA' 'DefaultDependencies=no' 'After=local-fs.target' 'Before=network-pre.target' '' '[Service]' 'Type=oneshot' "ExecStart=/bin/sh -c 'if command -v update-ca-certificates >/dev/null; then update-ca-certificates; fi; if command -v update-ca-trust >/dev/null; then update-ca-trust extract; fi; true'" '' '[Install]' 'WantedBy=multi-user.target' > "$D/etc/systemd/system/` + vmCAMarker + `.service"`,
		`    mkdir -p "$D/etc/systemd/system/multi-user.target.wants" && ln -sf ../` + vmCAMarker + `.service "$D/etc/systemd/system/multi-user.target.wants/` + vmCAMarker + `.service"`,
		`  fi`,
		// The runtimes with roots of their own, at the system bundle.
		`  if [ -n "$B" ] && [ -f "$D/etc/environment" ]; then`,
		`    drop "$D/etc/environment"`,
		`    { echo "# BEGIN ` + vmCAMarker + `"; echo "NODE_EXTRA_CA_CERTS=$B"; echo "REQUESTS_CA_BUNDLE=$B"; echo "GRPC_DEFAULT_SSL_ROOTS_FILE_PATH=$B"; echo "CLOUDSDK_CORE_CUSTOM_CA_CERTS_FILE=$B"; echo "# END ` + vmCAMarker + `"; } >> "$D/etc/environment"`,
		`  fi`,
		`fi`,
	}
	return strings.Join(lines, "\n")
}

// withVMCA adds the CA's volume to a guest's pod and its boot step to the
// seed init container, whose command is ["/bin/sh", "-c", script].
func withVMCA(spec map[string]any) {
	spec["volumes"] = append(spec["volumes"].([]any), map[string]any{"name": workloadca.VolumeName,
		"configMap": map[string]any{"name": workloadca.ConfigMapName, "optional": true}})
	seed := spec["initContainers"].([]any)[0].(map[string]any)
	cmd := seed["command"].([]string)
	seed["command"] = []string{cmd[0], cmd[1], cmd[2] + "\n" + vmCAScript("/disk", workloadca.MountPath+"/"+workloadca.CAFile)}
	seed["volumeMounts"] = append(seed["volumeMounts"].([]any), map[string]any{"name": workloadca.VolumeName,
		"mountPath": workloadca.MountPath, "readOnly": true})
}

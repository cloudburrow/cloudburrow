package workloadca

import (
	"fmt"
	"strconv"
	"strings"
)

// Kubernetes Engine clusters' pods (#2689).
//
// On Google Cloud a GKE pod trusts googleapis.com with its image's own
// roots; here the relay's CA is not one of them, so each GKE kind cluster
// gets a MutatingAdmissionPolicy (Kubernetes' own, CEL-evaluated, no
// webhook server; admissionregistration.k8s.io/v1, served from 1.36) that
// gives every pod created outside the kube-* namespaces what the
// instance's own workloads get: the ConfigMap's volume, mounted read-only
// at MountPath in every container and init container, and Env's variables
// that the container does not set itself. The policy's parameter is the
// ConfigMap itself, looked up in the pod's own namespace
// (parameterNotFoundAction Allow), so a pod in a namespace the ConfigMap
// has not reached yet is admitted as it is, never given variables that
// name files it cannot mount. The CLI copies the ConfigMap into each
// namespace as it appears.

// PolicyName names the MutatingAdmissionPolicy and its binding.
const PolicyName = "cloudburrow-googleapis-ca"

// SystemNamespaces are left alone: the cluster's own components.
var SystemNamespaces = []string{"kube-system", "kube-public", "kube-node-lease"}

// IsSystemNamespace reports whether ns is one of SystemNamespaces.
func IsSystemNamespace(ns string) bool {
	for _, s := range SystemNamespaces {
		if ns == s {
			return true
		}
	}
	return false
}

// Policy is the MutatingAdmissionPolicy and its binding, as YAML.
// failurePolicy Ignore: a pod the policy cannot evaluate still starts, as
// it would without the policy.
func Policy() string {
	sys := make([]string, len(SystemNamespaces))
	for i, s := range SystemNamespaces {
		sys[i] = strconv.Quote(s)
	}
	return fmt.Sprintf(`apiVersion: admissionregistration.k8s.io/v1
kind: MutatingAdmissionPolicy
metadata:
  name: %[1]s
  labels:
    cloudburrow.dev/owned: "true"
spec:
  paramKind:
    apiVersion: v1
    kind: ConfigMap
  matchConstraints:
    namespaceSelector:
      matchExpressions:
        - key: kubernetes.io/metadata.name
          operator: NotIn
          values: [%[2]s]
    resourceRules:
      - apiGroups: [""]
        apiVersions: ["v1"]
        operations: ["CREATE"]
        resources: ["pods"]
  matchConditions:
    - name: not-yet-mounted
      expression: "!has(object.spec.volumes) || !object.spec.volumes.exists(v, v.name == '%[3]s')"
  failurePolicy: Ignore
  reinvocationPolicy: Never
  mutations:
    - patchType: ApplyConfiguration
      applyConfiguration:
        expression: >-
%[4]s
---
apiVersion: admissionregistration.k8s.io/v1
kind: MutatingAdmissionPolicyBinding
metadata:
  name: %[1]s
  labels:
    cloudburrow.dev/owned: "true"
spec:
  policyName: %[1]s
  paramRef:
    name: %[5]s
    parameterNotFoundAction: Allow
---
`, PolicyName, strings.Join(sys, ", "), VolumeName, indent(policyExpression(), "          "), ConfigMapName)
}

// policyExpression is the ApplyConfiguration: the volume, and for each
// container and init container the mount and every variable of Env it does
// not set. Containers merge by name, mounts by mountPath and variables by
// name, so nothing the pod set is replaced.
func policyExpression() string {
	var b strings.Builder
	b.WriteString("Object{\n  spec: Object.spec{\n")
	fmt.Fprintf(&b, "    volumes: [Object.spec.volumes{name: %s, configMap: Object.spec.volumes.configMap{name: %s, optional: true}}],\n",
		celString(VolumeName), celString(ConfigMapName))
	b.WriteString("    containers: object.spec.containers.map(c, " + containerExpression("containers") + ")")
	b.WriteString(",\n    initContainers: has(object.spec.initContainers) ? object.spec.initContainers.map(c, " +
		containerExpression("initContainers") + ") : []")
	b.WriteString("\n  }\n}")
	return b.String()
}

// containerExpression is one container's apply configuration, c being the
// pod's container, of field (containers or initContainers).
func containerExpression(field string) string {
	typ := "Object.spec." + field
	env := Env(MountPath)
	var parts []string
	for _, k := range EnvNames() {
		parts = append(parts, fmt.Sprintf("(has(c.env) && c.env.exists(e, e.name == %s) ? [] : [%s.env{name: %s, value: %s}])",
			celString(k), typ, celString(k), celString(env[k])))
	}
	return fmt.Sprintf("%s{name: c.name, volumeMounts: [%s.volumeMounts{name: %s, mountPath: %s, readOnly: true}], env: %s}",
		typ, typ, celString(VolumeName), celString(MountPath), strings.Join(parts, " + "))
}

// celString is s as a CEL string literal.
func celString(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(s) + "'"
}

func indent(s, by string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = by + l
	}
	return strings.Join(lines, "\n")
}

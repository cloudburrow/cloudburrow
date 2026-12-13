package workloadca

import (
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// The GKE pods' policy (#2689): a MutatingAdmissionPolicy v1 and its
// binding, parsed as YAML, that leaves the kube-* namespaces alone, takes
// the ConfigMap in the pod's own namespace as its parameter (Allow when it
// is not there), and adds the volume, the mount and each variable a
// container has not set, to containers and init containers alike.
func TestPolicy2689(t *testing.T) {
	docs := strings.Split(Policy(), "\n---\n")
	if len(docs) < 2 {
		t.Fatalf("want a policy and a binding:\n%s", Policy())
	}
	var policy struct {
		APIVersion, Kind string
		Spec             struct {
			ParamKind        struct{ APIVersion, Kind string } `json:"paramKind"`
			MatchConstraints struct {
				NamespaceSelector struct {
					MatchExpressions []struct {
						Key, Operator string
						Values        []string
					} `json:"matchExpressions"`
				} `json:"namespaceSelector"`
			} `json:"matchConstraints"`
			MatchConditions []struct{ Name, Expression string } `json:"matchConditions"`
			FailurePolicy   string                              `json:"failurePolicy"`
			Mutations       []struct {
				PatchType          string                      `json:"patchType"`
				ApplyConfiguration struct{ Expression string } `json:"applyConfiguration"`
			}
		}
	}
	if err := yaml.Unmarshal([]byte(docs[0]), &policy); err != nil {
		t.Fatalf("the policy is not YAML: %v\n%s", err, docs[0])
	}
	if policy.APIVersion != "admissionregistration.k8s.io/v1" || policy.Kind != "MutatingAdmissionPolicy" {
		t.Errorf("policy kind %s %s", policy.APIVersion, policy.Kind)
	}
	if policy.Spec.ParamKind.Kind != "ConfigMap" || policy.Spec.FailurePolicy != "Ignore" {
		t.Errorf("paramKind %+v, failurePolicy %q", policy.Spec.ParamKind, policy.Spec.FailurePolicy)
	}
	me := policy.Spec.MatchConstraints.NamespaceSelector.MatchExpressions
	if len(me) != 1 || me[0].Operator != "NotIn" || strings.Join(me[0].Values, ",") != "kube-system,kube-public,kube-node-lease" {
		t.Errorf("namespace selector %+v", me)
	}
	if len(policy.Spec.Mutations) != 1 || policy.Spec.Mutations[0].PatchType != "ApplyConfiguration" {
		t.Fatalf("mutations %+v", policy.Spec.Mutations)
	}
	expr := policy.Spec.Mutations[0].ApplyConfiguration.Expression
	for _, want := range []string{
		"Object.spec.volumes{name: 'cloudburrow-googleapis-ca', configMap: Object.spec.volumes.configMap{name: 'cloudburrow-googleapis-ca', optional: true}}",
		"containers: object.spec.containers.map(c, Object.spec.containers{name: c.name, volumeMounts: [Object.spec.containers.volumeMounts{name: 'cloudburrow-googleapis-ca', mountPath: '/etc/cloudburrow/googleapis-ca', readOnly: true}]",
		"initContainers: has(object.spec.initContainers) ? object.spec.initContainers.map(c, Object.spec.initContainers{",
		"(has(c.env) && c.env.exists(e, e.name == 'JAVA_TOOL_OPTIONS') ? [] : [Object.spec.containers.env{name: 'JAVA_TOOL_OPTIONS', value: '" + JavaOptions(MountPath) + "'}])",
	} {
		if !strings.Contains(expr, want) {
			t.Errorf("the expression lacks %q:\n%s", want, expr)
		}
	}
	for _, k := range EnvNames() {
		if strings.Count(expr, "e.name == '"+k+"'") != 2 {
			t.Errorf("%s is not offered to containers and init containers once each", k)
		}
	}
	if len(policy.Spec.MatchConditions) != 1 || !strings.Contains(policy.Spec.MatchConditions[0].Expression, "v.name == 'cloudburrow-googleapis-ca'") {
		t.Errorf("match conditions %+v", policy.Spec.MatchConditions)
	}
	var binding struct {
		Kind string
		Spec struct {
			PolicyName string `json:"policyName"`
			ParamRef   struct {
				Name, Namespace         string
				ParameterNotFoundAction string `json:"parameterNotFoundAction"`
			} `json:"paramRef"`
		}
	}
	if err := yaml.Unmarshal([]byte(docs[1]), &binding); err != nil {
		t.Fatalf("the binding is not YAML: %v", err)
	}
	if binding.Kind != "MutatingAdmissionPolicyBinding" || binding.Spec.PolicyName != PolicyName ||
		binding.Spec.ParamRef.Name != ConfigMapName || binding.Spec.ParamRef.Namespace != "" || binding.Spec.ParamRef.ParameterNotFoundAction != "Allow" {
		t.Errorf("binding %+v", binding)
	}
}

func TestCELString2689(t *testing.T) {
	if got := celString(`a'b\c`); got != `'a\'b\\c'` {
		t.Errorf("celString = %s", got)
	}
}

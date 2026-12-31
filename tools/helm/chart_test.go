//go:build helm

package helm_test

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
)

func render(team string, extra ...string) ([]byte, error) {
	args := []string{
		"template", team, "../../charts/graft", "--namespace", "graft-" + team + "-system",
		"--kube-version", "1.36.0", "--set", "team=" + team,
	}
	return exec.Command("helm", append(args, extra...)...).CombinedOutput()
}

type resources map[string]unstructured.Unstructured

func decode(t *testing.T, data []byte) resources {
	t.Helper()
	objects := resources{}
	decoder := yaml.NewYAMLToJSONDecoder(bytes.NewReader(data))
	for {
		var obj unstructured.Unstructured
		if err := decoder.Decode(&obj); err == io.EOF {
			return objects
		} else if err != nil {
			t.Fatal(err)
		}
		id := strings.Join([]string{obj.GetKind(), obj.GetNamespace(), obj.GetName()}, "/")
		if _, exists := objects[id]; exists || obj.GetName() == "" {
			t.Fatalf("duplicate or unnamed resource %s", id)
		}
		objects[id] = obj
	}
}

func install(t *testing.T, team string, enabled bool) resources {
	t.Helper()
	out, err := render(team, "--set", fmt.Sprintf("requesterEnabled=%t", enabled))
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return decode(t, out)
}

func TestChartMatchesReviewedManagerAndRequester(t *testing.T) {
	actual := install(t, "alpha", true)
	replace := strings.NewReplacer(
		"graft-preview", "graft-alpha-preview",
		"graft-db", "graft-alpha-db",
		"graft-system", "graft-alpha-system",
		"localhost/graft-manager:m1", "localhost/graft-manager:m3",
	)
	for _, name := range []string{"manager/deployment.yaml", "manager/rbac.yaml", "tenancy/access.yaml"} {
		data, err := os.ReadFile("../../config/" + name)
		if err != nil {
			t.Fatal(err)
		}
		// Offline renders cannot confirm the lab StorageClass binding mode.
		if name == "manager/deployment.yaml" {
			flag := []byte("- --immediate-storage-class=graft-zfs")
			if bytes.Count(data, flag) != 1 {
				t.Fatal("expected the lab manager to wait for graft-zfs binding")
			}
			data = bytes.Replace(data, flag, nil, 1)
		}
		for key, expected := range decode(t, []byte(replace.Replace(string(data)))) {
			if expected.GetKind() == "ResourceQuota" {
				continue
			}
			if !reflect.DeepEqual(actual[key].Object, expected.Object) {
				t.Errorf("%s differs from %s", key, name)
			}
		}
	}
	for key, object := range actual {
		switch object.GetKind() {
		case "Namespace":
			if object.GetAnnotations()["helm.sh/resource-policy"] != "keep" {
				t.Errorf("uninstall could remove %s", key)
			}
		case "ClusterRoleBinding", "CustomResourceDefinition":
			t.Errorf("unexpected shared access or CRD ownership via %s", key)
		}
	}
}

func TestTeamIsolation(t *testing.T) {
	alpha := install(t, "alpha", false)
	beta := install(t, "beta", true)
	if _, bound := alpha["RoleBinding/graft-alpha-preview/graft-requester"]; bound {
		t.Error("access granted before policy verification")
	}
	for key := range alpha {
		if _, shared := beta[key]; shared {
			t.Errorf("both teams own %s", key)
		}
	}
}

func TestChartRejectsInvalidConfiguration(t *testing.T) {
	for _, tc := range []struct{ setting, diagnostic string }{
		{"team=beta", "release name"},
		{"storageClassName=standard", "graft-zfs"},
		{"policy.maxTTL=9s", "between 10s and 24h"},
		{"policy.maxTTL=1441m", "between 10s and 24h"},
		{"policy.maxTTL=25h", "between 10s and 24h"},
		{"policy.maxBranches=0", "maxBranches"},
		{"policy.templates[0]=bad/name", "templates"},
		{"policy.unknown=true", "unknown"},
	} {
		t.Run(tc.setting, func(t *testing.T) {
			out, err := render("alpha", "--set", tc.setting)
			if err == nil || !bytes.Contains(out, []byte(tc.diagnostic)) {
				t.Fatalf("expected %q, got %v\n%s", tc.diagnostic, err, out)
			}
		})
	}
}

func TestTeamPolicyOverrides(t *testing.T) {
	out, err := render("alpha", "--set", "policy.maxBranches=7,policy.maxTTL=45m,policy.templates[0]=billing",
		"--set-string", "policy.cpu=2500m,policy.memory=3Gi,policy.storage=20Gi")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	objects := decode(t, out)
	check := func(resource string, expected any, path ...string) {
		t.Helper()
		got, found, err := unstructured.NestedFieldNoCopy(objects[resource].Object, path...)
		if err != nil || !found || !reflect.DeepEqual(got, expected) {
			t.Errorf("%s %v = %v, want %v (error %v)", resource, path, got, expected, err)
		}
	}
	check("ResourceQuota/graft-alpha-preview/branch-limit", "7", "spec", "hard", "count/databasebranches.graft.dev")
	check("ResourceQuota/graft-alpha-db/runtime-budget", map[string]any{
		"requests.cpu": "2500m", "requests.memory": "3Gi", "requests.storage": "20Gi",
	}, "spec", "hard")

	const policy = "ValidatingAdmissionPolicy//graft-alpha-branches"
	const binding = "ValidatingAdmissionPolicyBinding//graft-alpha-branches"
	check(binding, "graft-alpha-branches", "spec", "policyName")
	check(binding, []any{"Deny"}, "spec", "validationActions")
	check(policy, "Fail", "spec", "failurePolicy")
	check(policy, "graft-alpha-preview", "spec", "matchConstraints", "namespaceSelector",
		"matchLabels", "kubernetes.io/metadata.name")
	rules, ok, err := unstructured.NestedSlice(objects[policy].Object, "spec", "validations")
	if err != nil || !ok {
		t.Fatalf("missing admission rules: %v", err)
	}
	for _, required := range []string{"graft-alpha-preview:graft-requester", `["billing"]`, `duration("45m")`, "metadata.finalizers", "metadata.ownerReferences"} {
		if !strings.Contains(fmt.Sprint(rules), required) {
			t.Errorf("missing %q from branch admission rules", required)
		}
	}
}

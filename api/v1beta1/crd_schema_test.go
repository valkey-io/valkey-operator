/*
Copyright 2026 Valkey Contributors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1beta1

import (
	"os"
	"reflect"
	"regexp"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
)

func readClusterCRD(t *testing.T) *unstructured.Unstructured {
	t.Helper()
	raw, err := os.ReadFile("../../config/crd/bases/valkey.io_valkeyclusters.yaml")
	if err != nil {
		t.Fatalf("read CRD: %v", err)
	}
	obj := &unstructured.Unstructured{}
	if err := k8syaml.Unmarshal(raw, &obj.Object); err != nil {
		t.Fatalf("decode CRD: %v", err)
	}
	return obj
}

func TestValkeyClusterVersionsShareOneSchema(t *testing.T) {
	obj := readClusterCRD(t)

	versions, _, err := unstructured.NestedSlice(obj.Object, "spec", "versions")
	if err != nil {
		t.Fatalf("versions: %v", err)
	}
	byName := map[string]map[string]any{}
	for _, item := range versions {
		version, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("version entry %#v is not an object", item)
		}
		name, _ := version["name"].(string)
		byName[name] = version
	}
	alpha := byName["v1alpha1"]
	beta := byName["v1beta1"]
	if alpha == nil || beta == nil {
		t.Fatalf("versions are %v", versionNames(byName))
	}

	if alpha["served"] != true || beta["served"] != true {
		t.Fatalf("served alpha=%v beta=%v", alpha["served"], beta["served"])
	}
	if alpha["storage"] != false || beta["storage"] != true {
		t.Fatalf("storage alpha=%v beta=%v", alpha["storage"], beta["storage"])
	}
	if alpha["deprecated"] != true {
		t.Fatalf("v1alpha1 deprecated=%v", alpha["deprecated"])
	}
	if alpha["deprecationWarning"] != valkeyiov1alpha1.ValkeyClusterDeprecationWarning {
		t.Fatalf("deprecationWarning %q", alpha["deprecationWarning"])
	}
	if _, deprecated := beta["deprecated"]; deprecated {
		t.Fatalf("v1beta1 is deprecated: %v", beta["deprecated"])
	}

	for _, field := range []string{"schema", "subresources", "additionalPrinterColumns"} {
		if diff := diffValues(field, alpha[field], beta[field]); diff != "" {
			t.Fatal(diff)
		}
	}
	replicas, found, err := unstructured.NestedFieldNoCopy(beta, "schema", "openAPIV3Schema", "properties", "spec", "properties", "replicas")
	if err != nil || !found || replicas == nil {
		t.Fatalf("v1beta1 spec.replicas found=%v err=%v", found, err)
	}
	users, found, err := unstructured.NestedFieldNoCopy(beta, "schema", "openAPIV3Schema", "properties", "spec", "properties", "users")
	if err != nil || !found || users == nil {
		t.Fatalf("v1beta1 spec.users found=%v err=%v", found, err)
	}

	conversion, found, err := unstructured.NestedMap(obj.Object, "spec", "conversion")
	if err != nil {
		t.Fatalf("conversion: %v", err)
	}
	if found && conversion["strategy"] != "None" {
		t.Fatalf("conversion %#v", conversion)
	}
}

// Kubernetes 1.38 rejects a CRD with a rule that loops over a list read through
// oldSelf.value(): it estimates a cost over the budget, even with maxItems. The
// API server of the default envtest version accepts such a rule.
func TestValkeyClusterRulesDoNotLoopOverOptionalOldSelf(t *testing.T) {
	versions, _, err := unstructured.NestedSlice(readClusterCRD(t).Object, "spec", "versions")
	if err != nil {
		t.Fatalf("versions: %v", err)
	}
	loop := regexp.MustCompile(`oldSelf\.value\(\)[\w.]*\.(all|exists|exists_one|map|filter)\(`)
	for _, item := range versions {
		version, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("version entry %#v is not an object", item)
		}
		rules, found, err := unstructured.NestedSlice(version, "schema", "openAPIV3Schema", "properties", "spec", "x-kubernetes-validations")
		if err != nil || !found {
			t.Fatalf("%v spec rules found=%v err=%v", version["name"], found, err)
		}
		for i, item := range rules {
			rule, ok := item.(map[string]any)
			if !ok {
				t.Fatalf("%v spec rule %d %#v is not an object", version["name"], i, item)
			}
			if text, _ := rule["rule"].(string); loop.MatchString(text) {
				t.Errorf("%v spec rule %d loops over oldSelf.value(): %s", version["name"], i, text)
			}
		}
	}
}

func versionNames(byName map[string]map[string]any) []string {
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	return names
}

func diffValues(path string, a, b any) string {
	if reflect.DeepEqual(a, b) {
		return ""
	}
	am, aok := a.(map[string]any)
	bm, bok := b.(map[string]any)
	if aok && bok {
		seen := map[string]struct{}{}
		for key := range am {
			seen[key] = struct{}{}
		}
		for key := range bm {
			seen[key] = struct{}{}
		}
		for key := range seen {
			if diff := diffValues(path+"."+key, am[key], bm[key]); diff != "" {
				return diff
			}
		}
		return ""
	}
	as, aok := a.([]any)
	bs, bok := b.([]any)
	if aok && bok {
		if len(as) != len(bs) {
			return path + ": length differs"
		}
		for i := range as {
			if diff := diffValues(path+"[]", as[i], bs[i]); diff != "" {
				return diff
			}
		}
		return ""
	}
	return path + " differs"
}

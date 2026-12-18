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

// Command crdbounds injects OpenAPI schema bounds into generated CRD manifests
// for embedded upstream Kubernetes fields (corev1.Container) that cannot carry
// kubebuilder markers directly. The Kubernetes API server uses these bounds to
// statically estimate CEL validation rule cost.
//
// Usage: go run ./hack/crdbounds <crd-yaml-path>...
package main

import (
	"bytes"
	"fmt"
	"os"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: crdbounds <crd-yaml-path>...")
		os.Exit(1)
	}
	for _, path := range os.Args[1:] {
		if err := patchFile(path); err != nil {
			fmt.Fprintf(os.Stderr, "crdbounds: %s: %v\n", path, err)
			os.Exit(1)
		}
	}
}

func patchFile(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	out, err := patchCRD(raw)
	if err != nil {
		return err
	}
	if bytes.Equal(raw, out) {
		return nil
	}
	return os.WriteFile(path, out, 0o644)
}

// patchCRD sets bounds on the embedded fields used by CEL.
// controller-gen cannot apply markers to nested corev1.Container fields.
func patchCRD(raw []byte) ([]byte, error) {
	var crd map[string]any
	if err := yaml.Unmarshal(raw, &crd); err != nil {
		return nil, err
	}
	rawVersions, _, err := unstructured.NestedFieldNoCopy(crd, "spec", "versions")
	versions, ok := rawVersions.([]any)
	if err != nil || !ok || len(versions) == 0 {
		return nil, fmt.Errorf("missing CRD versions")
	}
	for i, version := range versions {
		v, _ := version.(map[string]any)
		fields, _, _ := unstructured.NestedFieldNoCopy(v, "schema", "openAPIV3Schema", "properties", "spec",
			"properties", "containers", "items", "properties")
		container, _ := fields.(map[string]any)
		for _, bound := range []struct {
			path  []string
			key   string
			value int64
		}{
			{[]string{"volumeMounts"}, "maxItems", 128},
			{[]string{"volumeMounts", "items", "properties", "mountPath"}, "maxLength", 4096},
		} {
			field, _, _ := unstructured.NestedFieldNoCopy(container, bound.path...)
			schema, ok := field.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("version %d: missing container field %v", i, bound.path)
			}
			schema[bound.key] = bound.value
		}
	}
	out, err := yaml.Marshal(crd)
	return append([]byte("---\n"), out...), err
}

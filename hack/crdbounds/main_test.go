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

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPatchCRDIdempotentAndPreservesOrder(t *testing.T) {
	input := `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
spec:
  versions:
  - name: v1alpha1
    schema:
      openAPIV3Schema:
        properties:
          spec:
            properties:
              containers:
                items:
                  properties:
                    volumeMounts:
                      description: Pod volumes to mount.
                      items:
                        properties:
                          mountPath:
                            description: Path within the container.
                            type: string
                        type: object
                      type: array
                  type: object
                type: array
`

	first, err := patchCRD([]byte(input))
	if err != nil {
		t.Fatalf("patchCRD failed: %v", err)
	}
	got := string(first)
	for _, want := range []string{
		"                      maxItems: 128\n                      type: array",
		"                            maxLength: 4096\n                            type: string",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("expected patched YAML to contain %q, got:\n%s", want, got)
		}
	}

	second, err := patchCRD(first)
	if err != nil {
		t.Fatalf("second patchCRD failed: %v", err)
	}
	if string(second) != got {
		t.Fatalf("patchCRD is not idempotent:\nfirst:\n%s\nsecond:\n%s", got, string(second))
	}
}

func TestPatchCRDOnRepoManifestsIsNoop(t *testing.T) {
	for _, name := range []string{"valkey.io_valkeyclusters.yaml", "valkey.io_valkeynodes.yaml"} {
		path := filepath.Join("..", "..", "config", "crd", "bases", name)
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		out, err := patchCRD(raw)
		if err != nil {
			t.Fatalf("patchCRD %s: %v", name, err)
		}
		if string(out) != string(raw) {
			t.Fatalf("%s is missing expected crdbounds patches; run `make manifests`", name)
		}
	}
}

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

// Command volumeschema adds constraints to nested corev1 types that cannot
// carry project-specific controller-gen markers.
package main

import (
	"fmt"
	"log"
	"os"

	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

func main() {
	for _, path := range os.Args[1:] {
		if err := generate(path); err != nil {
			log.Fatalf("%s: %v", path, err)
		}
	}
}

func generate(path string) error {
	const objectType = "object"
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var crd struct {
		APIVersion string                                     `json:"apiVersion"`
		Kind       string                                     `json:"kind"`
		Metadata   map[string]any                             `json:"metadata"`
		Spec       apiextensions.CustomResourceDefinitionSpec `json:"spec"`
	}
	if err := yaml.UnmarshalStrict(raw, &crd); err != nil {
		return err
	}
	for _, v := range crd.Spec.Versions {
		if v.Schema == nil || v.Schema.OpenAPIV3Schema == nil {
			return fmt.Errorf("%s: missing schema", v.Name)
		}
		volumes := v.Schema.OpenAPIV3Schema.Properties["spec"].Properties["volumes"]
		if volumes.Items == nil || volumes.Items.Schema == nil {
			return fmt.Errorf("%s: missing volume items", v.Name)
		}
		item := volumes.Items.Schema
		sources := item.Properties["projected"].Properties["sources"]
		if sources.Items == nil || sources.Items.Schema == nil {
			return fmt.Errorf("%s: missing projected sources", v.Name)
		}
		projection := sources.Items.Schema
		meta := item.Properties["ephemeral"].Properties["volumeClaimTemplate"].Properties
		if item.Properties["name"].Type != "string" || projection.Type != objectType || meta["metadata"].Type != objectType {
			return fmt.Errorf("%s: unexpected volume schema", v.Name)
		}
		name := item.Properties["name"]
		name.MaxLength = new(int64(63))
		name.Pattern = "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$"
		item.Properties["name"] = name
		// A volume requires name and defaults to emptyDir without a source.
		// Each projection has exactly one source and no name.
		item.MaxProperties = new(int64(2))
		projection.MinProperties = new(int64(1))
		projection.MaxProperties = new(int64(1))
		metadata := meta["metadata"]
		stringMap := apiextensions.JSONSchemaProps{
			Type: objectType,
			AdditionalProperties: &apiextensions.JSONSchemaPropsOrBool{
				Allows: true, Schema: &apiextensions.JSONSchemaProps{Type: "string"},
			},
		}
		metadata.Properties = map[string]apiextensions.JSONSchemaProps{"labels": stringMap, "annotations": stringMap}
		meta["metadata"] = metadata
	}
	out, err := yaml.Marshal(&crd)
	if err != nil {
		return err
	}
	return os.WriteFile(path, append([]byte("---\n"), out...), 0644)
}

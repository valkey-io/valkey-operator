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
	"bytes"
	"encoding/json"
	"flag"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/valkey-io/valkey-operator/internal/controller"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

func TestImageFlags(t *testing.T) {
	const (
		valkeyFlag   = "--default-valkey-image"
		exporterFlag = "--default-exporter-image"
		valkeyArg    = valkeyFlag + "= example.com/valkey:1 "
		exporterArg  = exporterFlag + "= example.com/exporter:2 "
	)
	for _, tc := range []struct {
		name      string
		args      []string
		wantError string
	}{
		{"both set", []string{valkeyArg, exporterArg}, ""},
		{"missing Valkey", []string{exporterArg}, valkeyFlag + " must not be empty"},
		{"blank Valkey", []string{valkeyFlag + "= ", exporterArg}, valkeyFlag + " must not be empty"},
		{"missing exporter", []string{valkeyArg}, exporterFlag + " must not be empty"},
		{"blank exporter", []string{valkeyArg, exporterFlag + "= "}, exporterFlag + " must not be empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			valkey, exporter := controller.DefaultImage, controller.DefaultExporterImage
			t.Cleanup(func() { controller.DefaultImage, controller.DefaultExporterImage = valkey, exporter })

			fs := flag.NewFlagSet("manager", flag.ContinueOnError)
			imageFlags(fs)
			require.NoError(t, fs.Parse(tc.args))
			err := validateDefaultImages()
			if tc.wantError != "" {
				require.EqualError(t, err, tc.wantError)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "example.com/valkey:1", controller.DefaultImage)
			require.Equal(t, "example.com/exporter:2", controller.DefaultExporterImage)
		})
	}
}

func TestLoggerOptions(t *testing.T) {
	for _, tc := range []struct {
		name      string
		args      []string
		wantJSON  bool
		wantDebug bool
		wantV2    bool
		wantPanic bool
	}{
		{"default", nil, true, false, false, false},
		{"zap-devel", []string{"--zap-devel"}, false, true, false, true},
		{"debug level", []string{"--zap-log-level=debug"}, true, true, false, false},
		{"level 2", []string{"--zap-log-level=2"}, true, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := flag.NewFlagSet("manager", flag.ContinueOnError)
			opts := loggerOptions(fs)
			require.NoError(t, fs.Parse(tc.args))

			var buf bytes.Buffer
			log := zap.New(zap.UseFlagOptions(opts), zap.WriteTo(&buf))
			log.Info("info-line")
			log.V(1).Info("debug-line")
			log.V(2).Info("v2-line")

			first, _, _ := strings.Cut(buf.String(), "\n")
			require.Equal(t, tc.wantJSON, json.Valid([]byte(first)), "first line: %s", first)
			require.Equal(t, tc.wantDebug, strings.Contains(buf.String(), "debug-line"))
			require.Equal(t, tc.wantV2, strings.Contains(buf.String(), "v2-line"))

			// zapr reports an odd number of key/value arguments with DPanic.
			malformed := func() { log.Info("malformed", "dangling") } //nolint:logcheck // deliberately malformed
			if tc.wantPanic {
				require.Panics(t, malformed)
				return
			}
			buf.Reset()
			require.NotPanics(t, malformed)
			dpanic := strings.Index(buf.String(), `"msg":"odd number of arguments`)
			msg := strings.Index(buf.String(), `"msg":"malformed"`)
			require.GreaterOrEqual(t, dpanic, 0, buf.String())
			require.Greater(t, msg, dpanic, "dpanic entry comes before the message")
		})
	}
}

func TestPodAnnotationFlags(t *testing.T) {
	const name = "--default-pod-annotation="
	// Two values that, with the keys "a" and "b", total exactly the limit.
	half := strings.Repeat("x", apivalidation.TotalAnnotationSizeLimitB/2-1)
	for _, tc := range []struct {
		name      string
		args      []string
		want      map[string]string
		wantError string
	}{
		{"not given", nil, nil, ""},
		{"repeated", []string{name + "example.com/a=1", name + "b=2"},
			map[string]string{"example.com/a": "1", "b": "2"}, ""},
		{"value with an equals sign", []string{name + "example.com/a=x=y"},
			map[string]string{"example.com/a": "x=y"}, ""},
		{"empty value", []string{name + "example.com/a="}, map[string]string{"example.com/a": ""}, ""},
		{"no equals sign", []string{name + "example.com/a"}, nil, "is not key=value"},
		{"empty key", []string{name + "=1"}, nil, "is not a valid annotation key"},
		{"key with a space", []string{name + "example.com/a b=1"}, nil, "is not a valid annotation key"},
		{"reserved key", []string{name + "valkey.io/a=1"}, nil, "is reserved for the operator"},
		{"same key twice", []string{name + "a=1", name + "a=2"}, nil, "specified more than once"},
		{"at the size limit", []string{name + "a=" + half, name + "b=" + half}, map[string]string{"a": half, "b": half}, ""},
		{"over the size limit", []string{name + "a=" + half, name + "b=" + half + "x"},
			nil, "more than the 262144 a pod's annotations may"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previous := controller.DefaultPodAnnotations
			t.Cleanup(func() { controller.DefaultPodAnnotations = previous })
			controller.DefaultPodAnnotations = nil

			fs := flag.NewFlagSet("manager", flag.ContinueOnError)
			fs.SetOutput(&bytes.Buffer{})
			podAnnotationFlags(fs)
			err := fs.Parse(tc.args)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, controller.DefaultPodAnnotations)
		})
	}
}

/*
Copyright 2026 The Virt Platform Autopilot Authors.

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

package engine

import (
	"context"
	"errors"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/kubevirt/virt-platform-autopilot/pkg/assets"
	pkgcontext "github.com/kubevirt/virt-platform-autopilot/pkg/context"
)

func TestCRDIntrospectionFunctions(t *testing.T) {
	// Create a fake KubeDescheduler CRD with profile enums
	crd := createTestKubeDeschedulerCRD([]string{
		"LongLifecycle",
		"DevKubeVirtRelieveAndMigrate",
		"KubeVirtRelieveAndMigrate",
	})

	scheme := runtime.NewScheme()
	_ = apiextensionsv1.AddToScheme(scheme)

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(crd).
		Build()

	loader := assets.NewLoader()
	renderer := NewRenderer(loader)
	renderer.SetClient(fakeClient)

	t.Run("crdEnum extracts all enum values", func(t *testing.T) {
		funcMap := renderer.customFuncMap()
		crdEnumFunc := funcMap["crdEnum"].(func(string, string) []string)

		enums := crdEnumFunc("kubedeschedulers.operator.openshift.io", "spec.profiles")

		if len(enums) != 3 {
			t.Errorf("Expected 3 enum values, got %d", len(enums))
		}

		expected := map[string]bool{
			"LongLifecycle":                true,
			"DevKubeVirtRelieveAndMigrate": true,
			"KubeVirtRelieveAndMigrate":    true,
		}

		for _, enum := range enums {
			if !expected[enum] {
				t.Errorf("Unexpected enum value: %s", enum)
			}
		}
	})

	t.Run("crdHasEnum returns true for existing value", func(t *testing.T) {
		funcMap := renderer.customFuncMap()
		crdHasEnumFunc := funcMap["crdHasEnum"].(func(string, string, string) (bool, error))

		if found, err := crdHasEnumFunc("kubedeschedulers.operator.openshift.io", "spec.profiles", "KubeVirtRelieveAndMigrate"); err != nil || !found {
			t.Errorf("Expected KubeVirtRelieveAndMigrate to be in enum: %v", err)
		}

		if found, err := crdHasEnumFunc("kubedeschedulers.operator.openshift.io", "spec.profiles", "DevKubeVirtRelieveAndMigrate"); err != nil || !found {
			t.Errorf("Expected DevKubeVirtRelieveAndMigrate to be in enum: %v", err)
		}

		if found, err := crdHasEnumFunc("kubedeschedulers.operator.openshift.io", "spec.profiles", "LongLifecycle"); err != nil || !found {
			t.Errorf("Expected LongLifecycle to be in enum: %v", err)
		}
	})

	t.Run("crdHasEnum returns false for non-existing value", func(t *testing.T) {
		funcMap := renderer.customFuncMap()
		crdHasEnumFunc := funcMap["crdHasEnum"].(func(string, string, string) (bool, error))

		if found, err := crdHasEnumFunc("kubedeschedulers.operator.openshift.io", "spec.profiles", "NonExistentProfile"); err != nil || found {
			t.Errorf("Expected NonExistentProfile to not be in enum: %v", err)
		}
	})

	t.Run("missing schema fields are unsupported capabilities", func(t *testing.T) {
		found, err := renderer.crdHasEnumFunc()(crd.Name, "spec.missing", "Otel")
		if err != nil || found {
			t.Fatalf("missing field: found=%t, error=%v", found, err)
		}
	})

	t.Run("renders descheduler template with profile selection", func(t *testing.T) {
		template := `{{- $crdName := "kubedeschedulers.operator.openshift.io" -}}
{{- $profilesPath := "spec.profiles" -}}
{{- if crdHasEnum $crdName $profilesPath "KubeVirtRelieveAndMigrate" -}}
profile: KubeVirtRelieveAndMigrate
{{- else if crdHasEnum $crdName $profilesPath "DevKubeVirtRelieveAndMigrate" -}}
profile: DevKubeVirtRelieveAndMigrate
{{- else if crdHasEnum $crdName $profilesPath "LongLifecycle" -}}
profile: LongLifecycle
needsCustomization: true
{{- end -}}`

		ctx := &pkgcontext.RenderContext{
			HCO: pkgcontext.NewMockHCO("kubevirt-hyperconverged", "openshift-cnv"),
		}

		rendered, err := renderer.renderTemplate("test", template, ctx)
		if err != nil {
			t.Fatalf("Failed to render template: %v", err)
		}

		result := string(rendered)
		expected := "profile: KubeVirtRelieveAndMigrate"
		if result != expected {
			t.Errorf("Expected profile to be '%s', got: '%s'", expected, result)
		}
	})

	t.Run("fallback to older profile when newest not available", func(t *testing.T) {
		// Create CRD with only older profiles
		oldCRD := createTestKubeDeschedulerCRD([]string{
			"LongLifecycle",
			"DevKubeVirtRelieveAndMigrate",
		})

		oldClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(oldCRD).
			Build()

		oldRenderer := NewRenderer(loader)
		oldRenderer.SetClient(oldClient)

		template := `{{- $crdName := "kubedeschedulers.operator.openshift.io" -}}
{{- $profilesPath := "spec.profiles" -}}
{{- if crdHasEnum $crdName $profilesPath "KubeVirtRelieveAndMigrate" -}}
profile: KubeVirtRelieveAndMigrate
{{- else if crdHasEnum $crdName $profilesPath "DevKubeVirtRelieveAndMigrate" -}}
profile: DevKubeVirtRelieveAndMigrate
{{- else if crdHasEnum $crdName $profilesPath "LongLifecycle" -}}
profile: LongLifecycle
needsCustomization: true
{{- end -}}`

		ctx := &pkgcontext.RenderContext{
			HCO: pkgcontext.NewMockHCO("kubevirt-hyperconverged", "openshift-cnv"),
		}

		rendered, err := oldRenderer.renderTemplate("test", template, ctx)
		if err != nil {
			t.Fatalf("Failed to render template: %v", err)
		}

		result := string(rendered)
		expected := "profile: DevKubeVirtRelieveAndMigrate"
		if result != expected {
			t.Errorf("Expected profile to be '%s', got: '%s'", expected, result)
		}
	})
}

func TestCRDHasEnumReadFailures(t *testing.T) {
	for _, tt := range []struct {
		name    string
		readErr error
		wantErr bool
	}{
		{
			name:    "missing CRD",
			readErr: apierrors.NewNotFound(schema.GroupResource{Resource: "customresourcedefinitions"}, "test"),
		},
		{
			name:    "missing API mapping",
			readErr: &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: apiextensionsv1.GroupName, Kind: "CustomResourceDefinition"}},
		},
		{
			name:    "forbidden",
			readErr: apierrors.NewForbidden(schema.GroupResource{Resource: "customresourcedefinitions"}, "test", errors.New("denied")),
			wantErr: true,
		},
		{
			name:    "transport failure",
			readErr: errors.New("connection refused"),
			wantErr: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reader := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
				Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
					return tt.readErr
				},
			}).Build()
			renderer := NewRenderer(assets.NewLoader())
			renderer.SetClient(reader)
			_, err := renderer.renderTemplate("capability", `{{ crdHasEnum "test" "spec.outputs.lokiStack.dataModel" "Otel" }}`, &pkgcontext.RenderContext{})
			if !tt.wantErr {
				if err != nil {
					t.Fatalf("missing capability should not fail rendering: %v", err)
				}
				return
			}
			if !errors.Is(err, tt.readErr) || !strings.Contains(err.Error(), "read CustomResourceDefinition test") {
				t.Fatalf("expected contextual read failure, got %v", err)
			}
		})
	}
}

func TestExtractCRDEnumStorageVersion(t *testing.T) {
	crd := createTestKubeDeschedulerCRD([]string{"current"})
	oldVersion := createTestKubeDeschedulerCRD([]string{"obsolete"}).Spec.Versions[0]
	oldVersion.Name = "v1beta1"
	oldVersion.Storage = false
	crd.Spec.Versions = append([]apiextensionsv1.CustomResourceDefinitionVersion{oldVersion}, crd.Spec.Versions...)
	values, err := extractCRDEnum(crd, "spec.profiles")
	if err != nil || len(values) != 1 || values[0] != "current" {
		t.Fatalf("expected storage-version enum, got %v, error=%v", values, err)
	}
}

// createTestKubeDeschedulerCRD creates a fake KubeDescheduler CRD for testing
func createTestKubeDeschedulerCRD(profiles []string) *apiextensionsv1.CustomResourceDefinition {
	enumValues := make([]apiextensionsv1.JSON, len(profiles))
	for i, profile := range profiles {
		enumValues[i] = apiextensionsv1.JSON{Raw: []byte(`"` + profile + `"`)}
	}

	return &apiextensionsv1.CustomResourceDefinition{
		Name: "kubedeschedulers.operator.openshift.io",
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{
				{
					Name:    "v1",
					Storage: true,
					Schema: &apiextensionsv1.CustomResourceValidation{
						OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
							Type: "object",
							Properties: map[string]apiextensionsv1.JSONSchemaProps{
								"spec": {
									Type: "object",
									Properties: map[string]apiextensionsv1.JSONSchemaProps{
										"profiles": {
											Type: "array",
											Items: &apiextensionsv1.JSONSchemaPropsOrArray{
												Schema: &apiextensionsv1.JSONSchemaProps{
													Type: "string",
													Enum: enumValues,
												},
											},
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}
}

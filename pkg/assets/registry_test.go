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

package assets

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

func TestNewRegistry(t *testing.T) {
	t.Run("creates registry successfully", func(t *testing.T) {
		loader := NewLoader()
		registry, err := NewRegistry(loader)

		if err != nil {
			t.Fatalf("NewRegistry() error = %v", err)
		}

		if registry == nil {
			t.Fatal("NewRegistry() returned nil registry")
		}

		if registry.catalog == nil {
			t.Error("Registry catalog is nil")
		}

		if registry.loader != loader {
			t.Error("Registry loader not set correctly")
		}
	})

	t.Run("panics with nil loader", func(t *testing.T) {
		defer func() {
			if r := recover(); r == nil {
				t.Error("NewRegistry() should panic with nil loader")
			}
		}()
		_, _ = NewRegistry(nil)
	})
}

func TestVSOCKLocalActivation(t *testing.T) {
	registry, err := NewRegistry(NewLoader())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name                string
		mastersSchedulable  bool
		wantWorker, wantMCP bool
	}{
		{name: "worker only by default", wantWorker: true},
		{name: "worker and schedulable master by default", mastersSchedulable: true, wantWorker: true, wantMCP: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			evaluator := &DefaultConditionEvaluator{
				TopologyContext: map[string]any{
					"hasSchedulableMasters": tc.mastersSchedulable,
				},
			}
			for _, expected := range []struct {
				assetName string
				role      string
				want      bool
			}{
				{assetName: "vsock-local", role: "worker", want: tc.wantWorker},
				{assetName: "vsock-local-master", role: "master", want: tc.wantMCP},
			} {
				asset, err := registry.GetAsset(expected.assetName)
				if err != nil {
					t.Fatal(err)
				}
				if asset.RequiredCRD != "machineconfigs.machineconfiguration.openshift.io" || asset.Install != InstallModeAlways || asset.TemplateParams["role"] != expected.role {
					t.Fatalf("%s metadata: requiredCRD=%q install=%q role=%v", expected.assetName, asset.RequiredCRD, asset.Install, asset.TemplateParams["role"])
				}
				got, err := registry.ShouldApply(context.Background(), asset, evaluator)
				if err != nil || got != expected.want {
					t.Errorf("%s: ShouldApply = %v, want %v, err=%v", expected.assetName, got, expected.want, err)
				}
			}
		})
	}
}

func TestValidateInspectionAssetKeys(t *testing.T) {
	for _, testCase := range []struct {
		name  string
		asset string
		valid bool
	}{
		{name: "valid", asset: "cpu-manager.v1", valid: true},
		{name: "slash", asset: "cpu/manager"},
		{name: "empty", asset: ""},
		{name: "reserved index", asset: "index"},
		{name: "reserved generation", asset: "generation"},
		{name: "too long", asset: strings.Repeat("a", 249)},
		// A leading ".." is a valid character sequence but not a valid
		// ConfigMap key, so a local character class would accept a name the
		// API server then refuses to store.
		{name: "parent directory prefix", asset: "..cpu-manager"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			err := validateInspectionAssetKeys(&AssetCatalog{Assets: []AssetMetadata{{Name: testCase.asset}}})
			if testCase.valid && err != nil {
				t.Fatalf("valid asset key rejected: %v", err)
			}
			if !testCase.valid && err == nil {
				t.Fatal("invalid asset key accepted")
			}
		})
	}
}

func TestResolveNodeDisruptionPolicyDependencies(t *testing.T) {
	policy := AssetMetadata{Name: "policy", Component: "MachineConfiguration", ReconcileOrder: 1}
	consumer := AssetMetadata{
		Name:           "consumer",
		Component:      "MachineConfig",
		ReconcileOrder: 2,
		NodeDisruptionPolicy: &NodeDisruptionPolicyDependency{
			Asset: "policy",
		},
	}
	assetList := []AssetMetadata{policy, consumer}
	if err := resolveNodeDisruptionPolicyDependencies(assetList); err != nil {
		t.Fatalf("resolve valid dependency: %v", err)
	}
	if got := assetList[1].NodeDisruptionPolicy.PolicyAsset(); got == nil || got.Name != policy.Name {
		t.Fatalf("resolved policy asset = %#v, want %q", got, policy.Name)
	}

	for _, testCase := range []struct {
		name   string
		assets []AssetMetadata
		want   string
	}{
		{
			name:   "unknown policy asset",
			assets: []AssetMetadata{{Name: "consumer", Component: "MachineConfig", ReconcileOrder: 2, NodeDisruptionPolicy: &NodeDisruptionPolicyDependency{Asset: "missing"}}},
			want:   "unknown node disruption policy",
		},
		{
			name:   "empty policy asset",
			assets: []AssetMetadata{{Name: "consumer", Component: "MachineConfig", ReconcileOrder: 2, NodeDisruptionPolicy: &NodeDisruptionPolicyDependency{}}},
			want:   "empty node_disruption_policy.asset",
		},
		{
			name:   "consumer is not MachineConfig",
			assets: []AssetMetadata{{Name: "policy", Component: "MachineConfiguration", ReconcileOrder: 1}, {Name: "consumer", Component: "ConfigMap", ReconcileOrder: 2, NodeDisruptionPolicy: &NodeDisruptionPolicyDependency{Asset: "policy"}}},
			want:   "is not a MachineConfig",
		},
		{
			name:   "policy is not MachineConfiguration",
			assets: []AssetMetadata{{Name: "policy", Component: "ConfigMap", ReconcileOrder: 1}, {Name: "consumer", Component: "MachineConfig", ReconcileOrder: 2, NodeDisruptionPolicy: &NodeDisruptionPolicyDependency{Asset: "policy"}}},
			want:   "but it is a ConfigMap",
		},
		{
			name:   "policy is not first",
			assets: []AssetMetadata{{Name: "policy", Component: "MachineConfiguration", ReconcileOrder: 2}, {Name: "consumer", Component: "MachineConfig", ReconcileOrder: 2, NodeDisruptionPolicy: &NodeDisruptionPolicyDependency{Asset: "policy"}}},
			want:   "must have a lower reconcile_order",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			err := resolveNodeDisruptionPolicyDependencies(testCase.assets)
			if err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("error = %v, want %q", err, testCase.want)
			}
		})
	}
}

func TestGetAsset(t *testing.T) {
	loader := NewLoader()
	registry, err := NewRegistry(loader)
	if err != nil {
		t.Fatalf("Failed to create registry: %v", err)
	}

	t.Run("returns asset when found", func(t *testing.T) {
		// The real metadata.yaml should have assets
		// Let's get the first asset from the catalog
		if len(registry.catalog.Assets) == 0 {
			t.Skip("No assets in catalog")
		}

		expectedName := registry.catalog.Assets[0].Name
		asset, err := registry.GetAsset(expectedName)

		if err != nil {
			t.Errorf("GetAsset() error = %v", err)
		}

		if asset == nil {
			t.Fatal("GetAsset() returned nil asset")
		}

		if asset.Name != expectedName {
			t.Errorf("GetAsset() name = %s, want %s", asset.Name, expectedName)
		}
	})

	t.Run("returns error when asset not found", func(t *testing.T) {
		_, err := registry.GetAsset("non-existent-asset-12345")
		if err == nil {
			t.Error("GetAsset() should return error for non-existent asset")
		}

		expectedError := "asset non-existent-asset-12345 not found"
		if err.Error() != expectedError {
			t.Errorf("GetAsset() error = %v, want %v", err.Error(), expectedError)
		}
	})

	t.Run("handles empty asset name", func(t *testing.T) {
		_, err := registry.GetAsset("")
		if err == nil {
			t.Error("GetAsset() should return error for empty name")
		}
	})
}

func TestListAssets(t *testing.T) {
	loader := NewLoader()
	registry, err := NewRegistry(loader)
	if err != nil {
		t.Fatalf("Failed to create registry: %v", err)
	}

	t.Run("returns all assets when phase is nil", func(t *testing.T) {
		assets := registry.ListAssets(nil)

		if len(assets) != len(registry.catalog.Assets) {
			t.Errorf("ListAssets(nil) returned %d assets, want %d",
				len(assets), len(registry.catalog.Assets))
		}
	})

	t.Run("filters assets by phase", func(t *testing.T) {
		if len(registry.catalog.Assets) == 0 {
			t.Skip("No assets in catalog")
		}

		// Get the phase of the first asset
		targetPhase := registry.catalog.Assets[0].Phase
		assets := registry.ListAssets(&targetPhase)

		// All returned assets should have the target phase
		for _, asset := range assets {
			if asset.Phase != targetPhase {
				t.Errorf("ListAssets() returned asset with phase %d, want %d",
					asset.Phase, targetPhase)
			}
		}

		// Count expected assets with this phase
		expectedCount := 0
		for _, asset := range registry.catalog.Assets {
			if asset.Phase == targetPhase {
				expectedCount++
			}
		}

		if len(assets) != expectedCount {
			t.Errorf("ListAssets() returned %d assets, want %d",
				len(assets), expectedCount)
		}
	})

	t.Run("returns empty list for non-existent phase", func(t *testing.T) {
		nonExistentPhase := 99999
		assets := registry.ListAssets(&nonExistentPhase)

		if len(assets) != 0 {
			t.Errorf("ListAssets() returned %d assets for non-existent phase, want 0",
				len(assets))
		}
	})
}

func TestListAssetsByReconcileOrder(t *testing.T) {
	loader := NewLoader()
	registry, err := NewRegistry(loader)
	if err != nil {
		t.Fatalf("Failed to create registry: %v", err)
	}

	t.Run("returns assets sorted by reconcile_order", func(t *testing.T) {
		assets := registry.ListAssetsByReconcileOrder()

		if len(assets) != len(registry.catalog.Assets) {
			t.Errorf("ListAssetsByReconcileOrder() returned %d assets, want %d",
				len(assets), len(registry.catalog.Assets))
		}

		// Verify sorting
		for i := 1; i < len(assets); i++ {
			if assets[i].ReconcileOrder < assets[i-1].ReconcileOrder {
				t.Errorf("Assets not sorted: asset[%d].ReconcileOrder=%d > asset[%d].ReconcileOrder=%d",
					i-1, assets[i-1].ReconcileOrder, i, assets[i].ReconcileOrder)
			}
		}
	})

	t.Run("does not modify original catalog", func(t *testing.T) {
		originalOrder := make([]string, len(registry.catalog.Assets))
		for i, asset := range registry.catalog.Assets {
			originalOrder[i] = asset.Name
		}

		_ = registry.ListAssetsByReconcileOrder()

		// Verify original catalog unchanged
		for i, asset := range registry.catalog.Assets {
			if asset.Name != originalOrder[i] {
				t.Error("ListAssetsByReconcileOrder() modified original catalog")
			}
		}
	})
}

func TestShouldApply(t *testing.T) {
	ctx := context.Background()

	t.Run("always apply asset with no conditions", func(t *testing.T) {
		asset := &AssetMetadata{
			Name:    "test-asset",
			Install: InstallModeAlways,
		}

		evaluator := &DefaultConditionEvaluator{}

		loader := NewLoader()
		registry, _ := NewRegistry(loader)

		shouldApply, err := registry.ShouldApply(ctx, asset, evaluator)
		if err != nil {
			t.Errorf("ShouldApply() error = %v", err)
		}

		if !shouldApply {
			t.Error("ShouldApply() = false, want true for always-install with no conditions")
		}
	})

	t.Run("opt-in asset with no conditions should not apply", func(t *testing.T) {
		asset := &AssetMetadata{
			Name:    "opt-in-asset",
			Install: InstallModeOptIn,
		}

		evaluator := &DefaultConditionEvaluator{}

		loader := NewLoader()
		registry, _ := NewRegistry(loader)

		shouldApply, err := registry.ShouldApply(ctx, asset, evaluator)
		if err != nil {
			t.Errorf("ShouldApply() error = %v", err)
		}

		if shouldApply {
			t.Error("ShouldApply() = true, want false for opt-in with no conditions")
		}
	})

	t.Run("applies when all conditions are satisfied", func(t *testing.T) {
		asset := &AssetMetadata{
			Name:    "conditional-asset",
			Install: InstallModeAlways,
			Conditions: []AssetCondition{
				{
					Type:     ConditionTypeHardwareDetection,
					Detector: "gpu",
				},
				{
					Type:  ConditionTypeFeatureGate,
					Value: "gpu-passthrough",
				},
			},
		}

		evaluator := &DefaultConditionEvaluator{
			HardwareContext: map[string]bool{
				"gpu": true,
			},
			FeatureGates: map[string]bool{
				"gpu-passthrough": true,
			},
		}

		loader := NewLoader()
		registry, _ := NewRegistry(loader)

		shouldApply, err := registry.ShouldApply(ctx, asset, evaluator)
		if err != nil {
			t.Errorf("ShouldApply() error = %v", err)
		}

		if !shouldApply {
			t.Error("ShouldApply() = false, want true when all conditions satisfied")
		}
	})

	t.Run("does not apply when one condition fails", func(t *testing.T) {
		asset := &AssetMetadata{
			Name:    "conditional-asset",
			Install: InstallModeAlways,
			Conditions: []AssetCondition{
				{
					Type:     ConditionTypeHardwareDetection,
					Detector: "gpu",
				},
				{
					Type:  ConditionTypeFeatureGate,
					Value: "gpu-passthrough",
				},
			},
		}

		evaluator := &DefaultConditionEvaluator{
			HardwareContext: map[string]bool{
				"gpu": true,
			},
			FeatureGates: map[string]bool{
				"gpu-passthrough": false, // This one fails
			},
		}

		loader := NewLoader()
		registry, _ := NewRegistry(loader)

		shouldApply, err := registry.ShouldApply(ctx, asset, evaluator)
		if err != nil {
			t.Errorf("ShouldApply() error = %v", err)
		}

		if shouldApply {
			t.Error("ShouldApply() = true, want false when condition not satisfied")
		}
	})

	t.Run("returns error when condition evaluation fails", func(t *testing.T) {
		asset := &AssetMetadata{
			Name:    "invalid-condition-asset",
			Install: InstallModeAlways,
			Conditions: []AssetCondition{
				{
					Type: ConditionType("invalid-type"),
				},
			},
		}

		evaluator := &DefaultConditionEvaluator{}

		loader := NewLoader()
		registry, _ := NewRegistry(loader)

		_, err := registry.ShouldApply(ctx, asset, evaluator)
		if err == nil {
			t.Error("ShouldApply() should return error for invalid condition")
		}
	})
}

func TestCRDOptInStates(t *testing.T) {
	ctx := context.Background()
	loader := NewLoader()
	registry, err := NewRegistry(loader)
	if err != nil {
		t.Fatalf("NewRegistry() failed: %v", err)
	}

	t.Run("covers every referenced CRD exactly once", func(t *testing.T) {
		states, err := registry.CRDOptInStates(ctx, &DefaultConditionEvaluator{})
		if err != nil {
			t.Fatalf("CRDOptInStates() error = %v", err)
		}
		if len(states) == 0 {
			t.Fatal("CRDOptInStates() returned no CRDs")
		}
		if _, ok := states[""]; ok {
			t.Fatal("CRDOptInStates() returned an empty CRD name")
		}

		for _, crdName := range []string{
			"metallbs.metallb.io",
			"machineconfigs.machineconfiguration.openshift.io",
		} {
			if _, ok := states[crdName]; !ok {
				t.Fatalf("CRDOptInStates() missing %s", crdName)
			}
		}
	})

	t.Run("always-install CRD is opted in without annotation", func(t *testing.T) {
		states, err := registry.CRDOptInStates(ctx, &DefaultConditionEvaluator{})
		if err != nil {
			t.Fatalf("CRDOptInStates() error = %v", err)
		}
		if !states["machineconfigs.machineconfiguration.openshift.io"] {
			t.Fatal("CRDOptInStates() = false, want true for always-install asset")
		}
	})

	t.Run("opt-in CRD is not opted in without annotation", func(t *testing.T) {
		states, err := registry.CRDOptInStates(ctx, &DefaultConditionEvaluator{})
		if err != nil {
			t.Fatalf("CRDOptInStates() error = %v", err)
		}
		if states["metallbs.metallb.io"] {
			t.Fatal("CRDOptInStates() = true, want false without opt-in annotation")
		}
	})

	t.Run("opt-in CRD is opted in when annotation is set", func(t *testing.T) {
		evaluator := &DefaultConditionEvaluator{
			Annotations: map[string]string{
				"platform.kubevirt.io/enable-metallb": "true",
			},
		}

		states, err := registry.CRDOptInStates(ctx, evaluator)
		if err != nil {
			t.Fatalf("CRDOptInStates() error = %v", err)
		}
		if !states["metallbs.metallb.io"] {
			t.Fatal("CRDOptInStates() = false, want true with opt-in annotation")
		}
	})

	t.Run("continues when an asset condition evaluation fails", func(t *testing.T) {
		registry := &Registry{catalog: &AssetCatalog{Assets: []AssetMetadata{
			{
				Name:        "invalid-condition",
				Install:     InstallModeOptIn,
				RequiredCRD: "invalid.example.com",
				Conditions:  []AssetCondition{{Type: ConditionType("invalid")}},
			},
			{
				Name:        "always-enabled",
				Install:     InstallModeAlways,
				RequiredCRD: "enabled.example.com",
			},
		}}}

		states, err := registry.CRDOptInStates(ctx, &DefaultConditionEvaluator{})
		if err != nil {
			t.Fatalf("CRDOptInStates() error = %v, want nil", err)
		}
		if _, found := states["invalid.example.com"]; found {
			t.Fatal("CRDOptInStates() included the CRD for an asset whose conditions could not be evaluated")
		}
		if !states["enabled.example.com"] {
			t.Fatal("CRDOptInStates() did not retain the state for a later valid asset")
		}
	})
}

func TestDefaultConditionEvaluator_EvaluateCondition(t *testing.T) {
	ctx := context.Background()

	t.Run("hardware detection conditions", func(t *testing.T) {
		testHardwareDetectionConditions(ctx, t)
	})

	t.Run("feature gate conditions", func(t *testing.T) {
		testFeatureGateConditions(ctx, t)
	})

	t.Run("annotation conditions", func(t *testing.T) {
		testAnnotationConditions(ctx, t)
	})

	t.Run("image conditions", func(t *testing.T) {
		testImageConditions(ctx, t)
	})

	t.Run("hco-field-unconfigured conditions", func(t *testing.T) {
		testHCOFieldUnconfiguredConditions(ctx, t)
	})

	t.Run("topology conditions", func(t *testing.T) {
		testTopologyConditions(ctx, t)
	})

	t.Run("unknown condition type", func(t *testing.T) {
		evaluator := &DefaultConditionEvaluator{}
		condition := AssetCondition{Type: ConditionType("unknown-type")}

		_, err := evaluator.EvaluateCondition(ctx, condition)
		if err == nil {
			t.Error("EvaluateCondition() should return error for unknown condition type")
		}
	})
}

func testHardwareDetectionConditions(ctx context.Context, t *testing.T) {
	t.Helper()

	tests := []struct {
		name          string
		hardware      map[string]bool
		detector      string
		wantSatisfied bool
		wantErr       bool
	}{
		{"satisfied", map[string]bool{"gpu": true}, "gpu", true, false},
		{"not satisfied", map[string]bool{"gpu": false}, "gpu", false, false},
		{"missing detector", map[string]bool{}, "", false, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			evaluator := &DefaultConditionEvaluator{HardwareContext: tt.hardware}
			condition := AssetCondition{Type: ConditionTypeHardwareDetection, Detector: tt.detector}

			satisfied, err := evaluator.EvaluateCondition(ctx, condition)
			if (err != nil) != tt.wantErr {
				t.Errorf("EvaluateCondition() error = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr && satisfied != tt.wantSatisfied {
				t.Errorf("EvaluateCondition() = %v, want %v", satisfied, tt.wantSatisfied)
			}
		})
	}
}

func testFeatureGateConditions(ctx context.Context, t *testing.T) {
	t.Helper()

	tests := []struct {
		name          string
		gates         map[string]bool
		value         string
		wantSatisfied bool
		wantErr       bool
	}{
		{"enabled", map[string]bool{"experimental-feature": true}, "experimental-feature", true, false},
		{"disabled", map[string]bool{"experimental-feature": false}, "experimental-feature", false, false},
		{"missing value", map[string]bool{}, "", false, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			evaluator := &DefaultConditionEvaluator{FeatureGates: tt.gates}
			condition := AssetCondition{Type: ConditionTypeFeatureGate, Value: tt.value}

			satisfied, err := evaluator.EvaluateCondition(ctx, condition)
			if (err != nil) != tt.wantErr {
				t.Errorf("EvaluateCondition() error = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr && satisfied != tt.wantSatisfied {
				t.Errorf("EvaluateCondition() = %v, want %v", satisfied, tt.wantSatisfied)
			}
		})
	}
}

func testAnnotationConditions(ctx context.Context, t *testing.T) {
	t.Helper()

	tests := []struct {
		name          string
		annotations   map[string]string
		key           string
		value         string
		wantSatisfied bool
		wantErr       bool
	}{
		{"exact match", map[string]string{"enable-gpu": "true"}, "enable-gpu", "true", true, false},
		{"value mismatch", map[string]string{"enable-gpu": "false"}, "enable-gpu", "true", false, false},
		{"existence check", map[string]string{"enable-gpu": "anything"}, "enable-gpu", "", true, false},
		{"missing annotation", map[string]string{}, "missing-key", "", false, false},
		{"missing key", map[string]string{}, "", "", false, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			evaluator := &DefaultConditionEvaluator{Annotations: tt.annotations}
			condition := AssetCondition{Type: ConditionTypeAnnotation, Key: tt.key, Value: tt.value}

			satisfied, err := evaluator.EvaluateCondition(ctx, condition)
			if (err != nil) != tt.wantErr {
				t.Errorf("EvaluateCondition() error = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr && satisfied != tt.wantSatisfied {
				t.Errorf("EvaluateCondition() = %v, want %v", satisfied, tt.wantSatisfied)
			}
		})
	}
}

func testImageConditions(ctx context.Context, t *testing.T) {
	t.Helper()

	tests := []struct {
		name          string
		images        map[string]string
		key           string
		wantSatisfied bool
		wantErr       bool
	}{
		{"image present", map[string]string{"kubevirt-metrics-exporter": "quay.io/img:v1"}, "kubevirt-metrics-exporter", true, false},
		{"image absent", map[string]string{}, "kubevirt-metrics-exporter", false, false},
		{"image empty value", map[string]string{"kubevirt-metrics-exporter": ""}, "kubevirt-metrics-exporter", false, false},
		{"missing key", map[string]string{}, "", false, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			evaluator := &DefaultConditionEvaluator{Images: tt.images}
			condition := AssetCondition{Type: ConditionTypeImage, Key: tt.key}

			satisfied, err := evaluator.EvaluateCondition(ctx, condition)
			if (err != nil) != tt.wantErr {
				t.Errorf("EvaluateCondition() error = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr && satisfied != tt.wantSatisfied {
				t.Errorf("EvaluateCondition() = %v, want %v", satisfied, tt.wantSatisfied)
			}
		})
	}
}

func testHCOFieldUnconfiguredConditions(ctx context.Context, t *testing.T) {
	t.Helper()

	hcoWithKSM := map[string]any{
		"spec": map[string]any{
			"virtualization": map[string]any{
				"ksmConfiguration": map[string]any{
					"nodeLabelSelector": map[string]any{
						"matchLabels": map[string]any{"kubevirt.io/ksm": "true"},
					},
				},
			},
		},
	}

	hcoWithoutKSM := map[string]any{
		"spec": map[string]any{
			"virtualization": map[string]any{
				"certConfig": map[string]any{},
			},
		},
	}

	hcoWithNullKSM := map[string]any{
		"spec": map[string]any{
			"virtualization": map[string]any{
				"ksmConfiguration": nil,
			},
		},
	}

	hcoWithEmptyKSM := map[string]any{
		"spec": map[string]any{
			"virtualization": map[string]any{
				"ksmConfiguration": map[string]any{},
			},
		},
	}

	tests := []struct {
		name          string
		hcoObject     map[string]any
		path          string
		wantSatisfied bool
		wantErr       bool
	}{
		{"field present", hcoWithKSM, "spec.virtualization.ksmConfiguration", false, false},
		{"field absent", hcoWithoutKSM, "spec.virtualization.ksmConfiguration", true, false},
		{"field null", hcoWithNullKSM, "spec.virtualization.ksmConfiguration", true, false},
		{"field empty map (installer default)", hcoWithEmptyKSM, "spec.virtualization.ksmConfiguration", true, false},
		{"nil HCO object", nil, "spec.virtualization.ksmConfiguration", false, false},
		{"missing path", hcoWithKSM, "", false, true},
		{"nested field present", hcoWithKSM, "spec.virtualization.ksmConfiguration.nodeLabelSelector", false, false},
		{"nested field absent", hcoWithKSM, "spec.virtualization.ksmConfiguration.nonExistent", true, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			evaluator := &DefaultConditionEvaluator{HCOObject: tt.hcoObject}
			condition := AssetCondition{Type: ConditionTypeHCOFieldUnconfigured, Path: tt.path}

			satisfied, err := evaluator.EvaluateCondition(ctx, condition)
			if (err != nil) != tt.wantErr {
				t.Errorf("EvaluateCondition() error = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr && satisfied != tt.wantSatisfied {
				t.Errorf("EvaluateCondition() = %v, want %v", satisfied, tt.wantSatisfied)
			}
		})
	}
}

func testTopologyConditions(ctx context.Context, t *testing.T) {
	t.Helper()

	evaluator := &DefaultConditionEvaluator{
		TopologyContext: map[string]any{
			"hasSchedulableMasters": true,
			"isCompact":             false,
		},
	}

	tests := []struct {
		name          string
		field         string
		value         string
		wantSatisfied bool
		wantErr       bool
	}{
		{"hasSchedulableMasters true", "hasSchedulableMasters", "", true, false},
		{"isCompact false", "isCompact", "", false, false},
		{"unknown topology field", "nonExistent", "", false, false},
		{"explicit false", "isCompact", "false", true, false},
		{"empty field", "", "", false, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			condition := AssetCondition{Type: ConditionTypeTopology, Field: tt.field, Value: tt.value}
			satisfied, err := evaluator.EvaluateCondition(ctx, condition)
			if (err != nil) != tt.wantErr {
				t.Errorf("EvaluateCondition() error = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr && satisfied != tt.wantSatisfied {
				t.Errorf("EvaluateCondition() = %v, want %v", satisfied, tt.wantSatisfied)
			}
		})
	}
}

// TestNoDuplicateAssetNames validates that all assets in metadata.yaml have unique names.
// Duplicate names cause GetAsset to silently return only the first match, breaking
// the debug endpoint and making catalog entries unreachable by name.
func TestNoDuplicateAssetNames(t *testing.T) {
	loader := NewLoader()
	registry, err := NewRegistry(loader)
	if err != nil {
		t.Fatalf("Failed to create registry: %v", err)
	}

	seen := make(map[string]int) // name -> first index
	for i, asset := range registry.catalog.Assets {
		if prev, dup := seen[asset.Name]; dup {
			t.Errorf("Duplicate asset name %q at index %d (first seen at index %d)", asset.Name, i, prev)
		} else {
			seen[asset.Name] = i
		}
	}
}

// TestOptInAssetsHaveConditions validates that all opt-in assets in metadata.yaml
// have at least one condition. Opt-in assets without conditions will never be applied
// (see pkg/assets/registry.go:140-142), which is likely a configuration error.
func TestOptInAssetsHaveConditions(t *testing.T) {
	loader := NewLoader()
	registry, err := NewRegistry(loader)
	if err != nil {
		t.Fatalf("Failed to create registry: %v", err)
	}

	allAssets := registry.catalog.Assets
	policyTargets := map[string]bool{}
	for _, asset := range allAssets {
		if asset.NodeDisruptionPolicy != nil && asset.NodeDisruptionPolicy.Asset != "" {
			policyTargets[asset.NodeDisruptionPolicy.Asset] = true
		}
	}
	var violations []string

	for _, asset := range allAssets {
		// Policy assets are intentionally skipped by ordinary reconciliation.
		// Their activation follows their opt-in MachineConfig dependents while
		// the engine aggregates the MachineConfiguration singleton.
		if asset.Install == InstallModeOptIn && len(asset.Conditions) == 0 && !policyTargets[asset.Name] {
			violations = append(violations, asset.Name)
		}
	}

	if len(violations) > 0 {
		t.Errorf("Found %d opt-in asset(s) without conditions (will never be applied): %v\n"+
			"Opt-in assets require at least one condition to be activated.\n"+
			"Either add a condition or change install mode to 'always'.",
			len(violations), violations)
	}
}

func TestCrdNameFromGVK(t *testing.T) {
	tests := []struct {
		name       string
		apiVersion string
		kind       string
		want       string
	}{
		// Core API (no group)
		{"core v1 pod", "v1", "Pod", ""},
		{"core v1 service", "v1", "Service", ""},

		// Built-in API groups with .k8s.io suffix
		{"rbac clusterrole", "rbac.authorization.k8s.io/v1", "ClusterRole", ""},
		{"networking ingress", "networking.k8s.io/v1", "Ingress", ""},
		{"admissionregistration mutatingwebhook", "admissionregistration.k8s.io/v1", "MutatingWebhookConfiguration", ""},
		{"storage storageclass", "storage.k8s.io/v1", "StorageClass", ""},
		{"apiextensions crd", "apiextensions.k8s.io/v1", "CustomResourceDefinition", ""},
		{"coordination lease", "coordination.k8s.io/v1", "Lease", ""},
		{"events event", "events.k8s.io/v1", "Event", ""},

		// Built-in API groups with .apiserver.k8s.io suffix
		{"flowcontrol prioritylevelconfiguration", "flowcontrol.apiserver.k8s.io/v1", "PriorityLevelConfiguration", ""},

		// Legacy built-in API groups (no suffix)
		{"apps deployment", "apps/v1", "Deployment", ""},
		{"batch job", "batch/v1", "Job", ""},
		{"policy poddisruptionbudget", "policy/v1", "PodDisruptionBudget", ""},
		{"autoscaling hpa", "autoscaling/v2", "HorizontalPodAutoscaler", ""},

		// Custom Resource Definitions (should return CRD name)
		{"kubevirt hyperconverged", "hco.kubevirt.io/v1beta1", "HyperConverged", "hyperconvergeds.hco.kubevirt.io"},
		{"forklift controller", "forklift.konveyor.io/v1beta1", "ForkliftController", "forkliftcontrollers.forklift.konveyor.io"},
		{"metallb", "metallb.io/v1beta1", "MetalLB", "metallbs.metallb.io"},
		{"monitoring prometheusrule", "monitoring.coreos.com/v1", "PrometheusRule", "prometheusrules.monitoring.coreos.com"},
		{"openshift machineconfig", "machineconfiguration.openshift.io/v1", "MachineConfig", "machineconfigs.machineconfiguration.openshift.io"},
		{"medik8s nodehealthcheck", "remediation.medik8s.io/v1alpha1", "NodeHealthCheck", "nodehealthchecks.remediation.medik8s.io"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := crdNameFromGVK(tt.apiVersion, tt.kind)
			if got != tt.want {
				t.Errorf("crdNameFromGVK(%q, %q) = %q, want %q", tt.apiVersion, tt.kind, got, tt.want)
			}
		})
	}
}

// TestAssetBooleanStringMismatch validates that asset templates do not use bare YAML
// booleans (true/false) for CRD fields declared as type: string.
//
// When sigs.k8s.io/yaml parses bare `true`, it produces Go bool(true). SSA then
// sends a JSON boolean to the API server, which rejects it if the CRD field is
// type: string with enum ["true","false"]. The fix is to quote: "true".
func TestAssetBooleanStringMismatch(t *testing.T) {
	crdIndex := loadCRDIndex(t)
	if len(crdIndex) == 0 {
		t.Fatal("No CRDs found in test/crds/")
	}
	t.Logf("Loaded %d CRDs from test/crds/", len(crdIndex))

	loader := NewLoader()
	registry, err := NewRegistry(loader)
	if err != nil {
		t.Fatalf("Failed to create registry: %v", err)
	}

	var mismatches []string

	for _, asset := range registry.catalog.Assets {
		if asset.RequiredCRD == "" || asset.Path == "" {
			continue
		}

		crd, ok := crdIndex[asset.RequiredCRD]
		if !ok {
			continue
		}

		schema := storageVersionSchema(crd)
		if schema == nil {
			continue
		}

		content, err := loader.LoadAsset(asset.Path)
		if err != nil {
			continue
		}

		isTemplate := strings.HasSuffix(asset.Path, ".tpl") || strings.HasSuffix(asset.Path, ".tmpl")
		if isTemplate {
			content = preprocessAssetTemplate(content)
		}

		for doc := range strings.SplitSeq(string(content), "\n---\n") {
			doc = strings.TrimSpace(doc)
			if doc == "" {
				continue
			}
			var obj map[string]any
			if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
				continue
			}
			findBoolStringMismatches(obj, schema, "", asset.Name, &mismatches)
		}
	}

	if len(mismatches) > 0 {
		t.Errorf("Found %d YAML boolean(s) in CRD string fields (use quoted \"true\"/\"false\" instead):\n  %s",
			len(mismatches), strings.Join(mismatches, "\n  "))
	}
}

// loadCRDIndex walks test/crds/ and returns a map of CRD name to parsed CRD.
func loadCRDIndex(t *testing.T) map[string]*apiextensionsv1.CustomResourceDefinition {
	t.Helper()

	crdsDir := filepath.Join("..", "..", "test", "crds")
	if _, err := os.Stat(crdsDir); os.IsNotExist(err) {
		t.Skipf("test/crds/ directory not found at %s", crdsDir)
	}

	index := make(map[string]*apiextensionsv1.CustomResourceDefinition)
	_ = filepath.Walk(crdsDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || filepath.Ext(path) != ".yaml" {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		crd := &apiextensionsv1.CustomResourceDefinition{}
		if err := yaml.Unmarshal(data, crd); err != nil {
			return nil
		}
		if crd.Name != "" {
			index[crd.Name] = crd
		}
		return nil
	})
	return index
}

// storageVersionSchema returns the OpenAPI schema for the storage version of a CRD.
func storageVersionSchema(crd *apiextensionsv1.CustomResourceDefinition) *apiextensionsv1.JSONSchemaProps {
	for _, v := range crd.Spec.Versions {
		if v.Storage && v.Schema != nil {
			return v.Schema.OpenAPIV3Schema
		}
	}
	return nil
}

// findBoolStringMismatches recursively walks a parsed YAML object and checks each
// boolean leaf against the CRD schema. If the schema declares the field as type: string,
// it records a mismatch.
func findBoolStringMismatches(obj map[string]any, schema *apiextensionsv1.JSONSchemaProps, path, assetName string, mismatches *[]string) {
	if schema == nil {
		return
	}
	if schema.XPreserveUnknownFields != nil && *schema.XPreserveUnknownFields {
		return
	}

	for key, val := range obj {
		fieldPath := path + "." + key
		fieldSchema, ok := schema.Properties[key]
		if !ok {
			continue
		}

		switch v := val.(type) {
		case bool:
			if fieldSchema.Type == "string" {
				*mismatches = append(*mismatches,
					fmt.Sprintf("%s: field %s is bool but CRD declares type: string", assetName, fieldPath))
			}
		case map[string]any:
			findBoolStringMismatches(v, &fieldSchema, fieldPath, assetName, mismatches)
		case []any:
			itemSchema := arrayItemSchema(&fieldSchema)
			if itemSchema == nil {
				continue
			}
			for i, item := range v {
				if m, ok := item.(map[string]any); ok {
					findBoolStringMismatches(m, itemSchema, fmt.Sprintf("%s[%d]", fieldPath, i), assetName, mismatches)
				}
			}
		}
	}
}

// arrayItemSchema extracts the schema for array items.
func arrayItemSchema(schema *apiextensionsv1.JSONSchemaProps) *apiextensionsv1.JSONSchemaProps {
	if schema.Type != "array" || schema.Items == nil {
		return nil
	}
	return schema.Items.Schema
}

func TestFormatCondition(t *testing.T) {
	tests := []struct {
		name      string
		condition AssetCondition
		want      string
	}{
		{
			name:      "annotation",
			condition: AssetCondition{Type: ConditionTypeAnnotation, Key: "platform.kubevirt.io/enable-mtv", Value: "true"},
			want:      "platform.kubevirt.io/enable-mtv=true",
		},
		{
			name:      "feature gate",
			condition: AssetCondition{Type: ConditionTypeFeatureGate, Value: "CPUManager"},
			want:      "featureGate:CPUManager",
		},
		{
			name:      "hardware detection",
			condition: AssetCondition{Type: ConditionTypeHardwareDetection, Detector: "pciDevicesPresent"},
			want:      "hardware:pciDevicesPresent",
		},
		{
			name:      "image",
			condition: AssetCondition{Type: ConditionTypeImage, Key: "kubevirt-metrics-exporter"},
			want:      "image:kubevirt-metrics-exporter",
		},
		{
			name:      "hco field unconfigured",
			condition: AssetCondition{Type: ConditionTypeHCOFieldUnconfigured, Path: "spec.virtualization.ksmConfiguration"},
			want:      "hcoUnconfigured:spec.virtualization.ksmConfiguration",
		},
		{
			name:      "topology",
			condition: AssetCondition{Type: ConditionTypeTopology, Field: "hasSchedulableMasters"},
			want:      "topology:hasSchedulableMasters",
		},
		{
			name:      "topology with false value",
			condition: AssetCondition{Type: ConditionTypeTopology, Field: "hasSchedulableMasters", Value: "false"},
			want:      "topology:hasSchedulableMasters=false",
		},
		{
			name:      "empty annotation key",
			condition: AssetCondition{Type: ConditionTypeAnnotation, Value: "true"},
			want:      "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := FormatCondition(tt.condition); got != tt.want {
				t.Errorf("FormatCondition() = %q, want %q", got, tt.want)
			}
		})
	}
}

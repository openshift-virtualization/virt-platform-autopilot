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

package e2e

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/runtime/schema"
)

// UserOverrideFieldSpec identifies an operator-controlled field on an asset
// that the E2E tests can safely tamper with to verify patch, ignore-fields,
// and unmanaged-mode behavior.
//
// Only JSONPointer and Values are stored; all other formats (FieldPath,
// merge-patch JSON, RFC 6902 patch document) are derived via methods.
type UserOverrideFieldSpec struct {
	// JSONPointer is the RFC 6901 pointer to the field (e.g., "/metadata/labels/app").
	JSONPointer string
	// Values holds two distinct tamper values for the field, compared via
	// fmt.Sprintf("%v") to support strings, int64, and float64.
	Values [2]string
}

// FieldPath returns the unstructured nested path for reading the field,
// derived from JSONPointer with RFC 6901 unescaping (~1→/, ~0→~).
func (o UserOverrideFieldSpec) FieldPath() []string {
	parts := strings.Split(o.JSONPointer, "/")[1:]
	for i, p := range parts {
		p = strings.ReplaceAll(p, "~1", "/")
		p = strings.ReplaceAll(p, "~0", "~")
		parts[i] = p
	}
	return parts
}

func (o UserOverrideFieldSpec) jsonEncodeValue(idx int) string {
	s := o.Values[idx]
	if _, err := strconv.ParseFloat(s, 64); err == nil {
		return s
	}
	b, _ := json.Marshal(s)
	return string(b)
}

// MergePatch returns a Kubernetes merge-patch JSON that sets the field to Values[idx].
func (o UserOverrideFieldSpec) MergePatch(idx int) string {
	path := o.FieldPath()
	result := o.jsonEncodeValue(idx)
	for _, p := range slices.Backward(path) {
		result = fmt.Sprintf(`{%q:%s}`, p, result)
	}
	return result
}

// PatchDoc returns an RFC 6902 JSON Patch document that replaces the field with Values[0].
func (o UserOverrideFieldSpec) PatchDoc() string {
	return fmt.Sprintf(`[{"op":"replace","path":"%s","value":%s}]`, o.JSONPointer, o.jsonEncodeValue(0))
}

type testAsset struct {
	GVK       schema.GroupVersionKind
	Plural    string
	Name      string
	Namespace string
	// GateCRDs lists all CRDs that must be installed for this asset to exist.
	// Tests skip when any listed CRD is absent. Use multiple entries when the
	// resource type and its soft dependency come from different operators
	// (e.g. PersesDashboard requires both persesdashboards.perses.dev and
	// kubedeschedulers.operator.openshift.io).
	GateCRDs []string
	// GateAnnotation is the opt-in HCO annotation key required to install this
	// asset (Tech Preview / opt-in features). Empty for always-installed assets.
	// enableAssetGates sets it on the HCO so the resource is present for tests.
	GateAnnotation string
	ClusterScoped  bool
	Sensitive      bool
	Override       UserOverrideFieldSpec
}

func (a testAsset) webhookName() string {
	return fmt.Sprintf("autopilot-e2e-block-%s", a.Plural)
}

// sensitiveKinds mirrors the blocklist in pkg/overrides/validation.go.
// The operator rejects JSON patches on these kinds for security reasons.
// initAssets uses this map to set testAsset.Sensitive automatically so
// new assets of a sensitive kind are flagged without manual annotation.
var sensitiveKinds = map[string]bool{
	"MachineConfig":                  true,
	"ClusterRole":                    true,
	"ClusterRoleBinding":             true,
	"Role":                           true,
	"RoleBinding":                    true,
	"ServiceAccount":                 true,
	"PodSecurityPolicy":              true,
	"SecurityContextConstraints":     true,
	"ValidatingWebhookConfiguration": true,
	"MutatingWebhookConfiguration":   true,
}

// assetsUnderTest lists all phase-1 "install: always" assets from metadata.yaml.
// Used by anti-thrashing, alert, and other E2E test suites.
// Sensitive is derived automatically from sensitiveKinds.
var assetsUnderTest = initAssets([]testAsset{
	{
		// No Override: changing the MachineConfig spec can trigger an MCP rollout.
		GVK:           schema.GroupVersionKind{Group: "machineconfiguration.openshift.io", Version: "v1", Kind: "MachineConfig"},
		Plural:        "machineconfigs",
		Name:          "90-worker-vsock-local",
		ClusterScoped: true,
	},
	{
		// No Override: any field change on MachineConfig triggers an MCP rollout.
		GVK:           schema.GroupVersionKind{Group: "machineconfiguration.openshift.io", Version: "v1", Kind: "MachineConfig"},
		Plural:        "machineconfigs",
		Name:          "90-worker-swap-online",
		ClusterScoped: true,
	},
	{
		// No Override: any field change on MachineConfig triggers an MCP rollout.
		GVK:           schema.GroupVersionKind{Group: "machineconfiguration.openshift.io", Version: "v1", Kind: "MachineConfig"},
		Plural:        "machineconfigs",
		Name:          "99-openshift-machineconfig-worker-psi-karg",
		ClusterScoped: true,
	},
	{
		GVK:           schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Service"},
		Plural:        "services",
		Name:          "virt-platform-autopilot-metrics",
		Namespace:     "openshift-cnv",
		ClusterScoped: false,
		Override: UserOverrideFieldSpec{
			JSONPointer: "/metadata/labels/app",
			Values:      [2]string{"e2e-tampered", "e2e-modified"},
		},
	},
	{
		GVK:           schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1", Kind: "ServiceMonitor"},
		Plural:        "servicemonitors",
		Name:          "virt-platform-autopilot-metrics",
		Namespace:     "openshift-cnv",
		GateCRDs:      []string{"servicemonitors.monitoring.coreos.com"},
		ClusterScoped: false,
		Override: UserOverrideFieldSpec{
			JSONPointer: "/metadata/labels/app",
			Values:      [2]string{"e2e-tampered", "e2e-modified"},
		},
	},
	{
		GVK:           schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1", Kind: "PrometheusRule"},
		Plural:        "prometheusrules",
		Name:          "virt-platform-autopilot-alerts",
		Namespace:     "openshift-cnv",
		GateCRDs:      []string{"prometheusrules.monitoring.coreos.com"},
		ClusterScoped: false,
		Override: UserOverrideFieldSpec{
			JSONPointer: "/metadata/labels/role",
			Values:      [2]string{"e2e-tampered", "e2e-modified"},
		},
	},
	{
		// No Override: CRD validation ties spec.type to metadata.name (e.g. type=Logging requires name=logging).
		GVK:           schema.GroupVersionKind{Group: "observability.openshift.io", Version: "v1alpha1", Kind: "UIPlugin"},
		Plural:        "uiplugins",
		Name:          "monitoring",
		GateCRDs:      []string{"uiplugins.observability.openshift.io"},
		ClusterScoped: true,
	},
	{
		// No Override: CRD validation ties spec.type to metadata.name.
		GVK:           schema.GroupVersionKind{Group: "observability.openshift.io", Version: "v1alpha1", Kind: "UIPlugin"},
		Plural:        "uiplugins",
		Name:          "troubleshooting-panel",
		GateCRDs:      []string{"uiplugins.observability.openshift.io"},
		ClusterScoped: true,
	},
	{
		GVK:           schema.GroupVersionKind{Group: "operator.openshift.io", Version: "v1", Kind: "KubeDescheduler"},
		Plural:        "kubedeschedulers",
		Name:          "cluster",
		Namespace:     "openshift-kube-descheduler-operator",
		GateCRDs:      []string{"kubedeschedulers.operator.openshift.io"},
		ClusterScoped: false,
		Override: UserOverrideFieldSpec{
			JSONPointer: "/spec/deschedulingIntervalSeconds",
			Values:      [2]string{"120", "180"},
		},
	},
	{
		// No Override: PersesDashboard has no user-facing field outside SSA ownership.
		// Uses legacy annotation-based patch path (same as UIPlugin).
		// Requires both the Perses CRD (from COO) and the descheduler CRD: autopilot
		// only creates this dashboard when both operators are present.
		GVK:           schema.GroupVersionKind{Group: "perses.dev", Version: "v1alpha2", Kind: "PersesDashboard"},
		Plural:        "persesdashboards",
		Name:          "descheduler-memory-aware-rebalancing",
		Namespace:     "openshift-cnv",
		GateCRDs:      []string{"persesdashboards.perses.dev", "kubedeschedulers.operator.openshift.io"},
		ClusterScoped: false,
	},
	{
		// No Override: PersesDashboard has no user-facing field outside SSA ownership.
		GVK:           schema.GroupVersionKind{Group: "perses.dev", Version: "v1alpha2", Kind: "PersesDashboard"},
		Plural:        "persesdashboards",
		Name:          "autopilot-asset-health",
		Namespace:     "openshift-cnv",
		GateCRDs:      []string{"persesdashboards.perses.dev"},
		ClusterScoped: false,
	},
})

func initAssets(assets []testAsset) []testAsset {
	for i := range assets {
		assets[i].Sensitive = sensitiveKinds[assets[i].GVK.Kind]
	}
	return assets
}

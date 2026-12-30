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
	"regexp"
	"slices"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/yaml"
)

// InstallMode defines when an asset should be installed
type InstallMode string

const (
	InstallModeAlways InstallMode = "always"
	InstallModeOptIn  InstallMode = "opt-in"
)

// ConditionType defines the type of condition for asset activation
type ConditionType string

const (
	ConditionTypeHardwareDetection    ConditionType = "hardware-detection"
	ConditionTypeFeatureGate          ConditionType = "feature-gate"
	ConditionTypeKubeVirtFeatureGate  ConditionType = "kubevirt-feature-gate"
	ConditionTypeAnnotation           ConditionType = "annotation"
	ConditionTypeImage                ConditionType = "image"
	ConditionTypeHCOFieldUnconfigured ConditionType = "hco-field-unconfigured"
	ConditionTypeTopology             ConditionType = "topology"
)

// AssetCondition defines a condition that must be met for an asset to be applied
type AssetCondition struct {
	Type     ConditionType `json:"type"`
	Detector string        `json:"detector,omitempty"` // For hardware-detection
	Key      string        `json:"key,omitempty"`      // For annotation
	Value    string        `json:"value,omitempty"`    // For annotation/feature-gate
	Path     string        `json:"path,omitempty"`     // For hco-field-unconfigured (dot-separated spec path)
	Field    string        `json:"field,omitempty"`    // For topology (TopologyContext.AsMap key)
}

// FormatCondition returns a stable, human-readable representation of an asset
// condition for documentation and feature-status output.
func FormatCondition(c AssetCondition) string {
	switch c.Type {
	case ConditionTypeAnnotation:
		if c.Key == "" {
			return ""
		}
		return c.Key + "=" + c.Value
	case ConditionTypeFeatureGate:
		if c.Value == "" {
			return ""
		}
		return "featureGate:" + c.Value
	case ConditionTypeKubeVirtFeatureGate:
		if c.Value == "" {
			return ""
		}
		return "kubevirtFeatureGate:" + c.Value
	case ConditionTypeHardwareDetection:
		if c.Detector == "" {
			return ""
		}
		return "hardware:" + c.Detector
	case ConditionTypeImage:
		if c.Key == "" {
			return ""
		}
		return "image:" + c.Key
	case ConditionTypeHCOFieldUnconfigured:
		if c.Path == "" {
			return ""
		}
		return "hcoUnconfigured:" + c.Path
	case ConditionTypeTopology:
		if c.Field == "" {
			return ""
		}
		if c.Value != "" && c.Value != "true" {
			return "topology:" + c.Field + "=" + c.Value
		}
		return "topology:" + c.Field
	default:
		return ""
	}
}

// AssetMetadata defines the metadata for a managed asset
type AssetMetadata struct {
	Name                 string                          `json:"name"`
	Group                string                          `json:"group,omitempty"`    // Optional group for allowlist matching (e.g. "descheduler-loadaware")
	GateCRD              string                          `json:"gate_crd,omitempty"` // Optional additional CRD that must be present (on top of RequiredCRD)
	Path                 string                          `json:"path"`
	Phase                int                             `json:"phase"`
	Install              InstallMode                     `json:"install"`
	Component            string                          `json:"component"`
	ReconcileOrder       int                             `json:"reconcile_order"`
	Conditions           []AssetCondition                `json:"conditions,omitempty"`
	TemplateParams       map[string]string               `json:"template_params,omitempty"` // Arbitrary per-asset render parameters
	NodeDisruptionPolicy *NodeDisruptionPolicyDependency `json:"node_disruption_policy,omitempty"`
	// OmitFromGolden excludes the rendered object from the published golden
	// ConfigMap. Use it for assets whose rendered payload preserves live
	// cluster state that readers without source-object access must not see.
	OmitFromGolden  bool                       `json:"omit_from_golden,omitempty"`
	RenderedContent *unstructured.Unstructured `json:"-"` // Cached rendered content
	RequiredCRD     string                     `json:"-"` // Derived from template at load time; empty for core API types
}

// NodeDisruptionPolicyDependency opts a MachineConfig asset into rebootless
// application under the named MachineConfiguration policy asset. The policy
// remains explicit and feature-owned; the engine owns ordering, readiness, and
// the rollout-coalescing bypass.
type NodeDisruptionPolicyDependency struct {
	Asset       string         `json:"asset"`
	policyAsset *AssetMetadata `json:"-"`
}

// PolicyAsset returns the resolved MachineConfiguration policy asset.
func (d *NodeDisruptionPolicyDependency) PolicyAsset() *AssetMetadata {
	if d == nil {
		return nil
	}
	return d.policyAsset
}

// FeatureMetadata defines a user-facing feature composed of one or more assets
type FeatureMetadata struct {
	ID            string                        `json:"id"`
	Name          string                        `json:"name"`
	Description   string                        `json:"description,omitempty"`
	Maturity      string                        `json:"maturity,omitempty"`    // "dp" or "tp"; empty = auto-derive from install mode
	Assets        []string                      `json:"assets,omitempty"`      // individual asset names
	Groups        []string                      `json:"groups,omitempty"`      // asset group names
	Requires      []string                      `json:"requires,omitempty"`    // hard dependencies (feature can't function without them)
	Recommended   []string                      `json:"recommended,omitempty"` // optional integrations that improve UX/visibility
	Enablement    []FeatureEnablementControl    `json:"enablement,omitempty"`
	Prerequisites []FeaturePrerequisiteMetadata `json:"prerequisites,omitempty"`
	Rollout       *FeatureRollout               `json:"rollout,omitempty"`
}

// FeatureEnablementControl is an independently selectable explicit HCO
// annotation. Assets is optional; an empty value means all feature assets.
//
// RequiresEnablement names sibling controls that must also be configured for
// this one to do anything. It is deliberately not called requires: a feature's
// Requires lists operator names, and reusing the key one level down would read
// as a second operator list rather than a reference to another control.
type FeatureEnablementControl struct {
	ID                 string   `json:"id"`
	Label              string   `json:"label"`
	Annotation         string   `json:"annotation"`
	Value              string   `json:"value"`
	Assets             []string `json:"assets,omitempty"`
	RequiresEnablement []string `json:"requires_enablement,omitempty"`
}

// FeaturePrerequisiteMetadata names a stable, inspectable condition Console
// must surface alongside enablement controls.
type FeaturePrerequisiteMetadata struct {
	Type   string `json:"type"`
	Name   string `json:"name"`
	Reason string `json:"reason,omitempty"`
}

// FeatureRollout declares the strongest disruption an administrator should
// expect from this feature. ExpectedDisruption is one of none, serviceRestart,
// nodeDrainRequired, nodeRebootPossible, nodeRebootRequired, or unknown. NDP
// coverage is derived from MachineConfig assets.
type FeatureRollout struct {
	ExpectedDisruption string   `json:"expected_disruption"`
	Coverage           string   `json:"coverage,omitempty"`
	PolicyAssetIDs     []string `json:"policy_asset_ids,omitempty"`
}

// FrameworkMetadata defines the maturity of the autopilot framework itself
type FrameworkMetadata struct {
	Maturity string `json:"maturity,omitempty"` // "dp", "tp", or empty (GA)
	OptIn    string `json:"opt_in,omitempty"`   // global opt-in annotation; empty when GA
}

// AssetCatalog contains all asset metadata
type AssetCatalog struct {
	Assets         []AssetMetadata   `json:"assets"`
	Framework      FrameworkMetadata `json:"framework"`
	ExcludedAssets []string          `json:"excluded_assets,omitempty"`
	Features       []FeatureMetadata `json:"features"`
}

// Registry manages the asset catalog and provides querying capabilities
type Registry struct {
	catalog *AssetCatalog
	loader  *Loader
}

// NewRegistry creates a new asset registry
func NewRegistry(loader *Loader) (*Registry, error) {
	// Load metadata.yaml
	data, err := loader.LoadAsset("active/metadata.yaml")
	if err != nil {
		return nil, fmt.Errorf("failed to load asset catalog: %w", err)
	}

	catalog := &AssetCatalog{}
	if err := yaml.Unmarshal(data, catalog); err != nil {
		return nil, fmt.Errorf("failed to parse asset catalog: %w", err)
	}
	if err := validateInspectionAssetKeys(catalog); err != nil {
		return nil, err
	}

	// Derive RequiredCRD for each asset by parsing its template
	for i := range catalog.Assets {
		asset := &catalog.Assets[i]
		if asset.Path == "" {
			continue
		}
		content, err := loader.LoadAsset(asset.Path)
		if err != nil {
			continue // non-fatal; RequiredCRD stays empty
		}
		asset.RequiredCRD = extractRequiredCRD(content, strings.HasSuffix(asset.Path, ".tpl"))
	}
	if err := resolveNodeDisruptionPolicyDependencies(catalog.Assets); err != nil {
		return nil, err
	}
	for _, feature := range catalog.Features {
		if err := validateFeatureControls(feature, catalog.Assets); err != nil {
			return nil, err
		}
	}

	return &Registry{
		catalog: catalog,
		loader:  loader,
	}, nil
}

// validateInspectionAssetKeys keeps the stable asset ID usable as the
// <asset-id>.json key in the published golden ConfigMap. The key rule comes
// from apimachinery rather than a local pattern: a hand-rolled character class
// misses the leading-".." rejection, so a name like "..example" would pass
// here and have its publication refused by the API server instead.
// index and generation are reserved for the publisher's own entries.
func validateInspectionAssetKeys(catalog *AssetCatalog) error {
	for _, asset := range catalog.Assets {
		if asset.Name == "" || asset.Name == "index" || asset.Name == "generation" {
			return fmt.Errorf("asset name %q cannot be used as an inspection ConfigMap data key", asset.Name)
		}
		if errs := validation.IsConfigMapKey(asset.Name + ".json"); len(errs) > 0 {
			return fmt.Errorf("asset name %q cannot be used as an inspection ConfigMap data key: %s", asset.Name, strings.Join(errs, "; "))
		}
	}
	return nil
}

func resolveNodeDisruptionPolicyDependencies(assetList []AssetMetadata) error {
	assetsByName := make(map[string]*AssetMetadata, len(assetList))
	for i := range assetList {
		assetsByName[assetList[i].Name] = &assetList[i]
	}

	for i := range assetList {
		asset := &assetList[i]
		dependency := asset.NodeDisruptionPolicy
		if dependency == nil {
			continue
		}
		if asset.Component != "MachineConfig" {
			return fmt.Errorf("asset %q declares node_disruption_policy but is not a MachineConfig", asset.Name)
		}
		if dependency.Asset == "" {
			return fmt.Errorf("MachineConfig asset %q has an empty node_disruption_policy.asset", asset.Name)
		}
		policyAsset := assetsByName[dependency.Asset]
		if policyAsset == nil {
			return fmt.Errorf("MachineConfig asset %q references unknown node disruption policy asset %q", asset.Name, dependency.Asset)
		}
		if policyAsset.Component != "MachineConfiguration" {
			return fmt.Errorf("MachineConfig asset %q references %q as a node disruption policy, but it is a %s", asset.Name, dependency.Asset, policyAsset.Component)
		}
		if policyAsset.ReconcileOrder >= asset.ReconcileOrder {
			return fmt.Errorf("MachineConfig asset %q node disruption policy asset %q must have a lower reconcile_order", asset.Name, dependency.Asset)
		}
		dependency.policyAsset = policyAsset
	}
	return nil
}

// GetAsset returns asset metadata by name
func (r *Registry) GetAsset(name string) (*AssetMetadata, error) {
	for i := range r.catalog.Assets {
		if r.catalog.Assets[i].Name == name {
			return &r.catalog.Assets[i], nil
		}
	}
	return nil, fmt.Errorf("asset %s not found", name)
}

// ListAssets returns all assets, optionally filtered by phase
func (r *Registry) ListAssets(phase *int) []AssetMetadata {
	if phase == nil {
		return r.catalog.Assets
	}

	var filtered []AssetMetadata
	for _, asset := range r.catalog.Assets {
		if asset.Phase == *phase {
			filtered = append(filtered, asset)
		}
	}
	return filtered
}

// ListAssetsByReconcileOrder returns assets sorted by reconcile_order
func (r *Registry) ListAssetsByReconcileOrder() []AssetMetadata {
	sorted := make([]AssetMetadata, len(r.catalog.Assets))
	copy(sorted, r.catalog.Assets)

	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].ReconcileOrder < sorted[j].ReconcileOrder
	})

	return sorted
}

// ShouldApply determines if an asset should be applied based on its conditions
func (r *Registry) ShouldApply(ctx context.Context, asset *AssetMetadata, evalContext ConditionEvaluator) (bool, error) {
	// Always apply if install mode is "always" and no conditions
	if asset.Install == InstallModeAlways && len(asset.Conditions) == 0 {
		return true, nil
	}

	// For opt-in assets, check if explicitly enabled
	if asset.Install == InstallModeOptIn && len(asset.Conditions) == 0 {
		return false, nil // Opt-in requires explicit condition
	}

	// Evaluate all conditions (AND logic - all must be true)
	for _, condition := range asset.Conditions {
		satisfied, err := evalContext.EvaluateCondition(ctx, condition)
		if err != nil {
			return false, fmt.Errorf("failed to evaluate condition %v for asset %s: %w", condition, asset.Name, err)
		}

		if !satisfied {
			return false, nil
		}
	}

	return true, nil
}

// CRDOptInStates maps every CRD referenced by a declared asset (RequiredCRD or
// GateCRD) to whether at least one asset depending on it is enabled.
// Always-install assets count as opted in; opt-in assets require satisfied conditions.
func (r *Registry) CRDOptInStates(ctx context.Context, eval ConditionEvaluator) (map[string]bool, error) {
	states := make(map[string]bool)
	logger := log.FromContext(ctx)

	for i := range r.catalog.Assets {
		asset := &r.catalog.Assets[i]
		if asset.RequiredCRD == "" && asset.GateCRD == "" {
			continue
		}

		optedIn := asset.Install == InstallModeAlways
		if !optedIn {
			var err error
			if optedIn, err = r.ShouldApply(ctx, asset, eval); err != nil {
				logger.Error(err, "Failed to evaluate asset conditions, skipping dependency metrics for asset", "asset", asset.Name)
				continue
			}
		}

		for _, crdName := range []string{asset.RequiredCRD, asset.GateCRD} {
			if crdName != "" {
				states[crdName] = states[crdName] || optedIn
			}
		}
	}

	return states, nil
}

// IsManagedCRD reports whether crdName is the required CRD of at least one declared asset.
// Used by the CRD event handler to decide whether a CRD install/removal is relevant.
func (r *Registry) IsManagedCRD(crdName string) bool {
	if crdName == "" {
		return false
	}

	return slices.ContainsFunc(r.catalog.Assets, func(asset AssetMetadata) bool {
		return asset.RequiredCRD == crdName || asset.GateCRD == crdName
	})
}

// GetAssetsByCRD return list of assets that requires a certain CRD
func (r *Registry) GetAssetsByCRD(crdName string) []string {
	if crdName == "" {
		return nil
	}

	return slices.Collect(func(yield func(assetName string) bool) {
		for asset := range slices.Values(r.catalog.Assets) {
			if asset.RequiredCRD != crdName && asset.GateCRD != crdName {
				continue
			}

			if !yield(asset.Name) {
				return
			}
		}
	})
}

// extractRequiredCRD parses raw asset content and returns the CRD name
// ("<plural>.<group>") for the first Kubernetes object it finds.
// Returns "" for core API types (apiVersion without a group) or unparseable content.
func extractRequiredCRD(content []byte, isTemplate bool) string {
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
		apiVersion, _ := obj["apiVersion"].(string)
		kind, _ := obj["kind"].(string)
		if apiVersion == "" || kind == "" {
			continue
		}
		return crdNameFromGVK(apiVersion, kind)
	}
	return ""
}

// crdNameFromGVK derives the CRD name from an apiVersion+kind pair.
// Returns "" for core API group types (e.g. apiVersion "v1") which have no CRD.
func crdNameFromGVK(apiVersion, kind string) string {
	parts := strings.SplitN(apiVersion, "/", 2)
	if len(parts) == 1 {
		return "" // core API, no CRD
	}

	// Built-in Kubernetes API groups (not CRDs).
	// All Kubernetes-owned groups use the .k8s.io or .apiserver.k8s.io suffix.
	group := parts[0]
	if strings.HasSuffix(group, ".k8s.io") || strings.HasSuffix(group, ".apiserver.k8s.io") {
		return ""
	}

	// Legacy built-in groups that predate the .k8s.io convention.
	switch group {
	case "apps", "batch", "policy", "autoscaling":
		return ""
	}

	return pluralizeKind(kind) + "." + parts[0]
}

// pluralizeKind converts a Kind to its lowercase plural resource name.
func pluralizeKind(kind string) string {
	k := strings.ToLower(kind)
	switch k {
	case "nodehealthcheck":
		return "nodehealthchecks"
	case "machineconfig":
		return "machineconfigs"
	case "kubedescheduler":
		return "kubedeschedulers"
	case "securitycontextconstraints":
		return "securitycontextconstraints"
	case "migrationpolicy":
		return "migrationpolicies"
	default:
		if strings.HasSuffix(k, "s") || strings.HasSuffix(k, "x") || strings.HasSuffix(k, "ch") {
			return k + "es"
		}
		return k + "s"
	}
}

// preprocessAssetTemplate strips Go template directives so the result can be
// parsed as valid YAML. Mirrors the logic used by the RBAC generator.
func preprocessAssetTemplate(content []byte) []byte {
	lines := strings.Split(string(content), "\n")
	var filtered []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "{{") && strings.HasSuffix(trimmed, "}}") {
			continue
		}
		filtered = append(filtered, line)
	}
	content = []byte(strings.Join(filtered, "\n"))
	backtickRe := regexp.MustCompile("\\{\\{`[^`]*`\\}\\}")
	content = backtickRe.ReplaceAll(content, []byte(`dummy-value`))
	exprRe := regexp.MustCompile(`\{\{[^}]+\}\}`)
	return exprRe.ReplaceAll(content, []byte(`dummy-value`))
}

// ConditionEvaluator defines the interface for evaluating asset conditions
type ConditionEvaluator interface {
	EvaluateCondition(ctx context.Context, condition AssetCondition) (bool, error)
}

// DefaultConditionEvaluator provides default condition evaluation logic
type DefaultConditionEvaluator struct {
	HardwareContext map[string]bool // Hardware detection results
	FeatureGates    map[string]bool // Feature gate states
	KVFeatureGates  []string
	Annotations     map[string]string // Annotation values
	Images          map[string]string // Container images from RELATED_IMAGE_* env vars
	HCOObject       map[string]any    // Raw HCO unstructured object for field inspection
	TopologyContext map[string]any    // Topology flags from TopologyContext.AsMap()
}

// EvaluateCondition evaluates a single condition
func (e *DefaultConditionEvaluator) EvaluateCondition(ctx context.Context, condition AssetCondition) (bool, error) {
	switch condition.Type {
	case ConditionTypeHardwareDetection:
		if condition.Detector == "" {
			return false, fmt.Errorf("hardware-detection condition requires detector field")
		}
		detected, ok := e.HardwareContext[condition.Detector]
		return ok && detected, nil

	case ConditionTypeFeatureGate:
		if condition.Value == "" {
			return false, fmt.Errorf("feature-gate condition requires value field")
		}
		enabled, ok := e.FeatureGates[condition.Value]
		return ok && enabled, nil

	case ConditionTypeKubeVirtFeatureGate:
		if condition.Value == "" {
			return false, fmt.Errorf("kubevirt-feature-gate condition requires value field")
		}

		return slices.Contains(e.KVFeatureGates, condition.Value), nil

	case ConditionTypeAnnotation:
		if condition.Key == "" {
			return false, fmt.Errorf("annotation condition requires key field")
		}
		actualValue, ok := e.Annotations[condition.Key]
		if !ok {
			return false, nil
		}
		// If no value specified, just check existence
		if condition.Value == "" {
			return true, nil
		}
		return actualValue == condition.Value, nil

	case ConditionTypeImage:
		if condition.Key == "" {
			return false, fmt.Errorf("image condition requires key field")
		}
		img, ok := e.Images[condition.Key]
		return ok && img != "", nil

	case ConditionTypeHCOFieldUnconfigured:
		return e.evaluateHCOFieldUnconfigured(condition)

	case ConditionTypeTopology:
		return e.evaluateTopology(condition)

	default:
		return false, fmt.Errorf("unknown condition type: %s", condition.Type)
	}
}

func (e *DefaultConditionEvaluator) evaluateHCOFieldUnconfigured(condition AssetCondition) (bool, error) {
	if condition.Path == "" {
		return false, fmt.Errorf("hco-field-unconfigured condition requires path field")
	}
	if e.HCOObject == nil {
		return false, nil
	}
	fields := strings.Split(condition.Path, ".")
	val, found, _ := unstructured.NestedFieldNoCopy(e.HCOObject, fields...)
	if !found || val == nil {
		return true, nil
	}
	if m, ok := val.(map[string]any); ok && len(m) == 0 {
		return true, nil
	}
	return false, nil
}

func (e *DefaultConditionEvaluator) evaluateTopology(condition AssetCondition) (bool, error) {
	if condition.Field == "" {
		return false, fmt.Errorf("topology condition requires field")
	}
	if e.TopologyContext == nil {
		return false, nil
	}
	val, ok := e.TopologyContext[condition.Field]
	if !ok {
		return false, nil
	}
	boolVal, ok := val.(bool)
	if !ok {
		return false, fmt.Errorf("topology field %q is not a boolean", condition.Field)
	}
	if condition.Value == "false" {
		return !boolVal, nil
	}
	return boolVal, nil
}

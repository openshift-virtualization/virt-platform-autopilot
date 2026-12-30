// Package status records the bounded Autopilot inspection view in memory.
package status

import (
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/kubevirt/virt-platform-autopilot/pkg/assets"
	pkgcontext "github.com/kubevirt/virt-platform-autopilot/pkg/context"
)

const (
	AssetReasonNotRenderable                       = "notRenderable"
	AssetReasonRootExclusion                       = "rootExclusion"
	AssetReasonNodeDisruptionPolicyPending         = "nodeDisruptionPolicyPending"
	AssetReasonReconciliationPaused                = "reconciliationPaused"
	AssetReasonUserOptOut                          = "userOptOut"
	AssetReasonDriftDetectionFailed                = "driftDetectionFailed"
	AssetReasonMachineConfigRollout                = "machineConfigRollout"
	AssetReasonDetected                            = "detected"
	AssetReasonNamespaceNotFound                   = "namespaceNotFound"
	AssetReasonApplyFailed                         = "applyFailed"
	AssetReasonMissingCRD                          = "missingCRD"
	AssetReasonDependencyCheckFailed               = "dependencyCheckFailed"
	AssetReasonConditionEvaluationFailed           = "conditionEvaluationFailed"
	AssetReasonConditionNotMet                     = "conditionNotMet"
	AssetReasonNodeDisruptionPolicyAggregationFail = "nodeDisruptionPolicyAggregationFailed"
	AssetReasonNodeDisruptionPolicyApplyFail       = "nodeDisruptionPolicyApplyFailed"
)

// AssetReasonCodes is the complete, versioned set of machine-readable asset
// reasons. The emitting sites reference the constants above; the schema test
// validates this list against the published contract.
var AssetReasonCodes = []string{
	AssetReasonNotRenderable, AssetReasonRootExclusion, AssetReasonNodeDisruptionPolicyPending, AssetReasonReconciliationPaused, AssetReasonUserOptOut,
	AssetReasonDriftDetectionFailed, AssetReasonMachineConfigRollout, AssetReasonDetected, AssetReasonNamespaceNotFound, AssetReasonApplyFailed,
	AssetReasonMissingCRD, AssetReasonDependencyCheckFailed, AssetReasonConditionEvaluationFailed, AssetReasonConditionNotMet,
	AssetReasonNodeDisruptionPolicyAggregationFail, AssetReasonNodeDisruptionPolicyApplyFail,
}

type Asset struct {
	ID                 string     `json:"id,omitempty"`
	APIVersion         string     `json:"apiVersion"`
	Kind               string     `json:"kind"`
	Name               string     `json:"name"`
	Namespace          string     `json:"namespace"`
	State              string     `json:"state"`
	Reason             string     `json:"reason,omitempty"`
	LastTransitionTime time.Time  `json:"lastTransitionTime"`
	LastDriftTime      *time.Time `json:"lastDriftTime,omitempty"`
	GoldenKey          string     `json:"goldenKey,omitempty"`
	// SharedObject identifies a logical sidecar whose desired slice is merged
	// into the target object shared with other Autopilot assets.
	SharedObject bool   `json:"sharedObject,omitempty"`
	SharedPath   string `json:"sharedPath,omitempty"`
}

type Response struct {
	APIVersion              string     `json:"apiVersion"`
	Generation              uint64     `json:"generation"`
	State                   string     `json:"state"`
	Reason                  string     `json:"reason,omitempty"`
	ObservedAt              *time.Time `json:"observedAt,omitempty"`
	Ready                   bool       `json:"ready"`
	LastSuccessfulReconcile *time.Time `json:"lastSuccessfulReconcile,omitempty"`
	LastFailedReconcile     *time.Time `json:"lastFailedReconcile,omitempty"`
	Stale                   bool       `json:"stale"`
	Truncated               bool       `json:"truncated,omitempty"`
	TruncationReason        string     `json:"truncationReason,omitempty"`
	Features                []Feature  `json:"features"`
	Assets                  []Asset    `json:"assets"`
}
type Feature struct {
	ID             string            `json:"id"`
	Name           string            `json:"name"`
	Description    string            `json:"description"`
	Maturity       string            `json:"maturity"`
	Install        string            `json:"install"`
	Requires       []string          `json:"requires,omitempty"`
	Recommended    []string          `json:"recommended,omitempty"`
	Assets         []string          `json:"assets"`
	Enablement     *Enablement       `json:"enablement,omitempty"`
	Rollout        *Rollout          `json:"rollout,omitempty"`
	Availability   string            `json:"availability"`
	Reason         string            `json:"reason,omitempty"`
	Evidence       []FeatureEvidence `json:"evidence"`
	enabled        bool
	assessedAssets []string
}

// FeatureEvidence lets clients explain an availability decision without
// reproducing the operator's feature-to-asset mapping.
type FeatureEvidence struct {
	AssetID string `json:"assetID"`
	State   string `json:"state"`
	Reason  string `json:"reason,omitempty"`
}
type Enablement struct {
	State         string              `json:"state"`
	Controls      []EnablementControl `json:"controls"`
	Prerequisites []Prerequisite      `json:"prerequisites,omitempty"`
}

// EnablementControl is one selectable opt-in within a feature.
// RequiresEnablement names sibling control IDs that must also be configured
// before this one has any effect, so a consumer can offer them together
// instead of letting an administrator turn on a sub-option that silently does
// nothing. It is not the feature's Requires, which names operators.
type EnablementControl struct {
	ID                 string            `json:"id"`
	Label              string            `json:"label"`
	Assets             []string          `json:"assets"`
	RequiresEnablement []string          `json:"requires_enablement,omitempty"`
	Configured         bool              `json:"configured"`
	Action             *EnablementAction `json:"action,omitempty"`
}

type Prerequisite struct {
	Type      string `json:"type"`
	Name      string `json:"name"`
	Satisfied bool   `json:"satisfied"`
	Reason    string `json:"reason,omitempty"`
}

type Rollout struct {
	ContainsMachineConfig bool             `json:"containsMachineConfig"`
	ExpectedDisruption    string           `json:"expectedDisruption"`
	RebootAvoidance       *RebootAvoidance `json:"rebootAvoidance,omitempty"`
}

type RebootAvoidance struct {
	Coverage       string   `json:"coverage"`
	PolicyAssetIDs []string `json:"policyAssetIDs,omitempty"`
}

type EnablementAction struct {
	Target    ResourceRef          `json:"target"`
	Method    string               `json:"method"`
	PatchType string               `json:"patchType"`
	Patch     []JSONPatchOperation `json:"patch"`
}

// JSONPatchOperation is a single RFC 6902 operation. Enablement actions use a
// leading {"op":"test"} on /metadata/uid so the patch is rejected if the HCO
// was replaced after the snapshot was rendered; Console must then re-read the
// snapshot and re-evaluate rather than applying the opt-in to the successor.
type JSONPatchOperation struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value,omitempty"`
}

// ResourceRef identifies the Kubernetes object on which Console performs an
// enablement action. It is deliberately fully qualified so clients do not
// need to carry Autopilot's HCO topology as configuration. UID binds the
// action to the exact instance that was inspected.
type ResourceRef struct {
	Group     string `json:"group"`
	Version   string `json:"version"`
	Resource  string `json:"resource"`
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	UID       string `json:"uid,omitempty"`
}

type Store struct {
	mu                      sync.RWMutex
	assets                  map[string]Asset
	features                []Feature
	ready                   bool
	state                   string
	reason                  string
	lastSuccessfulReconcile *time.Time
	lastFailedReconcile     *time.Time
	desired                 map[string]*unstructured.Unstructured
	desiredOverridden       map[string]bool
	golden                  map[string]*unstructured.Unstructured
	ownerReferences         []metav1.OwnerReference
}

// SetFeatures replaces the published feature catalog snapshot, evaluating
// enablement against the given HCO and KubeVirt feature gates, and prunes
// desired, golden, and observed assets that left the catalog.
func (s *Store) SetFeatures(catalog *assets.FeatureCatalog, enabledByName map[string]bool, hco *unstructured.Unstructured, kubeVirtFeatureGates []string) {
	features := make([]Feature, 0, len(catalog.Features))
	for _, feature := range catalog.Features {
		enabled := enabledByName[feature.Name]
		availability, reason := "unknown", "notAssessed"
		if !enabled {
			availability, reason = "disabled", "notConfigured"
		}
		enablement := enablement(feature, hco, kubeVirtFeatureGates)
		features = append(features, Feature{
			ID: feature.ID, Name: feature.Name, Description: feature.Description, Maturity: feature.Maturity, Install: feature.Install,
			Requires: feature.Requires, Recommended: feature.Recommended, Assets: feature.Assets,
			Enablement: enablement, Rollout: rollout(feature),
			Availability: availability, Reason: reason, enabled: enabled,
			assessedAssets: configuredControlAssets(feature, enablement),
		})
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.features = features
	s.pruneLocked(catalog)
}

// unconfiguredPrerequisite reports whether a configured control depends on a
// sibling control that is not configured.
func unconfiguredPrerequisite(enablement *Enablement) bool {
	if enablement == nil {
		return false
	}
	configured := make(map[string]bool, len(enablement.Controls))
	for _, control := range enablement.Controls {
		configured[control.ID] = control.Configured
	}
	for _, control := range enablement.Controls {
		if !control.Configured {
			continue
		}
		for _, required := range control.RequiresEnablement {
			if !configured[required] {
				return true
			}
		}
	}
	return false
}

func configuredControlAssets(feature assets.FeatureStatus, enablement *Enablement) []string {
	if enablement == nil {
		return feature.Assets
	}
	// An asset gated by several annotations is listed under every control that
	// gates it, because catalog validation requires each gating control to name
	// it. Selecting the union of configured controls would therefore assess an
	// asset whose other gate is still off: enabling logging alone would pull in
	// the audit dashboard and datasource, which need audit logging too, and
	// report an otherwise healthy feature as partial. An asset counts only when
	// every control that gates it is configured.
	selected := map[string]bool{}
	gatedOff := map[string]bool{}
	for _, control := range enablement.Controls {
		for _, asset := range control.Assets {
			if control.Configured {
				selected[asset] = true
			} else {
				gatedOff[asset] = true
			}
		}
	}
	if len(selected) == 0 {
		return feature.Assets
	}
	assets := make([]string, 0, len(selected))
	for _, asset := range feature.Assets {
		if selected[asset] && !gatedOff[asset] {
			assets = append(assets, asset)
		}
	}
	return assets
}
func enablement(feature assets.FeatureStatus, hco *unstructured.Unstructured, kubeVirtFeatureGates []string) *Enablement {
	if len(feature.Enablement) == 0 {
		return nil
	}
	controls := make([]EnablementControl, 0, len(feature.Enablement))
	configuredCount := 0
	for _, control := range feature.Enablement {
		configured := hco != nil && hco.GetAnnotations()[control.Annotation] == control.Value
		if configured {
			configuredCount++
		}
		affectedAssets := control.Assets
		if len(affectedAssets) == 0 {
			affectedAssets = feature.Assets
		}
		entry := EnablementControl{ID: control.ID, Label: control.Label, Assets: affectedAssets, RequiresEnablement: control.RequiresEnablement, Configured: configured}
		if hco != nil {
			// Bind the action to the inspected HCO instance: the test
			// operation fails the whole patch if the object was replaced
			// under the same namespace/name before submission.
			action := &EnablementAction{
				Target:    ResourceRef{Group: pkgcontext.HCOGroup, Version: pkgcontext.HCOVersion, Resource: "hyperconvergeds", Kind: pkgcontext.HCOKind, Namespace: hco.GetNamespace(), Name: hco.GetName(), UID: string(hco.GetUID())},
				Method:    "PATCH",
				PatchType: "application/json-patch+json",
				Patch: []JSONPatchOperation{
					{Op: "test", Path: "/metadata/uid", Value: string(hco.GetUID())},
				},
			}
			if hco.GetAnnotations() != nil {
				// Preserve existing annotations.
				action.Patch = append(action.Patch, JSONPatchOperation{Op: "add", Path: "/metadata/annotations/" + jsonPointerEscape(control.Annotation), Value: control.Value})
			} else {
				// No annotations object yet, so the enablement key must be
				// added together with its parent map. RFC 6902 add replaces an
				// existing member, so this write is guarded by a precondition
				// that annotations are still absent at submission: a writer
				// that created them between snapshot and submission makes the
				// whole patch fail instead of having its keys silently
				// dropped. An operation with no value member tests against
				// null, which holds only while the map is absent.
				action.Patch = append(action.Patch,
					JSONPatchOperation{Op: "test", Path: "/metadata/annotations"},
					JSONPatchOperation{Op: "add", Path: "/metadata/annotations", Value: map[string]any{control.Annotation: control.Value}},
				)
			}
			entry.Action = action
		}
		controls = append(controls, entry)
	}
	state := "notConfigured"
	if configuredCount == len(controls) {
		state = "configured"
	} else if configuredCount > 0 {
		state = "partiallyConfigured"
	}
	prerequisites := featurePrerequisites(feature, kubeVirtFeatureGates)
	return &Enablement{State: state, Controls: controls, Prerequisites: prerequisites}
}

func featurePrerequisites(feature assets.FeatureStatus, gates []string) []Prerequisite {
	prerequisites := make([]Prerequisite, 0, len(feature.Prerequisites))
	for _, prerequisite := range feature.Prerequisites {
		satisfied := false
		switch prerequisite.Type {
		case "kubevirtFeatureGate":
			satisfied = contains(gates, prerequisite.Name)
		}
		prerequisites = append(prerequisites, Prerequisite{Type: prerequisite.Type, Name: prerequisite.Name, Satisfied: satisfied, Reason: prerequisite.Reason})
	}
	return prerequisites
}

func contains(values []string, want string) bool {
	return slices.Contains(values, want)
}

// jsonPointerEscape escapes a JSON Pointer path segment per RFC 6901.
func jsonPointerEscape(segment string) string {
	segment = strings.ReplaceAll(segment, "~", "~0")
	return strings.ReplaceAll(segment, "/", "~1")
}

func rollout(feature assets.FeatureStatus) *Rollout {
	if feature.Rollout == nil {
		return nil
	}
	return &Rollout{
		ContainsMachineConfig: feature.Rollout.Coverage != "notApplicable",
		ExpectedDisruption:    feature.Rollout.ExpectedDisruption,
		RebootAvoidance:       &RebootAvoidance{Coverage: feature.Rollout.Coverage, PolicyAssetIDs: feature.Rollout.PolicyAssetIDs},
	}
}

// Snapshot returns the current inspection view as a self-consistent value.
// It is the only read path: callers must not reach into the store's fields.
func (s *Store) Snapshot() Response {
	s.mu.RLock()
	defer s.mu.RUnlock()
	stale := s.lastFailedReconcile != nil && (s.lastSuccessfulReconcile == nil || s.lastFailedReconcile.After(*s.lastSuccessfulReconcile))
	observedAt := s.lastSuccessfulReconcile
	if s.lastFailedReconcile != nil && (observedAt == nil || s.lastFailedReconcile.After(*observedAt)) {
		observedAt = s.lastFailedReconcile
	}
	return Response{APIVersion: "autopilot.kubevirt.io/status/v1alpha1", State: s.state, Reason: s.reason, ObservedAt: observedAt, Ready: s.ready, LastSuccessfulReconcile: s.lastSuccessfulReconcile, LastFailedReconcile: s.lastFailedReconcile, Stale: stale, Features: s.featuresWithAvailabilityLocked(), Assets: s.listLocked()}
}

func (s *Store) featuresWithAvailabilityLocked() []Feature {
	byID := make(map[string]Asset, len(s.assets))
	for _, asset := range s.assets {
		if asset.ID != "" {
			byID[asset.ID] = asset
		}
	}
	features := make([]Feature, len(s.features))
	copy(features, s.features)
	for i := range features {
		feature := &features[i]
		refreshRolloutCoverage(feature, byID)
		assets := feature.assessedAssets
		if len(assets) == 0 {
			assets = feature.Assets
		}
		feature.Evidence = make([]FeatureEvidence, 0, len(assets))
		if !feature.enabled {
			feature.Availability, feature.Reason = "disabled", "notConfigured"
			continue
		}
		var synced, excluded, unmanaged, pending, degraded bool
		degradedReason := ""
		for _, id := range assets {
			asset, ok := byID[id]
			if !ok {
				feature.Evidence = append(feature.Evidence, FeatureEvidence{AssetID: id, State: "unobserved"})
				pending = true
				continue
			}
			feature.Evidence = append(feature.Evidence, FeatureEvidence{AssetID: id, State: asset.State, Reason: asset.Reason})
			switch asset.State {
			case "applyFailed", "drifted":
				if !degraded {
					degraded, degradedReason = true, asset.State
				}
			case "staged":
				pending = true
			case "synced":
				synced = true
			case "excluded":
				excluded = true
			case "unmanaged":
				unmanaged = true
			}
		}
		switch {
		case degraded:
			feature.Availability, feature.Reason = "degraded", degradedReason
		case pending:
			feature.Availability, feature.Reason = "pending", "awaitingReconciliation"
		case unconfiguredPrerequisite(feature.Enablement):
			// An asset is assessed only when every control gating it is
			// configured, so a sub-option enabled without the control it
			// depends on assesses just its own exclusive assets. Those sync,
			// and the feature would report healthy while the dependency that
			// makes them useful was never turned on.
			feature.Availability, feature.Reason = "partial", "prerequisiteNotConfigured"
		case synced && excluded:
			feature.Availability, feature.Reason = "partial", "someAssetsExcluded"
		case synced && unmanaged:
			feature.Availability, feature.Reason = "partial", "someAssetsUnmanaged"
		case synced:
			feature.Availability, feature.Reason = "healthy", ""
		case unmanaged:
			feature.Availability, feature.Reason = "unmanaged", "userOptOut"
		case excluded:
			feature.Availability, feature.Reason = "blocked", "noApplicableAssets"
		default:
			feature.Availability, feature.Reason = "unknown", "notAssessed"
		}
	}
	return features
}

func refreshRolloutCoverage(feature *Feature, byID map[string]Asset) {
	if feature.Rollout == nil || feature.Rollout.RebootAvoidance == nil || len(feature.Rollout.RebootAvoidance.PolicyAssetIDs) == 0 {
		return
	}
	// response() holds only an RLock. Clone nested rollout data before applying
	// the current policy observation so the stored catalog snapshot remains
	// immutable for concurrent readers and the next response.
	rollout := *feature.Rollout
	rebootAvoidance := *rollout.RebootAvoidance
	rebootAvoidance.PolicyAssetIDs = append([]string(nil), rebootAvoidance.PolicyAssetIDs...)
	rollout.RebootAvoidance = &rebootAvoidance
	feature.Rollout = &rollout
	for _, policyID := range feature.Rollout.RebootAvoidance.PolicyAssetIDs {
		asset, ok := byID[policyID]
		if !ok || asset.State != "synced" {
			feature.Rollout.RebootAvoidance.Coverage = "unavailable"
			return
		}
	}
}

// MarkReconciled records a successful reconciliation, marking the snapshot
// ready and clearing the failure state.
func (s *Store) MarkReconciled() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	s.ready = true
	s.state, s.reason = "ready", ""
	s.lastSuccessfulReconcile = &now
}

// MarkFailed records a failed reconciliation, marking the snapshot not
// ready and stale until the next success.
func (s *Store) MarkFailed() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	s.ready = false
	s.state, s.reason = "error", "reconciliationFailed"
	s.lastFailedReconcile = &now
}

// SetUnavailable replaces any prior in-memory inspection view when Autopilot
// is disabled or its HCO no longer exists. Publishing immediately afterward
// prevents a durable snapshot from claiming that old assets are still managed.
func (s *Store) SetUnavailable(state, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.assets = map[string]Asset{}
	s.features = []Feature{}
	s.desired = map[string]*unstructured.Unstructured{}
	s.desiredOverridden = map[string]bool{}
	s.golden = map[string]*unstructured.Unstructured{}
	s.ready = false
	s.state, s.reason = state, reason
	s.lastSuccessfulReconcile = nil
	s.lastFailedReconcile = nil
}

var DefaultStore = NewStore()

// NewStore returns an empty inspection store in the initializing state.
func NewStore() *Store {
	return &Store{assets: map[string]Asset{}, desired: map[string]*unstructured.Unstructured{}, desiredOverridden: map[string]bool{}, golden: map[string]*unstructured.Unstructured{}, state: "initializing"}
}

// SetGolden records the rendered object for an asset so Publish can
// include it in the golden ConfigMap.
func (s *Store) SetGolden(asset string, object *unstructured.Unstructured) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.golden[asset] = object.DeepCopy()
}

// SetDesired records the effective desired object for an asset. It
// back-fills the ID on existing rows without an ID when APIVersion, Kind,
// Name, and Namespace match the object.
// SetDesired records the effective desired object for an asset. overridesApplied
// must be true when a validated patch or ignored-field masking changed the
// object relative to the rendered golden template.
func (s *Store) SetDesired(asset string, object *unstructured.Unstructured, overridesApplied ...bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.desired[asset] = object.DeepCopy()
	if len(overridesApplied) > 0 && overridesApplied[0] {
		s.desiredOverridden[asset] = true
	} else {
		delete(s.desiredOverridden, asset)
	}
	for key, entry := range s.assets {
		// Back-fill only unattributed rows: a row that already names an asset
		// must never be relabelled by another asset rendering the same object.
		if entry.ID == "" && entry.APIVersion == object.GetAPIVersion() && entry.Kind == object.GetKind() && entry.Name == object.GetName() && entry.Namespace == object.GetNamespace() {
			entry.ID = asset
			s.assets[key] = entry
		}
	}
}

// ClearDesired drops the effective desired object for an asset, e.g. when
// it becomes unmanaged or excluded.
func (s *Store) ClearDesired(asset string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.desired, asset)
	delete(s.desiredOverridden, asset)
}

// MarkAssetUnavailable removes stale rendered data while retaining any known
// identity as evidence that an asset is presently unavailable.
//
// The recorded state follows the reason. An opt-out is not an exclusion: a
// resource the user told us not to manage must roll up as unmanaged, the same
// way ObserveAsset records it when the render succeeds. Treating it as
// excluded would report the feature as blocked instead of opted out.
func (s *Store) MarkAssetUnavailable(asset, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.desired, asset)
	delete(s.desiredOverridden, asset)
	delete(s.golden, asset)
	state := "excluded"
	if reason == AssetReasonUserOptOut {
		state = "unmanaged"
	}
	now := time.Now().UTC()
	found := false
	for key, entry := range s.assets {
		if entry.ID == asset {
			// Only a changed observation is a transition. Restamping an asset
			// that is still unavailable for the same reason would make every
			// refresh look like new content.
			if entry.State != state || entry.Reason != reason || entry.LastTransitionTime.IsZero() {
				entry.LastTransitionTime = now
			}
			entry.State, entry.Reason, entry.GoldenKey = state, reason, ""
			s.assets[key] = entry
			found = true
		}
	}
	if !found {
		s.assets["asset/"+asset] = Asset{ID: asset, State: state, Reason: reason, LastTransitionTime: now}
	}
}

// pruneLocked drops rendered and observed data for assets that left the
// catalog. Membership is catalog membership, not feature membership: an asset
// excluded from feature tracking is still reconciled, so dropping it here would
// erase a live observation on every refresh.
func (s *Store) pruneLocked(catalog *assets.FeatureCatalog) {
	known := make(map[string]bool, len(catalog.AllAssets))
	for _, asset := range catalog.AllAssets {
		known[asset] = true
	}
	for _, feature := range catalog.Features {
		for _, asset := range feature.Assets {
			known[asset] = true
		}
	}
	for asset := range s.desired {
		if !known[asset] {
			delete(s.desired, asset)
			delete(s.desiredOverridden, asset)
		}
	}
	for asset := range s.golden {
		if !known[asset] {
			delete(s.golden, asset)
		}
	}
	for key, asset := range s.assets {
		if asset.ID != "" && !known[asset.ID] {
			delete(s.assets, key)
		}
	}
}
func key(o *unstructured.Unstructured) string {
	return o.GetAPIVersion() + "/" + o.GetKind() + "/" + o.GetNamespace() + "/" + o.GetName()
}

func assetKey(assetID string, o *unstructured.Unstructured) string {
	if assetID != "" {
		return "asset/" + assetID
	}
	return key(o)
}

// ObserveAsset records the observed state of an asset. When assetID is
// empty, the ID is derived from a matching desired object or from the
// object's fully qualified key so published rows never carry an empty ID.
func (s *Store) ObserveAsset(assetID string, o *unstructured.Unstructured, state, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	k := assetKey(assetID, o)
	a := s.assets[k]
	changed := a.APIVersion != o.GetAPIVersion() || a.Kind != o.GetKind() || a.Name != o.GetName() || a.Namespace != o.GetNamespace() || a.State != state || a.Reason != reason
	a.APIVersion, a.Kind, a.Name, a.Namespace, a.State, a.Reason = o.GetAPIVersion(), o.GetKind(), o.GetName(), o.GetNamespace(), state, reason
	if changed || a.LastTransitionTime.IsZero() {
		a.LastTransitionTime = now
	}
	if assetID != "" {
		a.ID = assetID
	} else {
		for asset, desired := range s.desired {
			if desired.GetAPIVersion() == a.APIVersion && desired.GetKind() == a.Kind && desired.GetName() == a.Name && desired.GetNamespace() == a.Namespace {
				a.ID = asset
				break
			}
		}
		// Publish must never carry an asset with an empty ID; fall back to the
		// object's fully qualified key, which is stable across reconciliations.
		if a.ID == "" {
			a.ID = k
		}
	}
	if state == "drifted" {
		a.LastDriftTime = &now
	}
	s.assets[k] = a
}

// ObserveSharedAsset records a logical sidecar's slice of a shared Kubernetes
// object. Its state concerns that slice's aggregate reconciliation, not
// exclusive ownership of the whole target object.
func (s *Store) ObserveSharedAsset(assetID string, o *unstructured.Unstructured, state, reason, path string) {
	s.ObserveAsset(assetID, o, state, reason)
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.assets["asset/"+assetID]
	if !ok {
		return
	}
	entry.SharedObject, entry.SharedPath = true, path
	s.assets["asset/"+assetID] = entry
}
func (s *Store) listLocked() []Asset {
	out := make([]Asset, 0, len(s.assets))
	for _, a := range s.assets {
		if a.ID != "" {
			if _, ok := s.golden[a.ID]; ok {
				a.GoldenKey = a.ID + ".json"
			}
		}
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
	return out
}

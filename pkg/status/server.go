// Package status records and publishes the bounded Autopilot inspection view.
package status

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kubevirt/virt-platform-autopilot/pkg/assets"
	pkgcontext "github.com/kubevirt/virt-platform-autopilot/pkg/context"
)

const (
	SummaryConfigMapName = "virt-platform-autopilot-inspection"
	GoldenConfigMapName  = "virt-platform-autopilot-golden"
	InspectionLabel      = "platform.kubevirt.io/inspection"
	// GoldenGenerationKey reserves a durable generation marker in the golden
	// ConfigMap. It lets a restarted leader advance past a golden-only write if
	// it crashed before publishing the corresponding summary.
	GoldenGenerationKey = "generation"
	ManagedByLabel      = "platform.kubevirt.io/managed-by"
	ManagedByValue      = "virt-platform-autopilot"
	// Leave headroom below the Kubernetes ConfigMap object limit for object
	// metadata and serialization overhead.
	maxInspectionConfigMapDataBytes = 900 * 1024
	// inspectionHeartbeatInterval bounds how long Console can see a healthy or
	// failing snapshot without a durable liveness update. It deliberately
	// matches the controller's normal reconciliation cadence.
	inspectionHeartbeatInterval = 5 * time.Minute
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

// Asset is the inspection view of one logical Autopilot asset. State describes
// its logical reconciliation state, not the render mode of published content.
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

// Response is the versioned inspection summary. Its reconciliation timestamps
// describe attempts; golden content is published separately and versioned by Generation.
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

// Feature describes one catalog feature and its assessed asset evidence.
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

// GoldenMetadata describes how a published golden object was rendered.
type GoldenMetadata struct {
	RenderMode string `json:"renderMode"`
	Reason     string `json:"reason,omitempty"`
}

// GoldenIndex maps logical asset IDs to golden-content metadata for one generation.
type GoldenIndex struct {
	Generation uint64                    `json:"generation"`
	Assets     map[string]GoldenMetadata `json:"assets"`
}

// Enablement describes explicit, user-selectable feature controls.
type Enablement struct {
	State         string              `json:"state"`
	Controls      []EnablementControl `json:"controls"`
	Prerequisites []Prerequisite      `json:"prerequisites,omitempty"`
}

// EnablementControl is one independently configurable feature control.
type EnablementControl struct {
	ID         string            `json:"id"`
	Label      string            `json:"label"`
	Assets     []string          `json:"assets"`
	Configured bool              `json:"configured"`
	Action     *EnablementAction `json:"action,omitempty"`
}

// Prerequisite describes a runtime condition relevant to a feature.
type Prerequisite struct {
	Type      string `json:"type"`
	Name      string `json:"name"`
	Satisfied bool   `json:"satisfied"`
	Reason    string `json:"reason,omitempty"`
}

// Rollout describes the expected disruption for a feature.
type Rollout struct {
	ContainsMachineConfig bool             `json:"containsMachineConfig"`
	ExpectedDisruption    string           `json:"expectedDisruption"`
	RebootAvoidance       *RebootAvoidance `json:"rebootAvoidance,omitempty"`
}

// RebootAvoidance describes Node Disruption Policy coverage for a rollout.
type RebootAvoidance struct {
	Coverage       string   `json:"coverage"`
	PolicyAssetIDs []string `json:"policyAssetIDs,omitempty"`
}

// EnablementAction is the explicit Kubernetes patch Console may offer a user.
type EnablementAction struct {
	Target    ResourceRef    `json:"target"`
	Method    string         `json:"method"`
	PatchType string         `json:"patchType"`
	Patch     map[string]any `json:"patch"`
}

// ResourceRef identifies the Kubernetes object on which Console performs an
// enablement action. It is deliberately fully qualified so clients do not
// need to carry Autopilot's HCO topology as configuration.
type ResourceRef struct {
	Group     string `json:"group"`
	Version   string `json:"version"`
	Resource  string `json:"resource"`
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// Store holds the in-memory inspection state and publishes bounded snapshots.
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
	golden                  map[string]*unstructured.Unstructured
	generation              uint64
	generationInitialized   bool
	ownerReferences         []metav1.OwnerReference
}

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

func configuredControlAssets(feature assets.FeatureStatus, enablement *Enablement) []string {
	if enablement == nil {
		return feature.Assets
	}
	selected := map[string]bool{}
	for _, control := range enablement.Controls {
		if !control.Configured {
			continue
		}
		for _, asset := range control.Assets {
			selected[asset] = true
		}
	}
	if len(selected) == 0 {
		return feature.Assets
	}
	assets := make([]string, 0, len(selected))
	for _, asset := range feature.Assets {
		if selected[asset] {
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
		entry := EnablementControl{ID: control.ID, Label: control.Label, Assets: affectedAssets, Configured: configured}
		if hco != nil {
			entry.Action = &EnablementAction{Target: ResourceRef{Group: pkgcontext.HCOGroup, Version: pkgcontext.HCOVersion, Resource: "hyperconvergeds", Kind: pkgcontext.HCOKind, Namespace: hco.GetNamespace(), Name: hco.GetName()}, Method: "PATCH", PatchType: "application/merge-patch+json", Patch: map[string]any{"metadata": map[string]any{"annotations": map[string]string{control.Annotation: control.Value}}}}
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
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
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
func (s *Store) response() Response {
	s.mu.RLock()
	defer s.mu.RUnlock()
	stale := s.lastFailedReconcile != nil && (s.lastSuccessfulReconcile == nil || s.lastFailedReconcile.After(*s.lastSuccessfulReconcile))
	observedAt := s.lastSuccessfulReconcile
	if s.lastFailedReconcile != nil && (observedAt == nil || s.lastFailedReconcile.After(*observedAt)) {
		observedAt = s.lastFailedReconcile
	}
	return Response{APIVersion: "autopilot.kubevirt.io/status/v1beta1", State: s.state, Reason: s.reason, ObservedAt: observedAt, Ready: s.ready, LastSuccessfulReconcile: s.lastSuccessfulReconcile, LastFailedReconcile: s.lastFailedReconcile, Stale: stale, Features: s.featuresWithAvailabilityLocked(), Assets: s.listLocked()}
}

// Publish persists the bounded inspection summary and eligible golden objects.
// It is called by the elected reconciler; Console reads these objects through
// ordinary Kubernetes get/list/watch RBAC rather than an Autopilot HTTP API.
//
// The controller currently configures one reconciler worker. Publish therefore
// assumes a single writer while it snapshots separate store fields; preserve
// that invariant or make this method take one coherent store snapshot before
// raising MaxConcurrentReconciles.
func (s *Store) Publish(ctx context.Context, c client.Client, reader client.Reader, namespace string) error {
	ownerReferences := s.ownerReferencesCopy()
	generation, err := s.currentGeneration(ctx, reader, namespace, ownerReferences)
	if err != nil {
		return err
	}
	response := s.response()
	response.Generation = generation
	golden, index, err := s.buildGoldenData(generation, namespace, response, ownerReferences)
	if err != nil {
		return err
	}
	clearUnavailableGoldenKeys(&response, golden)
	summary, err := summaryData(namespace, response, index, ownerReferences)
	if err != nil {
		return err
	}
	change, err := inspectionChange(ctx, reader, namespace, golden, summary, ownerReferences)
	if err != nil {
		return err
	}
	if change == inspectionUnchanged {
		return nil
	}
	if change == inspectionHeartbeat {
		// Freshness is deliberately not semantic content: retain the current
		// generation and golden payload so a heartbeat neither rewrites large
		// rendered manifests nor asks Console to re-fetch them.
		return upsertConfigMap(ctx, c, reader, namespace, SummaryConfigMapName, summary, ownerReferences)
	}
	if change == inspectionOwnershipChange {
		if err := upsertConfigMap(ctx, c, reader, namespace, GoldenConfigMapName, golden, ownerReferences); err != nil {
			return err
		}
		return upsertConfigMap(ctx, c, reader, namespace, SummaryConfigMapName, summary, ownerReferences)
	}
	generation++
	response.Generation = generation
	golden, index, err = s.buildGoldenData(generation, namespace, response, ownerReferences)
	if err != nil {
		return err
	}
	clearUnavailableGoldenKeys(&response, golden)
	summary, err = summaryData(namespace, response, index, ownerReferences)
	if err != nil {
		return err
	}
	// Reserve the generation before writing golden content. If the process
	// survives a crash or write failure between the two ConfigMaps, the retry
	// advances again instead of reusing a partially published generation.
	s.mu.Lock()
	s.generation = generation
	s.mu.Unlock()
	if err := upsertConfigMap(ctx, c, reader, namespace, GoldenConfigMapName, golden, ownerReferences); err != nil {
		return err
	}
	if err := upsertConfigMap(ctx, c, reader, namespace, SummaryConfigMapName, summary, ownerReferences); err != nil {
		return err
	}
	return nil
}

func clearUnavailableGoldenKeys(response *Response, golden map[string]string) {
	for i := range response.Assets {
		if _, ok := golden[response.Assets[i].GoldenKey]; !ok {
			response.Assets[i].GoldenKey = ""
		}
	}
}

func (s *Store) buildGoldenData(generation uint64, namespace string, response Response, ownerReferences []metav1.OwnerReference) (map[string]string, GoldenIndex, error) {
	s.mu.RLock()
	deferred := make(map[string]*unstructured.Unstructured, len(s.golden))
	desired := make(map[string]*unstructured.Unstructured, len(s.desired))
	for id, object := range s.desired {
		desired[id] = object.DeepCopy()
	}
	for id, object := range s.golden {
		deferred[id] = object.DeepCopy()
	}
	s.mu.RUnlock()
	golden := make(map[string]string, len(deferred)+1)
	golden[GoldenGenerationKey] = strconv.FormatUint(generation, 10)
	byID := make(map[string]Asset, len(response.Assets))
	for _, asset := range response.Assets {
		byID[asset.ID] = asset
	}
	index := make(map[string]GoldenMetadata, len(deferred))
	baseSize, err := emptyConfigMapSize(namespace, GoldenConfigMapName, ownerReferences)
	if err != nil {
		return nil, GoldenIndex{}, err
	}
	markerBytes, err := configMapEntryBytes(GoldenGenerationKey, golden[GoldenGenerationKey])
	if err != nil {
		return nil, GoldenIndex{}, err
	}
	contentBytes, contentEntries := markerBytes, 1
	ids := make([]string, 0, len(deferred))
	for id := range deferred {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		object := deferred[id]
		metadata := GoldenMetadata{RenderMode: "preview"}
		if desiredObject, ok := desired[id]; ok && goldenMatchesDesired(object, desiredObject) {
			metadata.RenderMode = "applied"
		}
		if asset, ok := byID[id]; ok && asset.Reason != "" {
			metadata.Reason = asset.Reason
		}
		if object.GetKind() == "Secret" {
			index[id] = GoldenMetadata{RenderMode: "notExposed", Reason: "sensitiveContent"}
			continue
		}
		content, err := json.Marshal(object.Object)
		if err != nil {
			return nil, GoldenIndex{}, err
		}
		golden[id+".json"] = string(content)
		index[id] = metadata
		entryBytes, err := configMapEntryBytes(id+".json", string(content))
		if err != nil {
			return nil, GoldenIndex{}, err
		}
		candidateBytes := contentBytes + entryBytes
		if contentEntries > 0 {
			candidateBytes++
		}
		total := baseSize + candidateBytes
		if total > maxInspectionConfigMapDataBytes {
			delete(golden, id+".json")
			index[id] = GoldenMetadata{RenderMode: "tooLarge", Reason: "sizeLimit"}
			continue
		}
		contentBytes = candidateBytes
		contentEntries++
	}
	return golden, GoldenIndex{Generation: generation, Assets: index}, nil
}

func goldenMatchesDesired(golden, desired *unstructured.Unstructured) bool {
	goldenObject, desiredObject := golden.DeepCopy(), desired.DeepCopy()
	for _, object := range []*unstructured.Unstructured{goldenObject, desiredObject} {
		labels := object.GetLabels()
		delete(labels, ManagedByLabel)
		object.SetLabels(labels)
		annotations := object.GetAnnotations()
		delete(annotations, "platform.kubevirt.io/node-disruption-policy-effective")
		object.SetAnnotations(annotations)
	}
	return reflect.DeepEqual(goldenObject.Object, desiredObject.Object)
}

func emptyConfigMapSize(namespace, name string, ownerReferences []metav1.OwnerReference) (int, error) {
	content, err := json.Marshal(corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: inspectionLabels(), OwnerReferences: ownerReferences}, Data: map[string]string{}})
	return len(content), err
}

func configMapEntryBytes(key, value string) (int, error) {
	encodedKey, err := json.Marshal(key)
	if err != nil {
		return 0, err
	}
	encodedValue, err := json.Marshal(value)
	if err != nil {
		return 0, err
	}
	return len(encodedKey) + 1 + len(encodedValue), nil
}

func summaryData(namespace string, response Response, index GoldenIndex, ownerReferences []metav1.OwnerReference) (map[string]string, error) {
	data, fits, err := marshalSummaryData(namespace, response, index, ownerReferences)
	if err != nil || fits {
		return data, err
	}

	// Preserve feature discovery first: enablement actions and evidence are the
	// largest optional summary fields, while assets can be shed last. This keeps
	// Console useful as the catalog grows instead of replacing all information
	// with an error snapshot.
	truncated := response
	truncated.Truncated, truncated.TruncationReason = true, "sizeLimit"
	truncated.Features = cloneFeatures(response.Features)
	for i := range truncated.Features {
		if truncated.Features[i].Enablement == nil {
			continue
		}
		controls := append([]EnablementControl(nil), truncated.Features[i].Enablement.Controls...)
		for j := range controls {
			controls[j].Action = nil
		}
		truncated.Features[i].Enablement.Controls = controls
	}
	if data, fits, err = marshalSummaryData(namespace, truncated, index, ownerReferences); err != nil || fits {
		return data, err
	}
	for i := range truncated.Features {
		truncated.Features[i].Evidence = []FeatureEvidence{}
	}
	if data, fits, err = marshalSummaryData(namespace, truncated, index, ownerReferences); err != nil || fits {
		return data, err
	}
	for count := len(truncated.Assets); count >= 0; count-- {
		truncated.Assets = response.Assets[:count]
		if data, fits, err = marshalSummaryData(namespace, truncated, index, ownerReferences); err != nil || fits {
			return data, err
		}
	}

	// Features alone should remain far below the limit. Retain the explicit
	// error fallback only for an unexpected future catalog explosion.
	fallback := Response{APIVersion: response.APIVersion, Generation: response.Generation, State: "error", Reason: "summaryTooLarge", ObservedAt: response.ObservedAt, Ready: false, LastSuccessfulReconcile: response.LastSuccessfulReconcile, LastFailedReconcile: response.LastFailedReconcile, Stale: response.Stale, Features: []Feature{}, Assets: []Asset{}, Truncated: true, TruncationReason: "sizeLimit"}
	data, _, err = marshalSummaryData(namespace, fallback, GoldenIndex{Generation: response.Generation, Assets: map[string]GoldenMetadata{}}, ownerReferences)
	return data, err
}

func cloneFeatures(features []Feature) []Feature {
	cloned := append([]Feature(nil), features...)
	for i := range cloned {
		if cloned[i].Enablement == nil {
			continue
		}
		enablement := *cloned[i].Enablement
		enablement.Controls = append([]EnablementControl(nil), enablement.Controls...)
		enablement.Prerequisites = append([]Prerequisite(nil), enablement.Prerequisites...)
		cloned[i].Enablement = &enablement
	}
	return cloned
}

func marshalSummaryData(namespace string, response Response, index GoldenIndex, ownerReferences []metav1.OwnerReference) (map[string]string, bool, error) {
	summary, err := json.Marshal(response)
	if err != nil {
		return nil, false, err
	}
	indexContent, err := json.Marshal(index)
	if err != nil {
		return nil, false, err
	}
	summaryData := map[string]string{"snapshot.json": string(summary), "index.json": string(indexContent)}
	fits, err := fitsConfigMapBudget(namespace, SummaryConfigMapName, summaryData, ownerReferences)
	return summaryData, fits, err
}

type inspectionPublicationChange int

const (
	inspectionUnchanged inspectionPublicationChange = iota
	inspectionHeartbeat
	inspectionOwnershipChange
	inspectionSemanticChange
)

func inspectionChange(ctx context.Context, reader client.Reader, namespace string, golden, summary map[string]string, ownerReferences []metav1.OwnerReference) (inspectionPublicationChange, error) {
	change := inspectionUnchanged
	for _, item := range []struct {
		name string
		data map[string]string
	}{{GoldenConfigMapName, golden}, {SummaryConfigMapName, summary}} {
		cm := &corev1.ConfigMap{}
		err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: item.name}, cm)
		if apierrors.IsNotFound(err) {
			return inspectionSemanticChange, nil
		}
		if err != nil {
			return inspectionSemanticChange, err
		}
		if !hasInspectionMetadata(cm, ownerReferences) {
			return inspectionSemanticChange, fmt.Errorf("refusing to replace ConfigMap %q that is not owned by this inspection publisher", item.name)
		}
		if !reflect.DeepEqual(cm.OwnerReferences, ownerReferences) {
			return inspectionOwnershipChange, nil
		}
		if reflect.DeepEqual(cm.Data, item.data) {
			continue
		}
		if item.name != SummaryConfigMapName {
			return inspectionSemanticChange, nil
		}
		equivalent, fresh := summaryEquivalentExceptFreshness(cm.Data, item.data, time.Now().UTC())
		if !equivalent {
			return inspectionSemanticChange, nil
		}
		if !fresh {
			change = inspectionHeartbeat
		}
	}
	return change, nil
}

// currentGeneration resumes from the greatest durable generation after a
// leader or pod change. Publish reserves the next value only when data changes.
func (s *Store) currentGeneration(ctx context.Context, reader client.Reader, namespace string, ownerReferences []metav1.OwnerReference) (uint64, error) {
	s.mu.RLock()
	initialized := s.generationInitialized
	s.mu.RUnlock()
	if !initialized {
		persisted, err := persistedGeneration(ctx, reader, namespace, ownerReferences)
		if err != nil {
			return 0, err
		}
		s.mu.Lock()
		if !s.generationInitialized {
			s.generation = persisted
			s.generationInitialized = true
		}
		s.mu.Unlock()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.generation, nil
}

func persistedGeneration(ctx context.Context, c client.Reader, namespace string, ownerReferences []metav1.OwnerReference) (uint64, error) {
	cm := &corev1.ConfigMap{}
	err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: SummaryConfigMapName}, cm)
	if err != nil && !apierrors.IsNotFound(err) {
		return 0, err
	}
	var response Response
	if err == nil {
		if !hasInspectionMetadata(cm, ownerReferences) {
			return 0, fmt.Errorf("refusing to use ConfigMap %q that is not owned by this inspection publisher", SummaryConfigMapName)
		}
		_ = json.Unmarshal([]byte(cm.Data["snapshot.json"]), &response)
	}
	golden := &corev1.ConfigMap{}
	err = c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: GoldenConfigMapName}, golden)
	if err != nil && !apierrors.IsNotFound(err) {
		return 0, err
	}
	if err == nil {
		if !hasInspectionMetadata(golden, ownerReferences) {
			return 0, fmt.Errorf("refusing to use ConfigMap %q that is not owned by this inspection publisher", GoldenConfigMapName)
		}
		goldenGeneration, parseErr := strconv.ParseUint(golden.Data[GoldenGenerationKey], 10, 64)
		if parseErr == nil && goldenGeneration > response.Generation {
			return goldenGeneration, nil
		}
	}
	return response.Generation, nil
}

func fitsConfigMapBudget(namespace, name string, data map[string]string, ownerReferences []metav1.OwnerReference) (bool, error) {
	content, err := json.Marshal(corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: inspectionLabels(), OwnerReferences: ownerReferences},
		Data:       data,
	})
	if err != nil {
		return false, err
	}
	return len(content) <= maxInspectionConfigMapDataBytes, nil
}

func upsertConfigMap(ctx context.Context, c client.Client, reader client.Reader, namespace, name string, data map[string]string, ownerReferences []metav1.OwnerReference) error {
	cm := &corev1.ConfigMap{}
	key := client.ObjectKey{Namespace: namespace, Name: name}
	err := reader.Get(ctx, key, cm)
	if apierrors.IsNotFound(err) {
		return c.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: inspectionLabels(), OwnerReferences: ownerReferences}, Data: data})
	}
	if err != nil {
		return err
	}
	if !hasInspectionMetadata(cm, ownerReferences) {
		return fmt.Errorf("refusing to replace ConfigMap %q that is not owned by this inspection publisher", name)
	}
	if reflect.DeepEqual(cm.Data, data) && reflect.DeepEqual(cm.OwnerReferences, ownerReferences) {
		return nil
	}
	cm.Data = data
	if cm.Labels == nil {
		cm.Labels = map[string]string{}
	}
	for key, value := range inspectionLabels() {
		cm.Labels[key] = value
	}
	cm.OwnerReferences = ownerReferences
	return c.Update(ctx, cm)
}

func inspectionLabels() map[string]string {
	return map[string]string{InspectionLabel: "true", ManagedByLabel: ManagedByValue}
}

func hasInspectionMetadata(cm *corev1.ConfigMap, ownerReferences []metav1.OwnerReference) bool {
	for key, value := range inspectionLabels() {
		if cm.Labels[key] != value {
			return false
		}
	}
	// An ownerless pair is a publisher-created absent snapshot. Once the HCO
	// appears, permit the publisher to converge that pair to its controller
	// reference, but never replace an object owned by another workload.
	if len(cm.OwnerReferences) == 0 || reflect.DeepEqual(cm.OwnerReferences, ownerReferences) {
		return true
	}
	// HCO recreation changes only its UID. A dependent previously owned by the
	// same named HCO is still our publication, while a different owner remains
	// protected from takeover.
	return len(cm.OwnerReferences) == 1 && len(ownerReferences) == 1 &&
		cm.OwnerReferences[0].APIVersion == ownerReferences[0].APIVersion &&
		cm.OwnerReferences[0].Kind == ownerReferences[0].Kind &&
		cm.OwnerReferences[0].Name == ownerReferences[0].Name
}

// summaryEquivalentExceptFreshness ignores only reconciliation freshness fields
// and reports whether the persisted heartbeat is still recent. This permits
// MarkReconciled and MarkFailed to track every attempt in memory without
// making freshness a semantic generation change.
func summaryEquivalentExceptFreshness(existingData, candidateData map[string]string, now time.Time) (bool, bool) {
	if existingData["index.json"] != candidateData["index.json"] {
		return false, false
	}
	var existing, candidate Response
	if json.Unmarshal([]byte(existingData["snapshot.json"]), &existing) != nil || json.Unmarshal([]byte(candidateData["snapshot.json"]), &candidate) != nil {
		return false, false
	}
	candidate.ObservedAt = existing.ObservedAt
	candidate.LastSuccessfulReconcile = existing.LastSuccessfulReconcile
	candidate.LastFailedReconcile = existing.LastFailedReconcile
	if !reflect.DeepEqual(existing, candidate) {
		return false, false
	}
	return true, existing.ObservedAt != nil && now.Sub(*existing.ObservedAt) < inspectionHeartbeatInterval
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
	// A disabled feature has no active rollout. Retain catalog metadata rather
	// than turning its documented coverage into a runtime availability verdict.
	if !feature.enabled {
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
func (s *Store) MarkReconciled() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	s.ready = true
	s.state, s.reason = "ready", ""
	s.lastSuccessfulReconcile = &now
}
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
	s.golden = map[string]*unstructured.Unstructured{}
	s.ready = false
	s.state, s.reason = state, reason
	s.lastSuccessfulReconcile = nil
	s.lastFailedReconcile = nil
}

var DefaultStore = NewStore()

func NewStore() *Store {
	return &Store{assets: map[string]Asset{}, desired: map[string]*unstructured.Unstructured{}, golden: map[string]*unstructured.Unstructured{}, state: "initializing"}
}

// SetOwner gives inspection ConfigMaps the same HCO lifecycle as the
// configuration they explain. A nil or identity-less owner is ignored so
// early reconciliation and unit tests remain safe.
func (s *Store) SetOwner(owner *unstructured.Unstructured) {
	if owner == nil || owner.GetUID() == "" || owner.GetAPIVersion() == "" || owner.GetKind() == "" {
		return
	}
	ref := metav1.NewControllerRef(owner, owner.GroupVersionKind())
	ref.BlockOwnerDeletion = nil
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ownerReferences = []metav1.OwnerReference{*ref}
}

// ClearOwner prevents an absent-HCO snapshot from inheriting a dangling owner
// reference that Kubernetes garbage collection would immediately remove.
func (s *Store) ClearOwner() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ownerReferences = nil
}

func (s *Store) ownerReferencesCopy() []metav1.OwnerReference {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]metav1.OwnerReference(nil), s.ownerReferences...)
}
func (s *Store) SetGolden(asset string, object *unstructured.Unstructured) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.golden[asset] = object.DeepCopy()
}
func (s *Store) SetDesired(asset string, object *unstructured.Unstructured) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.desired[asset] = object.DeepCopy()
	for key, entry := range s.assets {
		if entry.ID == "" && entry.APIVersion == object.GetAPIVersion() && entry.Kind == object.GetKind() && entry.Name == object.GetName() && entry.Namespace == object.GetNamespace() {
			entry.ID = asset
			s.assets[key] = entry
		}
	}
}
func (s *Store) ClearDesired(asset string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.desired, asset)
}

// MarkAssetUnavailable removes stale rendered data while retaining any known
// identity as evidence that an asset is presently excluded or not renderable.
func (s *Store) MarkAssetUnavailable(asset, reason string) {
	s.markAssetUnavailable(asset, "excluded", reason)
}

// MarkAssetUnmanaged removes stale rendered data for a live asset whose owner
// explicitly opted out of Autopilot management.
func (s *Store) MarkAssetUnmanaged(asset string) {
	s.markAssetUnavailable(asset, "unmanaged", AssetReasonUserOptOut)
}

func (s *Store) markAssetUnavailable(asset, state, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.desired, asset)
	delete(s.golden, asset)
	now := time.Now().UTC()
	found := false
	for key, entry := range s.assets {
		if entry.ID == asset {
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

func (s *Store) pruneLocked(catalog *assets.FeatureCatalog) {
	known := make(map[string]bool)
	for _, feature := range catalog.Features {
		for _, asset := range feature.Assets {
			known[asset] = true
		}
	}
	for asset := range s.desired {
		if !known[asset] {
			delete(s.desired, asset)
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

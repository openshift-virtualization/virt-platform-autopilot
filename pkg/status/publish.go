/*
Copyright 2025.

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

package status

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"sort"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// SummaryConfigMapName holds the authoritative inspection summary and the
	// golden index. Console watches this object.
	SummaryConfigMapName = "virt-platform-autopilot-inspection"
	// GoldenConfigMapName holds the rendered desired objects Console fetches
	// on demand, keyed by "<asset-id>.json".
	GoldenConfigMapName = "virt-platform-autopilot-golden"
	// GoldenGenerationKey is a durable generation marker in the golden
	// ConfigMap. It lets a restarted leader resume past a golden-only write
	// that crashed before the matching summary was published.
	GoldenGenerationKey = "generation"

	InspectionLabel = "platform.kubevirt.io/inspection"
	ManagedByLabel  = "platform.kubevirt.io/managed-by"
	ManagedByValue  = "virt-platform-autopilot"

	// maxInspectionConfigMapDataBytes leaves headroom below the Kubernetes
	// ConfigMap object limit for metadata and serialization overhead.
	maxInspectionConfigMapDataBytes = 900 * 1024
	// configMapEntryOverheadBytes approximates the JSON punctuation around a
	// single data entry. The budget is deliberately conservative.
	configMapEntryOverheadBytes = 16
	// configMapMetadataBytes approximates name, namespace, labels, and owner
	// references so the budget covers the whole object, not just its data.
	configMapMetadataBytes = 2 * 1024

	// inspectionHeartbeatInterval bounds how long Console can see a snapshot
	// without a durable liveness update. It is deliberately longer than the
	// reconciliation cadence so an idle cluster is not rewritten every round;
	// docs/console-inspection-api.md tells consumers to allow three intervals
	// before treating a snapshot as stale.
	inspectionHeartbeatInterval = 15 * time.Minute
)

// GoldenMetadata explains what the golden bytes for an asset represent.
type GoldenMetadata struct {
	// RenderMode is one of:
	//   applied              - the bytes are the effective desired object
	//   appliedWithOverrides - a validated patch or ignored-field mask shaped
	//                          the effective object, so the bytes are the
	//                          template render, not the effective state
	//   preview              - the asset is not currently applied
	//   notExposed           - deliberately withheld (for example, Secrets)
	//   tooLarge             - omitted to stay within the ConfigMap limit
	RenderMode string `json:"renderMode"`
	Reason     string `json:"reason,omitempty"`
}

// GoldenIndex is published in the summary ConfigMap so a client can learn what
// the golden ConfigMap holds without fetching it.
type GoldenIndex struct {
	Generation uint64                    `json:"generation"`
	Assets     map[string]GoldenMetadata `json:"assets"`
}

// Publish persists the inspection summary and the eligible golden objects.
// Console reads both through ordinary Kubernetes get/list/watch RBAC; Autopilot
// serves no API of its own.
//
// The generation is derived from the persisted objects on every call, so a
// restarted or re-elected leader never reuses a generation, and it advances
// only when the semantic content changes. Freshness alone is refreshed at most
// once per heartbeat interval.
//
// The controller runs a single reconciler worker. Publish assumes that single
// writer; preserve the invariant or serialize it before raising
// MaxConcurrentReconciles.
func (s *Store) Publish(ctx context.Context, c client.Client, reader client.Reader, namespace string) error {
	existingSummary, err := readInspectionConfigMap(ctx, reader, namespace, SummaryConfigMapName)
	if err != nil {
		return err
	}
	existingGolden, err := readInspectionConfigMap(ctx, reader, namespace, GoldenConfigMapName)
	if err != nil {
		return err
	}

	snapshot := s.Snapshot()
	// A transition is only meaningful between published snapshots, so a row
	// that reads the same as the published one keeps its timestamp. Autopilot
	// can legitimately record a row twice in a round — a node disruption policy
	// companion is written excluded by the asset loop and synced by the
	// aggregate afterwards — and publishing a fresh timestamp for an otherwise
	// identical row would rewrite this ConfigMap on every reconciliation,
	// advance the content generation, and wake every watcher.
	retainPersistedTransitionTimes(existingSummary, &snapshot)
	ownerReferences := s.ownerReferencesCopy()
	goldenContent, index := s.goldenContent(&snapshot)

	generation := persistedGeneration(existingSummary, existingGolden)
	if !publishedContentEqual(existingSummary, existingGolden, snapshot, goldenContent, index) {
		generation++
	} else if persistedFreshnessIsRecent(existingSummary, time.Now().UTC()) {
		// Nothing semantic changed and the durable liveness stamp is still
		// recent: keep the persisted timestamps so an idle cluster does not
		// rewrite the summary on every reconciliation.
		retainPersistedFreshness(existingSummary, &snapshot)
	}
	snapshot.Generation, index.Generation = generation, generation

	goldenData := maps.Clone(goldenContent)
	goldenData[GoldenGenerationKey] = strconv.FormatUint(generation, 10)
	summaryData, err := summaryData(snapshot, index)
	if err != nil {
		return err
	}

	// Write golden first: its generation marker is what lets a crash between
	// the two writes resume on a fresh generation instead of republishing a
	// partially written one.
	if err := writeConfigMap(ctx, c, namespace, GoldenConfigMapName, existingGolden, goldenData, ownerReferences); err != nil {
		return err
	}
	return writeConfigMap(ctx, c, namespace, SummaryConfigMapName, existingSummary, summaryData, ownerReferences)
}

// sliceIsEffective reports whether Autopilot is managing a shared asset's
// slice this round. An excluded or unmanaged slice is not effective, so its
// golden entry is a preview like any other inactive asset's.
func sliceIsEffective(state string) bool {
	switch state {
	case "synced", "drifted", "applyFailed", "staged":
		return true
	default:
		return false
	}
}

// goldenContent renders the publishable golden entries and the index that
// describes them, clearing summary references to entries it could not publish.
func (s *Store) goldenContent(snapshot *Response) (map[string]string, GoldenIndex) {
	s.mu.RLock()
	applied := make(map[string]bool, len(s.desired))
	for id := range s.desired {
		applied[id] = true
	}
	overridden := maps.Clone(s.desiredOverridden)
	objects := make(map[string]*unstructured.Unstructured, len(s.golden))
	for id, object := range s.golden {
		objects[id] = object.DeepCopy()
	}
	s.mu.RUnlock()

	reasons := make(map[string]string, len(snapshot.Assets))
	sharedSlices := make(map[string]bool, len(snapshot.Assets))
	for _, asset := range snapshot.Assets {
		reasons[asset.ID] = asset.Reason
		sharedSlices[asset.ID] = asset.SharedObject && sliceIsEffective(asset.State)
	}

	content := make(map[string]string, len(objects))
	index := GoldenIndex{Assets: make(map[string]GoldenMetadata, len(objects))}
	budget, used := maxInspectionConfigMapDataBytes-configMapMetadataBytes, 0
	for _, id := range sortedKeys(objects) {
		object := objects[id]
		if object.GetKind() == "Secret" {
			index.Assets[id] = GoldenMetadata{RenderMode: "notExposed", Reason: "sensitiveContent"}
			continue
		}
		rendered, err := json.Marshal(object.Object)
		if err != nil {
			index.Assets[id] = GoldenMetadata{RenderMode: "notExposed", Reason: "renderFailed"}
			continue
		}
		key := id + ".json"
		size := len(key) + len(rendered) + configMapEntryOverheadBytes
		if used+size > budget {
			// Skip only this object: a smaller one later in the catalog can
			// still be published.
			index.Assets[id] = GoldenMetadata{RenderMode: "tooLarge", Reason: "sizeLimit"}
			continue
		}
		used += size
		content[key] = string(rendered)
		index.Assets[id] = GoldenMetadata{RenderMode: renderMode(applied[id], overridden[id], sharedSlices[id]), Reason: reasons[id]}
	}

	for i := range snapshot.Assets {
		if _, ok := content[snapshot.Assets[i].GoldenKey]; !ok {
			snapshot.Assets[i].GoldenKey = ""
		}
	}
	return content, index
}

// renderMode keeps a drift verdict honest without publishing ignored values:
// "applied" promises the golden bytes are the effective desired object, so an
// object shaped by a validated patch or an ignored-field mask says so instead.
//
// A shared slice gets its own mode. Its asset contributes part of an object it
// does not own, so the aggregate applies it without the patcher ever recording
// an effective desired object for it, and it would otherwise fall through to
// "preview" — which the contract defines as not currently effective — while
// being applied.
func renderMode(applied, overridden, sharedSlice bool) string {
	switch {
	case sharedSlice:
		return "appliedSlice"
	case applied && overridden:
		return "appliedWithOverrides"
	case applied:
		return "applied"
	default:
		return "preview"
	}
}

// summaryData marshals the summary ConfigMap, shedding assets if the snapshot
// does not fit. Feature discovery is preserved first because it is what makes
// the summary useful; assets can be re-derived from the cluster.
func summaryData(snapshot Response, index GoldenIndex) (map[string]string, error) {
	data, fits, err := marshalSummary(snapshot, index)
	if err != nil || fits {
		return data, err
	}

	snapshot.Assets = []Asset{}
	snapshot.Truncated, snapshot.TruncationReason = true, "sizeLimit"
	data, fits, err = marshalSummary(snapshot, index)
	if err != nil || fits {
		return data, err
	}

	// Features alone should stay far below the limit; this only guards an
	// unexpected future catalog explosion.
	fallback := Response{
		APIVersion: snapshot.APIVersion, Generation: snapshot.Generation,
		State: "error", Reason: "summaryTooLarge",
		Features: []Feature{}, Assets: []Asset{},
		Truncated: true, TruncationReason: "sizeLimit",
	}
	data, _, err = marshalSummary(fallback, GoldenIndex{Generation: snapshot.Generation, Assets: map[string]GoldenMetadata{}})
	return data, err
}

func marshalSummary(snapshot Response, index GoldenIndex) (map[string]string, bool, error) {
	encodedSnapshot, err := json.Marshal(snapshot)
	if err != nil {
		return nil, false, err
	}
	encodedIndex, err := json.Marshal(index)
	if err != nil {
		return nil, false, err
	}
	data := map[string]string{"snapshot.json": string(encodedSnapshot), "index.json": string(encodedIndex)}
	size := configMapMetadataBytes + len(encodedSnapshot) + len(encodedIndex) + 2*configMapEntryOverheadBytes
	return data, size <= maxInspectionConfigMapDataBytes, nil
}

// publishedContentEqual reports whether the persisted objects already carry
// this semantic content. Generation and reconciliation freshness are excluded:
// neither is content, and treating them as such would advance the generation on
// every reconciliation and force Console to re-fetch unchanged golden objects.
func publishedContentEqual(existingSummary, existingGolden *corev1.ConfigMap, snapshot Response, goldenContent map[string]string, index GoldenIndex) bool {
	if existingSummary == nil || existingGolden == nil {
		return false
	}
	persistedGolden := maps.Clone(existingGolden.Data)
	delete(persistedGolden, GoldenGenerationKey)
	if !maps.Equal(persistedGolden, goldenContent) {
		return false
	}

	persistedSnapshot, err := decodeSummary(existingSummary)
	if err != nil {
		return false
	}
	// Render the candidate the way the write would and compare that, rather
	// than the snapshot it was rendered from. summaryData sheds assets, and
	// then features, when the payload exceeds the ConfigMap budget, so a
	// truncated publication never matches the untruncated snapshot it came
	// from: the comparison would fail on every round and advance the
	// generation without a semantic change. Rendering first also makes a
	// snapshot that has shrunk back under the budget compare as different,
	// which it is, so the shed assets are republished.
	snapshot.Generation, index.Generation = persistedSnapshot.Generation, persistedSnapshot.Generation
	retainPersistedFreshness(existingSummary, &snapshot)
	candidate, err := summaryData(snapshot, index)
	if err != nil {
		return false
	}
	return maps.Equal(candidate, existingSummary.Data)
}

func retainPersistedFreshness(existingSummary *corev1.ConfigMap, snapshot *Response) {
	persisted, err := decodeSummary(existingSummary)
	if err != nil {
		return
	}
	snapshot.ObservedAt = persisted.ObservedAt
	snapshot.LastSuccessfulReconcile = persisted.LastSuccessfulReconcile
	snapshot.LastFailedReconcile = persisted.LastFailedReconcile
}

// retainPersistedTransitionTimes restores the published lastTransitionTime for
// every asset whose identity, state and reason are unchanged. Such a row did
// not transition from a consumer's point of view, whatever intermediate states
// the store passed through while the round was in flight.
func retainPersistedTransitionTimes(existingSummary *corev1.ConfigMap, snapshot *Response) {
	if existingSummary == nil {
		return
	}
	persisted, err := decodeSummary(existingSummary)
	if err != nil {
		return
	}
	published := make(map[string]Asset, len(persisted.Assets))
	for _, asset := range persisted.Assets {
		published[asset.ID] = asset
	}
	for i := range snapshot.Assets {
		asset := &snapshot.Assets[i]
		was, found := published[asset.ID]
		if !found || was.LastTransitionTime.IsZero() {
			continue
		}
		if was.State != asset.State || was.Reason != asset.Reason ||
			was.APIVersion != asset.APIVersion || was.Kind != asset.Kind ||
			was.Name != asset.Name || was.Namespace != asset.Namespace {
			continue
		}
		asset.LastTransitionTime = was.LastTransitionTime
	}
}

func persistedFreshnessIsRecent(existingSummary *corev1.ConfigMap, now time.Time) bool {
	persisted, err := decodeSummary(existingSummary)
	if err != nil || persisted.ObservedAt == nil {
		return false
	}
	return now.Sub(*persisted.ObservedAt) < inspectionHeartbeatInterval
}

// persistedGeneration resumes from the greatest durable generation so a
// restarted pod or a new leader never reuses one. The golden marker can lead
// the summary when a previous publication crashed between the two writes.
func persistedGeneration(existingSummary, existingGolden *corev1.ConfigMap) uint64 {
	var generation uint64
	if existingSummary != nil {
		if snapshot, err := decodeSummary(existingSummary); err == nil {
			generation = snapshot.Generation
		}
	}
	if existingGolden != nil {
		if marker, err := strconv.ParseUint(existingGolden.Data[GoldenGenerationKey], 10, 64); err == nil && marker > generation {
			generation = marker
		}
	}
	return generation
}

// decodeSummary returns the published snapshot. The persisted index is not
// decoded: the comparison that needs it renders a candidate summary and
// compares the written form instead.
func decodeSummary(cm *corev1.ConfigMap) (Response, error) {
	var snapshot Response
	err := json.Unmarshal([]byte(cm.Data["snapshot.json"]), &snapshot)
	return snapshot, err
}

// readInspectionConfigMap returns the existing inspection object, or nil when
// it does not exist yet. It refuses an object that merely shares the reserved
// name: adopting it could expose a foreign workload's data or make it
// garbage-collectable through an HCO owner reference. A labeled object is ours
// to update, including when it moves between ownerless and HCO-owned.
func readInspectionConfigMap(ctx context.Context, reader client.Reader, namespace, name string) (*corev1.ConfigMap, error) {
	cm := &corev1.ConfigMap{}
	err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, cm)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	for key, value := range inspectionLabels() {
		if cm.Labels[key] != value {
			return nil, fmt.Errorf("refusing to adopt foreign ConfigMap %s/%s: missing inspection provenance labels", namespace, name)
		}
	}
	return cm, nil
}

// writeConfigMap creates or updates an inspection ConfigMap. It is a no-op when
// the data, labels, and owner references already match, and it repairs label or
// ownership drift even when the data is unchanged.
func writeConfigMap(ctx context.Context, c client.Client, namespace, name string, existing *corev1.ConfigMap, data map[string]string, ownerReferences []metav1.OwnerReference) error {
	if existing == nil {
		return c.Create(ctx, &corev1.ConfigMap{
			Name: name, Namespace: namespace, Labels: inspectionLabels(), OwnerReferences: ownerReferences,
			Data: data,
		})
	}
	if maps.Equal(existing.Data, data) && reflect.DeepEqual(existing.OwnerReferences, ownerReferences) {
		return nil
	}
	updated := existing.DeepCopy()
	updated.Data = data
	if updated.Labels == nil {
		updated.Labels = map[string]string{}
	}
	maps.Copy(updated.Labels, inspectionLabels())
	updated.OwnerReferences = ownerReferences
	return c.Update(ctx, updated)
}

func inspectionLabels() map[string]string {
	return map[string]string{InspectionLabel: "true", ManagedByLabel: ManagedByValue}
}

// SetOwner gives the inspection ConfigMaps the same lifecycle as the HCO they
// explain. A nil or identity-less owner is ignored so early reconciliation and
// unit tests stay safe.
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
// reference that garbage collection would immediately act on.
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

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

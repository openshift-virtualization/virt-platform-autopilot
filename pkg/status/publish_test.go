package status

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/kubevirt/virt-platform-autopilot/pkg/assets"
)

type cacheRestrictedClient struct{ client.Client }

func TestPublishWritesSummaryAndGoldenConfigMaps(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	store := NewStore()
	object := &unstructured.Unstructured{}
	object.SetAPIVersion("v1")
	object.SetKind("ConfigMap")
	object.SetNamespace("openshift-cnv")
	object.SetName("example")
	store.SetGolden("example-asset", object)
	secret := &unstructured.Unstructured{}
	secret.SetAPIVersion("v1")
	secret.SetKind("Secret")
	secret.SetNamespace("openshift-cnv")
	secret.SetName("must-not-publish")
	store.SetGolden("sensitive-asset", secret)
	store.ObserveAsset("example-asset", object, "excluded", "rootExclusion")
	store.MarkReconciled()
	testClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	if err := store.Publish(context.Background(), testClient, testClient, "openshift-cnv"); err != nil {
		t.Fatalf("publish inspection: %v", err)
	}
	summary := &corev1.ConfigMap{}
	if err := testClient.Get(context.Background(), client.ObjectKey{Namespace: "openshift-cnv", Name: SummaryConfigMapName}, summary); err != nil {
		t.Fatalf("get summary: %v", err)
	}
	var response Response
	if err := json.Unmarshal([]byte(summary.Data["snapshot.json"]), &response); err != nil {
		t.Fatalf("decode summary: %v", err)
	}
	if len(response.Assets) != 1 || response.Assets[0].GoldenKey != "example-asset.json" {
		t.Fatalf("unexpected published summary: %#v", response)
	}
	golden := &corev1.ConfigMap{}
	if err := testClient.Get(context.Background(), client.ObjectKey{Namespace: "openshift-cnv", Name: GoldenConfigMapName}, golden); err != nil {
		t.Fatalf("get golden: %v", err)
	}
	if _, ok := golden.Data["example-asset.json"]; !ok {
		t.Fatalf("golden data does not contain the asset: %#v", golden.Data)
	}
	if _, ok := golden.Data["sensitive-asset.json"]; ok {
		t.Fatalf("golden data must not contain a Secret: %#v", golden.Data)
	}
	var index GoldenIndex
	if err := json.Unmarshal([]byte(summary.Data["index.json"]), &index); err != nil {
		t.Fatalf("decode golden index: %v", err)
	}
	if index.Generation != response.Generation {
		t.Fatalf("generation mismatch: summary=%d index=%d", response.Generation, index.Generation)
	}
	if got := index.Assets["example-asset"]; got.RenderMode != "preview" || got.Reason != "rootExclusion" {
		t.Fatalf("unexpected golden metadata: %#v", got)
	}
}

func TestPublishMarksOversizedGoldenObjectWithoutFailing(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	store := NewStore()
	object := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": "large"},
		"data":       map[string]any{"payload": strings.Repeat("x", maxInspectionConfigMapDataBytes)},
	}}
	store.SetGolden("large-asset", object)
	store.ObserveAsset("large-asset", object, "synced", "")
	testClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	if err := store.Publish(context.Background(), testClient, testClient, "openshift-cnv"); err != nil {
		t.Fatalf("publish oversized golden object: %v", err)
	}
	golden := &corev1.ConfigMap{}
	if err := testClient.Get(context.Background(), client.ObjectKey{Namespace: "openshift-cnv", Name: GoldenConfigMapName}, golden); err != nil {
		t.Fatalf("get golden: %v", err)
	}
	if _, ok := golden.Data["large-asset.json"]; ok {
		t.Fatalf("oversized object was published: %#v", golden.Data)
	}
	summary := &corev1.ConfigMap{}
	if err := testClient.Get(context.Background(), client.ObjectKey{Namespace: "openshift-cnv", Name: SummaryConfigMapName}, summary); err != nil {
		t.Fatalf("get summary: %v", err)
	}
	var response Response
	if err := json.Unmarshal([]byte(summary.Data["snapshot.json"]), &response); err != nil {
		t.Fatalf("decode summary: %v", err)
	}
	if response.Assets[0].GoldenKey != "" {
		t.Fatalf("oversized asset advertises missing golden content: %#v", response.Assets[0])
	}
	var index GoldenIndex
	if err := json.Unmarshal([]byte(summary.Data["index.json"]), &index); err != nil {
		t.Fatalf("decode golden index: %v", err)
	}
	if got := index.Assets["large-asset"]; got.RenderMode != "tooLarge" || got.Reason != "sizeLimit" {
		t.Fatalf("unexpected oversized metadata: %#v", got)
	}
}

func TestSummaryShedsAssetsWhenOversized(t *testing.T) {
	// A realistic overflow: a bounded feature catalog with an asset list that
	// grew past the ConfigMap budget.
	response := Response{
		APIVersion: "autopilot.kubevirt.io/status/v1alpha1", Generation: 1, State: "ready", Ready: true,
		Features: []Feature{{ID: "feature", Name: "Feature", Description: "Example", Maturity: "GA", Install: "always", Assets: []string{"asset"}, Availability: "healthy", Evidence: []FeatureEvidence{{AssetID: "asset", State: "synced"}}}},
	}
	for i := range 4000 {
		response.Assets = append(response.Assets, Asset{
			ID: fmt.Sprintf("asset-%d", i), APIVersion: "v1", Kind: "ConfigMap",
			Name: strings.Repeat("x", 200), Namespace: "openshift-cnv", State: "synced",
		})
	}

	data, err := summaryData(response, GoldenIndex{Generation: 1, Assets: map[string]GoldenMetadata{}})
	if err != nil {
		t.Fatal(err)
	}
	var published Response
	if err := json.Unmarshal([]byte(data["snapshot.json"]), &published); err != nil {
		t.Fatal(err)
	}
	if published.State != "ready" || !published.Truncated || published.TruncationReason != "sizeLimit" || len(published.Features) != 1 {
		t.Fatalf("oversized summary lost feature discovery: %#v", published)
	}
	if len(published.Assets) != 0 {
		t.Fatalf("assets were not shed from the oversized summary: %d remain", len(published.Assets))
	}
}

func TestSummaryFallsBackToErrorSnapshotWhenFeaturesAloneOverflow(t *testing.T) {
	// Features alone should never approach the limit; this only guards an
	// unexpected future catalog explosion from producing an unwritable object.
	large := strings.Repeat("x", maxInspectionConfigMapDataBytes)
	response := Response{
		APIVersion: "autopilot.kubevirt.io/status/v1alpha1", Generation: 1, State: "ready", Ready: true,
		Features: []Feature{{ID: "feature", Name: "Feature", Description: large, Maturity: "GA", Install: "always", Availability: "healthy"}},
	}

	data, err := summaryData(response, GoldenIndex{Generation: 1, Assets: map[string]GoldenMetadata{}})
	if err != nil {
		t.Fatal(err)
	}
	var published Response
	if err := json.Unmarshal([]byte(data["snapshot.json"]), &published); err != nil {
		t.Fatal(err)
	}
	if published.State != "error" || published.Reason != "summaryTooLarge" || !published.Truncated {
		t.Fatalf("unexpected fallback snapshot: %#v", published)
	}
	if len(data["snapshot.json"])+len(data["index.json"]) > maxInspectionConfigMapDataBytes {
		t.Fatal("fallback snapshot still exceeds the ConfigMap budget")
	}
}

func TestPublishHidesSecretGoldenReference(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	store := NewStore()
	secret := &unstructured.Unstructured{}
	secret.SetAPIVersion("v1")
	secret.SetKind("Secret")
	secret.SetName("must-not-publish")
	store.SetGolden("sensitive-asset", secret)
	store.ObserveAsset("sensitive-asset", secret, "synced", "")
	testClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	if err := store.Publish(context.Background(), testClient, testClient, "openshift-cnv"); err != nil {
		t.Fatalf("publish Secret inspection: %v", err)
	}
	summary := &corev1.ConfigMap{}
	if err := testClient.Get(context.Background(), client.ObjectKey{Namespace: "openshift-cnv", Name: SummaryConfigMapName}, summary); err != nil {
		t.Fatalf("get summary: %v", err)
	}
	var response Response
	if err := json.Unmarshal([]byte(summary.Data["snapshot.json"]), &response); err != nil {
		t.Fatalf("decode summary: %v", err)
	}
	if response.Assets[0].GoldenKey != "" {
		t.Fatalf("Secret advertises missing golden content: %#v", response.Assets[0])
	}
	golden := &corev1.ConfigMap{}
	if err := testClient.Get(context.Background(), client.ObjectKey{Namespace: "openshift-cnv", Name: GoldenConfigMapName}, golden); err != nil {
		t.Fatalf("get golden: %v", err)
	}
	var index GoldenIndex
	if err := json.Unmarshal([]byte(summary.Data["index.json"]), &index); err != nil {
		t.Fatalf("decode golden index: %v", err)
	}
	if got := index.Assets["sensitive-asset"]; got.RenderMode != "notExposed" || got.Reason != "sensitiveContent" {
		t.Fatalf("unexpected Secret metadata: %#v", got)
	}
}

func TestPublishGenerationContinuesAfterStoreRestart(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	testClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	first := NewStore()
	if err := first.Publish(context.Background(), testClient, testClient, "openshift-cnv"); err != nil {
		t.Fatalf("first publish: %v", err)
	}
	second := NewStore()
	second.MarkFailed()
	if err := second.Publish(context.Background(), testClient, testClient, "openshift-cnv"); err != nil {
		t.Fatalf("second publish: %v", err)
	}
	summary := &corev1.ConfigMap{}
	if err := testClient.Get(context.Background(), client.ObjectKey{Namespace: "openshift-cnv", Name: SummaryConfigMapName}, summary); err != nil {
		t.Fatalf("get summary: %v", err)
	}
	var response Response
	if err := json.Unmarshal([]byte(summary.Data["snapshot.json"]), &response); err != nil {
		t.Fatalf("decode summary: %v", err)
	}
	if response.Generation != 2 {
		t.Fatalf("generation = %d, want 2", response.Generation)
	}
}

func TestPublishRefreshesLivenessAtHeartbeatInterval(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	testClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	store := NewStore()
	store.MarkReconciled()
	if err := store.Publish(context.Background(), testClient, testClient, "openshift-cnv"); err != nil {
		t.Fatalf("first publish: %v", err)
	}

	// A new successful attempt updates in-memory freshness, but does not write
	// before the heartbeat is due.
	store.MarkReconciled()
	if err := store.Publish(context.Background(), testClient, testClient, "openshift-cnv"); err != nil {
		t.Fatalf("unchanged publish: %v", err)
	}
	summary := &corev1.ConfigMap{}
	if err := testClient.Get(context.Background(), client.ObjectKey{Namespace: "openshift-cnv", Name: SummaryConfigMapName}, summary); err != nil {
		t.Fatalf("get summary: %v", err)
	}
	var response Response
	if err := json.Unmarshal([]byte(summary.Data["snapshot.json"]), &response); err != nil {
		t.Fatalf("decode summary: %v", err)
	}
	if response.Generation != 1 {
		t.Fatalf("generation before heartbeat = %d, want 1", response.Generation)
	}
	golden := &corev1.ConfigMap{}
	if err := testClient.Get(context.Background(), client.ObjectKey{Namespace: "openshift-cnv", Name: GoldenConfigMapName}, golden); err != nil {
		t.Fatalf("get golden before heartbeat: %v", err)
	}
	goldenBefore := maps.Clone(golden.Data)

	old := time.Now().UTC().Add(-inspectionHeartbeatInterval - time.Second)
	oldPublished := old
	response.ObservedAt, response.LastSuccessfulReconcile = &old, &old
	raw, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	summary.Data["snapshot.json"] = string(raw)
	if err := testClient.Update(context.Background(), summary); err != nil {
		t.Fatalf("age summary: %v", err)
	}
	if err := store.Publish(context.Background(), testClient, testClient, "openshift-cnv"); err != nil {
		t.Fatalf("heartbeat publish: %v", err)
	}
	if err := testClient.Get(context.Background(), client.ObjectKey{Namespace: "openshift-cnv", Name: SummaryConfigMapName}, summary); err != nil {
		t.Fatalf("get heartbeated summary: %v", err)
	}
	if err := json.Unmarshal([]byte(summary.Data["snapshot.json"]), &response); err != nil {
		t.Fatalf("decode heartbeated summary: %v", err)
	}
	if response.Generation != 1 || response.ObservedAt == nil || !response.ObservedAt.After(oldPublished) {
		t.Fatalf("heartbeat did not refresh liveness (old=%s): %#v", oldPublished, response)
	}
	if err := testClient.Get(context.Background(), client.ObjectKey{Namespace: "openshift-cnv", Name: GoldenConfigMapName}, golden); err != nil {
		t.Fatalf("get golden after heartbeat: %v", err)
	}
	if !reflect.DeepEqual(goldenBefore, golden.Data) {
		t.Fatalf("heartbeat rewrote golden data: before=%#v after=%#v", goldenBefore, golden.Data)
	}
}

func TestPublishLabelsAndOwnsInspectionConfigMaps(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	store := NewStore()
	owner := &unstructured.Unstructured{}
	owner.SetAPIVersion("hco.kubevirt.io/v1beta1")
	owner.SetKind("HyperConverged")
	owner.SetNamespace("openshift-cnv")
	owner.SetName("kubevirt-hyperconverged")
	owner.SetUID("test-hco")
	store.SetOwner(owner)
	testClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	if err := store.Publish(context.Background(), testClient, testClient, "openshift-cnv"); err != nil {
		t.Fatalf("publish inspection: %v", err)
	}
	for _, name := range []string{SummaryConfigMapName, GoldenConfigMapName} {
		cm := &corev1.ConfigMap{}
		if err := testClient.Get(context.Background(), client.ObjectKey{Namespace: "openshift-cnv", Name: name}, cm); err != nil {
			t.Fatalf("get %s: %v", name, err)
		}
		if cm.Labels[ManagedByLabel] != ManagedByValue || cm.Labels[InspectionLabel] != "true" {
			t.Fatalf("inspection metadata missing from %s: %#v", name, cm.Labels)
		}
		if len(cm.OwnerReferences) != 1 || cm.OwnerReferences[0].UID != "test-hco" {
			t.Fatalf("inspection owner missing from %s: %#v", name, cm.OwnerReferences)
		}
	}
}

func TestPublishRebindsOwnershipWithoutAdvancingGeneration(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	store := NewStore()
	owner := &unstructured.Unstructured{}
	owner.SetAPIVersion("hco.kubevirt.io/v1beta1")
	owner.SetKind("HyperConverged")
	owner.SetNamespace("openshift-cnv")
	owner.SetName("kubevirt-hyperconverged")
	owner.SetUID("test-hco")
	store.SetOwner(owner)
	store.MarkReconciled()
	testClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	if err := store.Publish(context.Background(), testClient, testClient, "openshift-cnv"); err != nil {
		t.Fatalf("initial publish: %v", err)
	}
	generation := uint64(0)
	for _, name := range []string{SummaryConfigMapName, GoldenConfigMapName} {
		cm := &corev1.ConfigMap{}
		if err := testClient.Get(context.Background(), client.ObjectKey{Namespace: "openshift-cnv", Name: name}, cm); err != nil {
			t.Fatal(err)
		}
		if name == SummaryConfigMapName {
			var response Response
			if err := json.Unmarshal([]byte(cm.Data["snapshot.json"]), &response); err != nil {
				t.Fatal(err)
			}
			generation = response.Generation
		}
		// Simulate ownership drift: content stays identical, owner is lost.
		// Labels stay: they are how publication proves provenance after a
		// restart, and a labeled object may transition between ownerless and
		// HCO-owned states.
		cm.OwnerReferences = nil
		if err := testClient.Update(context.Background(), cm); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Publish(context.Background(), testClient, testClient, "openshift-cnv"); err != nil {
		t.Fatalf("republish after ownership loss: %v", err)
	}
	for _, name := range []string{SummaryConfigMapName, GoldenConfigMapName} {
		cm := &corev1.ConfigMap{}
		if err := testClient.Get(context.Background(), client.ObjectKey{Namespace: "openshift-cnv", Name: name}, cm); err != nil {
			t.Fatal(err)
		}
		if len(cm.OwnerReferences) != 1 || cm.OwnerReferences[0].UID != "test-hco" {
			t.Fatalf("ownership was not rebound on %s: %#v", name, cm.OwnerReferences)
		}
		if cm.Labels[ManagedByLabel] != ManagedByValue {
			t.Fatalf("inspection labels were not rebound on %s: %#v", name, cm.Labels)
		}
		if name == SummaryConfigMapName {
			var response Response
			if err := json.Unmarshal([]byte(cm.Data["snapshot.json"]), &response); err != nil {
				t.Fatal(err)
			}
			if response.Generation != generation {
				t.Fatalf("generation advanced on ownership-only change: got %d, want %d", response.Generation, generation)
			}
		} else if cm.Data[GoldenGenerationKey] != fmt.Sprint(generation) {
			t.Fatalf("golden generation changed on ownership-only change: %#v", cm.Data)
		}
	}
}

func TestPublishAdvancesPastGoldenOnlyWrite(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	// This represents a process crash after golden content is written but
	// before its matching summary is persisted.
	testClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&corev1.ConfigMap{
		Name: GoldenConfigMapName, Namespace: "openshift-cnv",
		Labels: inspectionLabels(),
		Data:   map[string]string{GoldenGenerationKey: "5"},
	}).Build()
	store := NewStore()
	store.MarkFailed()
	if err := store.Publish(context.Background(), testClient, testClient, "openshift-cnv"); err != nil {
		t.Fatalf("publish after golden-only write: %v", err)
	}
	summary := &corev1.ConfigMap{}
	if err := testClient.Get(context.Background(), client.ObjectKey{Namespace: "openshift-cnv", Name: SummaryConfigMapName}, summary); err != nil {
		t.Fatalf("get summary: %v", err)
	}
	var response Response
	if err := json.Unmarshal([]byte(summary.Data["snapshot.json"]), &response); err != nil {
		t.Fatalf("decode summary: %v", err)
	}
	if response.Generation != 6 {
		t.Fatalf("generation = %d, want 6", response.Generation)
	}
}

func TestPublishReadsInspectionConfigMapsDirectly(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	direct := fake.NewClientBuilder().WithScheme(scheme).Build()
	store := NewStore()
	if err := store.Publish(context.Background(), cacheRestrictedClient{direct}, direct, "openshift-cnv"); err != nil {
		t.Fatalf("publish using direct reader: %v", err)
	}
	cm := &corev1.ConfigMap{}
	if err := direct.Get(context.Background(), client.ObjectKey{Namespace: "openshift-cnv", Name: SummaryConfigMapName}, cm); err != nil {
		t.Fatalf("summary was not created: %v", err)
	}
}

func TestPublishRecoversFromMalformedPersistedSnapshot(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	direct := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&corev1.ConfigMap{
		Name: SummaryConfigMapName, Namespace: "openshift-cnv",
		Labels: inspectionLabels(),
		Data:   map[string]string{"snapshot.json": "{"},
	}).Build()
	store := NewStore()
	if err := store.Publish(context.Background(), direct, direct, "openshift-cnv"); err != nil {
		t.Fatalf("publish after malformed snapshot: %v", err)
	}
}

const inspectionSchemaPath = "../../docs/console-inspection-v1alpha1.schema.json"

func loadInspectionSchema(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(inspectionSchemaPath)
	if err != nil {
		t.Fatalf("read schema: %v", err)
	}
	var schema map[string]any
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatalf("decode schema: %v", err)
	}
	return schema
}

// schemaDef returns a named definition, or the schema root for "".
func schemaDef(t *testing.T, schema map[string]any, name string) map[string]any {
	t.Helper()
	if name == "" {
		return schema
	}
	defs, ok := schema["$defs"].(map[string]any)
	if !ok {
		t.Fatal("schema has no $defs")
	}
	def, ok := defs[name].(map[string]any)
	if !ok {
		t.Fatalf("schema has no $defs/%s", name)
	}
	return def
}

func schemaRequired(t *testing.T, def map[string]any) []string {
	t.Helper()
	raw, _ := def["required"].([]any)
	required := make([]string, 0, len(raw))
	for _, field := range raw {
		required = append(required, field.(string))
	}
	if len(required) == 0 {
		t.Fatal("definition declares no required fields")
	}
	return required
}

func schemaEnum(t *testing.T, def map[string]any) map[string]bool {
	t.Helper()
	raw, ok := def["enum"].([]any)
	if !ok {
		t.Fatal("definition declares no enum")
	}
	values := make(map[string]bool, len(raw))
	for _, value := range raw {
		values[value.(string)] = true
	}
	return values
}

func encodeToMap(t *testing.T, value any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return object
}

// populatedSnapshot is a fully populated example of everything the publisher
// can emit. The schema tests assert the published envelope against it rather
// than against a schema validator, so the contract stays checked without a
// JSON Schema dependency.
func populatedSnapshot() Response {
	now := time.Now().UTC()
	return Response{
		APIVersion: "autopilot.kubevirt.io/status/v1alpha1", Generation: 7, State: "ready", Ready: true,
		ObservedAt: &now, LastSuccessfulReconcile: &now,
		Features: []Feature{{
			ID: "cpu-manager", Name: "CPU Manager", Description: "Pins virtual machine CPUs", Maturity: "GA",
			Install: "always", Assets: []string{"cpu-manager"}, Availability: "healthy",
			Evidence: []FeatureEvidence{{AssetID: "cpu-manager", State: "synced"}},
			Rollout: &Rollout{
				ContainsMachineConfig: true, ExpectedDisruption: "nodeRebootPossible",
				RebootAvoidance: &RebootAvoidance{Coverage: "full", PolicyAssetIDs: []string{"cpu-manager-policy"}},
			},
			Enablement: &Enablement{
				State:         "notConfigured",
				Prerequisites: []Prerequisite{{Type: "kubevirtFeatureGate", Name: "CPUManager", Satisfied: true}},
				Controls: []EnablementControl{{
					ID: "cpu-manager", Label: "Enable CPU Manager", Assets: []string{"cpu-manager"},
					Action: &EnablementAction{
						Target: ResourceRef{Group: "hco.kubevirt.io", Version: "v1beta1", Resource: "hyperconvergeds", Kind: "HyperConverged", Namespace: "openshift-cnv", Name: "kubevirt-hyperconverged", UID: "uid-1"},
						Method: "PATCH", PatchType: "application/json-patch+json",
						Patch: []JSONPatchOperation{
							{Op: "test", Path: "/metadata/uid", Value: "uid-1"},
							{Op: "add", Path: "/metadata/annotations/platform.kubevirt.io~1enable-cpu-manager", Value: "true"},
						},
					},
				}},
			},
		}},
		Assets: []Asset{{
			ID: "cpu-manager", APIVersion: "machineconfiguration.openshift.io/v1", Kind: "MachineConfig",
			Name: "99-virt-cpu-manager", State: "synced", LastTransitionTime: now, GoldenKey: "cpu-manager.json",
		}},
	}
}

func TestSchemaRequiredFieldsAreAlwaysPublished(t *testing.T) {
	schema := loadInspectionSchema(t)
	snapshot := encodeToMap(t, populatedSnapshot())
	feature := snapshot["features"].([]any)[0].(map[string]any)
	enablement := feature["enablement"].(map[string]any)
	control := enablement["controls"].([]any)[0].(map[string]any)
	rollout := feature["rollout"].(map[string]any)

	for _, testCase := range []struct {
		definition string
		object     map[string]any
	}{
		{"", snapshot},
		{"feature", feature},
		{"evidence", feature["evidence"].([]any)[0].(map[string]any)},
		{"enablement", enablement},
		{"enablementControl", control},
		{"enablementAction", control["action"].(map[string]any)},
		{"prerequisite", enablement["prerequisites"].([]any)[0].(map[string]any)},
		{"rollout", rollout},
		{"rebootAvoidance", rollout["rebootAvoidance"].(map[string]any)},
		{"asset", snapshot["assets"].([]any)[0].(map[string]any)},
		{"goldenIndex", encodeToMap(t, GoldenIndex{Generation: 7, Assets: map[string]GoldenMetadata{}})},
		{"goldenMetadata", encodeToMap(t, GoldenMetadata{RenderMode: "applied"})},
	} {
		name := testCase.definition
		if name == "" {
			name = "snapshot"
		}
		t.Run(name, func(t *testing.T) {
			for _, field := range schemaRequired(t, schemaDef(t, schema, testCase.definition)) {
				if _, ok := testCase.object[field]; !ok {
					t.Errorf("required field %q is absent from the published %s: an omitempty tag would break the contract", field, name)
				}
			}
		})
	}
}

func TestSchemaDeclaresEveryEmittedValue(t *testing.T) {
	schema := loadInspectionSchema(t)

	apiVersion, _ := schemaDef(t, schema, "")["properties"].(map[string]any)["apiVersion"].(map[string]any)["const"].(string)
	if published := NewStore().Snapshot().APIVersion; published != apiVersion {
		t.Errorf("published apiVersion %q does not match the schema const %q", published, apiVersion)
	}

	reasons := schemaEnum(t, schemaDef(t, schema, "assetReason"))
	for _, reason := range AssetReasonCodes {
		if !reasons[reason] {
			t.Errorf("schema omits emitted asset reason %q", reason)
		}
	}
	if len(reasons) != len(AssetReasonCodes) {
		t.Errorf("schema declares %d asset reasons, the publisher emits %d", len(reasons), len(AssetReasonCodes))
	}

	renderModes := schemaEnum(t, schemaDef(t, schema, "renderMode"))
	for _, emitted := range []string{renderMode(true, false, false), renderMode(true, true, false), renderMode(false, false, false), renderMode(false, false, true), "notExposed", "tooLarge"} {
		if !renderModes[emitted] {
			t.Errorf("schema omits emitted render mode %q", emitted)
		}
	}
}

func TestFeatureEvidenceMarshalsAsEmptyArray(t *testing.T) {
	// Guards the common feature.evidence.map(...) consumer path from
	// regressing to JSON null.
	store := NewStore()
	store.SetFeatures(&assets.FeatureCatalog{Features: []assets.FeatureStatus{{ID: "feature", Name: "feature"}}}, map[string]bool{"feature": true}, nil, nil)
	raw, err := json.Marshal(store.Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"evidence":[]`) {
		t.Fatalf("feature evidence is not an empty array: %s", raw)
	}
}

func TestPublishRefusesToAdoptForeignConfigMaps(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	foreign := &corev1.ConfigMap{
		Name: SummaryConfigMapName, Namespace: "openshift-cnv",
		Data: map[string]string{"snapshot.json": `{"generation": 42}`},
	}
	testClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(foreign).Build()
	store := NewStore()
	store.MarkReconciled()
	if err := store.Publish(context.Background(), testClient, testClient, "openshift-cnv"); err == nil {
		t.Fatal("publish adopted a foreign ConfigMap at the reserved name")
	}
	cm := &corev1.ConfigMap{}
	if err := testClient.Get(context.Background(), client.ObjectKey{Namespace: "openshift-cnv", Name: SummaryConfigMapName}, cm); err != nil {
		t.Fatal(err)
	}
	if cm.Data["snapshot.json"] != `{"generation": 42}` || len(cm.Labels) != 0 || len(cm.OwnerReferences) != 0 {
		t.Fatalf("foreign ConfigMap was modified: %#v", cm)
	}
}

func (c cacheRestrictedClient) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return fmt.Errorf("unknown namespace for the cache")
}

func TestSetUnavailableClearsDurableInspectionContent(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	store := NewStore()
	object := &unstructured.Unstructured{}
	object.SetKind("ConfigMap")
	object.SetName("example")
	store.SetGolden("example-asset", object)
	store.ObserveAsset("example-asset", object, "synced", "")
	store.SetUnavailable("disabled", "autopilotOptOut")
	testClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	if err := store.Publish(context.Background(), testClient, testClient, "openshift-cnv"); err != nil {
		t.Fatalf("publish unavailable snapshot: %v", err)
	}
	summary := &corev1.ConfigMap{}
	if err := testClient.Get(context.Background(), client.ObjectKey{Namespace: "openshift-cnv", Name: SummaryConfigMapName}, summary); err != nil {
		t.Fatalf("get summary: %v", err)
	}
	var response Response
	if err := json.Unmarshal([]byte(summary.Data["snapshot.json"]), &response); err != nil {
		t.Fatalf("decode summary: %v", err)
	}
	if response.State != "disabled" || response.Reason != "autopilotOptOut" || response.Ready || len(response.Assets) != 0 {
		t.Fatalf("unexpected unavailable snapshot: %#v", response)
	}
	golden := &corev1.ConfigMap{}
	if err := testClient.Get(context.Background(), client.ObjectKey{Namespace: "openshift-cnv", Name: GoldenConfigMapName}, golden); err != nil {
		t.Fatalf("get golden: %v", err)
	}
	var index GoldenIndex
	if err := json.Unmarshal([]byte(summary.Data["index.json"]), &index); err != nil {
		t.Fatalf("decode golden index: %v", err)
	}
	if len(golden.Data) != 1 || golden.Data[GoldenGenerationKey] == "" || len(index.Assets) != 0 {
		t.Fatalf("golden content was not cleared: %#v", golden.Data)
	}
}

// TestPublishDoesNotRewriteSummaryWhenOnlyTransitionTimeChurns reproduces the
// node disruption policy companion: the asset loop records it excluded and the
// aggregate records it synced in the same round, so the store restamps
// lastTransitionTime on every reconciliation while the published state is
// unchanged. Without retention that rewrote the summary ConfigMap, advanced
// the generation, and woke every watcher once per reconcile.
func TestPublishDoesNotRewriteSummaryWhenOnlyTransitionTimeChurns(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	object := &unstructured.Unstructured{}
	object.SetAPIVersion("operator.openshift.io/v1")
	object.SetKind("MachineConfiguration")
	object.SetName("cluster")

	store := NewStore()
	store.ObserveSharedAsset("policy", object, "synced", "", "spec.nodeDisruptionPolicy")
	store.MarkReconciled()
	testClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	if err := store.Publish(context.Background(), testClient, testClient, "openshift-cnv"); err != nil {
		t.Fatalf("publish inspection: %v", err)
	}
	first := &corev1.ConfigMap{}
	if err := testClient.Get(context.Background(), client.ObjectKey{Namespace: "openshift-cnv", Name: SummaryConfigMapName}, first); err != nil {
		t.Fatalf("get summary: %v", err)
	}

	// Next round: excluded then synced again, exactly as the controller and the
	// aggregate write it. Only lastTransitionTime moves.
	store.ObserveAsset("policy", object, "excluded", AssetReasonConditionNotMet)
	store.ObserveSharedAsset("policy", object, "synced", "", "spec.nodeDisruptionPolicy")
	store.MarkReconciled()
	if err := store.Publish(context.Background(), testClient, testClient, "openshift-cnv"); err != nil {
		t.Fatalf("republish inspection: %v", err)
	}
	second := &corev1.ConfigMap{}
	if err := testClient.Get(context.Background(), client.ObjectKey{Namespace: "openshift-cnv", Name: SummaryConfigMapName}, second); err != nil {
		t.Fatalf("get summary: %v", err)
	}

	if first.ResourceVersion != second.ResourceVersion {
		t.Errorf("summary ConfigMap was rewritten: resourceVersion %s -> %s", first.ResourceVersion, second.ResourceVersion)
	}
	if first.Data["snapshot.json"] != second.Data["snapshot.json"] {
		t.Errorf("summary content changed:\nbefore %s\nafter  %s", first.Data["snapshot.json"], second.Data["snapshot.json"])
	}

	// A real state change must still be published with a fresh timestamp.
	store.ObserveAsset("policy", object, "applyFailed", AssetReasonApplyFailed)
	store.MarkReconciled()
	if err := store.Publish(context.Background(), testClient, testClient, "openshift-cnv"); err != nil {
		t.Fatalf("publish after real change: %v", err)
	}
	third := &corev1.ConfigMap{}
	if err := testClient.Get(context.Background(), client.ObjectKey{Namespace: "openshift-cnv", Name: SummaryConfigMapName}, third); err != nil {
		t.Fatalf("get summary: %v", err)
	}
	var before, after Response
	if err := json.Unmarshal([]byte(second.Data["snapshot.json"]), &before); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(third.Data["snapshot.json"]), &after); err != nil {
		t.Fatal(err)
	}
	if after.Assets[0].State != "applyFailed" {
		t.Fatalf("state = %q, want applyFailed", after.Assets[0].State)
	}
	if !after.Assets[0].LastTransitionTime.After(before.Assets[0].LastTransitionTime) {
		t.Errorf("a real transition must advance lastTransitionTime: %v -> %v",
			before.Assets[0].LastTransitionTime, after.Assets[0].LastTransitionTime)
	}
	if after.Generation <= before.Generation {
		t.Errorf("a real transition must advance generation: %d -> %d", before.Generation, after.Generation)
	}
}

// TestPublishDoesNotRewriteTruncatedSummaryThatHasNotChanged covers the
// oversized path. summaryData sheds assets to fit the budget, so the published
// object never matches the snapshot it was rendered from. Comparing the two
// directly would fail on every round, advancing the generation and rewriting
// both ConfigMaps without a semantic change.
func TestPublishDoesNotRewriteTruncatedSummaryThatHasNotChanged(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	store := NewStore()
	for i := range 4000 {
		object := &unstructured.Unstructured{}
		object.SetAPIVersion("v1")
		object.SetKind("ConfigMap")
		object.SetName(strings.Repeat("x", 200))
		object.SetNamespace("openshift-cnv")
		store.ObserveAsset(fmt.Sprintf("asset-%d", i), object, "synced", "")
	}
	store.MarkReconciled()

	testClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	read := func(t *testing.T, name string) *corev1.ConfigMap {
		t.Helper()
		configMap := &corev1.ConfigMap{}
		if err := testClient.Get(context.Background(), client.ObjectKey{Namespace: "openshift-cnv", Name: name}, configMap); err != nil {
			t.Fatalf("get %s: %v", name, err)
		}
		return configMap
	}

	if err := store.Publish(context.Background(), testClient, testClient, "openshift-cnv"); err != nil {
		t.Fatalf("first publish: %v", err)
	}
	first := read(t, SummaryConfigMapName)
	var published Response
	if err := json.Unmarshal([]byte(first.Data["snapshot.json"]), &published); err != nil {
		t.Fatal(err)
	}
	if !published.Truncated || len(published.Assets) != 0 {
		t.Fatalf("this test needs a shed summary, got truncated=%v assets=%d", published.Truncated, len(published.Assets))
	}

	if err := store.Publish(context.Background(), testClient, testClient, "openshift-cnv"); err != nil {
		t.Fatalf("second publish: %v", err)
	}
	second := read(t, SummaryConfigMapName)
	if second.ResourceVersion != first.ResourceVersion {
		t.Fatalf("unchanged truncated summary was rewritten: resourceVersion %s -> %s", first.ResourceVersion, second.ResourceVersion)
	}

	var republished Response
	if err := json.Unmarshal([]byte(second.Data["snapshot.json"]), &republished); err != nil {
		t.Fatal(err)
	}
	if republished.Generation != published.Generation {
		t.Fatalf("truncation advanced the generation without a semantic change: %d -> %d", published.Generation, republished.Generation)
	}
}

// TestSharedSliceIsIndexedAsAppliedSlice covers a Node Disruption Policy
// companion. The aggregate applies its slice without the patcher recording an
// effective desired object for it, so it would otherwise be indexed "preview"
// while applied, which the contract defines as not currently effective.
func TestSharedSliceIsIndexedAsAppliedSlice(t *testing.T) {
	object := &unstructured.Unstructured{}
	object.SetAPIVersion("operator.openshift.io/v1")
	object.SetKind("MachineConfiguration")
	object.SetName("cluster")

	indexFor := func(t *testing.T, state, reason string) GoldenMetadata {
		t.Helper()
		store := NewStore()
		store.SetGolden("policy", object)
		store.ObserveSharedAsset("policy", object, state, reason, "spec.nodeDisruptionPolicy")
		snapshot := store.Snapshot()
		_, index := store.goldenContent(&snapshot)
		entry, ok := index.Assets["policy"]
		if !ok {
			t.Fatalf("no golden index entry for the shared asset: %#v", index.Assets)
		}
		return entry
	}

	if got := indexFor(t, "synced", "").RenderMode; got != "appliedSlice" {
		t.Fatalf("applied shared slice render mode = %q, want appliedSlice", got)
	}
	// An inactive sidecar is a preview like any other inactive asset: the
	// aggregate is not carrying its entries this round.
	if got := indexFor(t, "excluded", AssetReasonConditionNotMet).RenderMode; got != "preview" {
		t.Fatalf("excluded shared slice render mode = %q, want preview", got)
	}
}

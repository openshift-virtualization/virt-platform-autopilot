package status

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"strings"
	"testing"
	"time"

	jsonpatch "github.com/evanphx/json-patch/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/kubevirt/virt-platform-autopilot/pkg/assets"
)

func TestStoreRetainsLastDriftAfterSync(t *testing.T) {
	store := NewStore()
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion("v1")
	obj.SetKind("ConfigMap")
	obj.SetName("example")
	store.ObserveAsset("", obj, "drifted", "detected")
	store.ObserveAsset("", obj, "synced", "")
	assets := store.Snapshot().Assets
	if len(assets) != 1 || assets[0].State != "synced" || assets[0].LastDriftTime == nil {
		t.Fatalf("unexpected status snapshot: %#v", assets)
	}
}

func TestStoreLinksObservedAssetToGoldenConfiguration(t *testing.T) {
	store := NewStore()
	obj := &unstructured.Unstructured{}
	obj.SetKind("ConfigMap")
	obj.SetNamespace("openshift-cnv")
	obj.SetName("example")
	store.SetGolden("example-asset", obj)
	store.ObserveAsset("", obj, "synced", "")
	got := store.Snapshot().Assets
	if len(got) != 1 || got[0].ID == "" || got[0].GoldenKey != "" {
		t.Fatalf("unattributed observed asset must publish a non-empty stable ID but not link to golden configuration: %#v", got)
	}
	store.ObserveAsset("example-asset", obj, "synced", "")
	got = store.Snapshot().Assets
	if len(got) != 2 || got[1].ID != "example-asset" || got[1].GoldenKey != "example-asset.json" {
		t.Fatalf("observed asset was not linked to golden configuration: %#v", got)
	}
}

func TestStoreClearsEffectiveDesiredWithoutClearingGoldenConfiguration(t *testing.T) {
	store := NewStore()
	obj := &unstructured.Unstructured{}
	obj.SetKind("ConfigMap")
	obj.SetName("example")
	store.SetDesired("example-asset", obj)
	store.SetGolden("example-asset", obj)
	store.ObserveAsset("example-asset", obj, "synced", "")
	store.ClearDesired("example-asset")
	if store.Snapshot().Assets[0].GoldenKey != "example-asset.json" {
		t.Fatalf("expected golden configuration to remain available: %#v", store.Snapshot().Assets)
	}
}

func TestSharedAssetPublishesSidecarMetadataAndGoldenContent(t *testing.T) {
	store := NewStore()
	target := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "operator.openshift.io/v1", "kind": "MachineConfiguration", "metadata": map[string]any{"name": "cluster"}}}
	sidecar := target.DeepCopy()
	sidecar.Object["spec"] = map[string]any{"nodeDisruptionPolicy": map[string]any{"units": []any{}}}
	store.SetGolden("policy", sidecar)
	store.ObserveSharedAsset("policy", target, "synced", "", "spec.nodeDisruptionPolicy")
	asset := store.Snapshot().Assets[0]
	if !asset.SharedObject || asset.SharedPath != "spec.nodeDisruptionPolicy" || asset.GoldenKey != "policy.json" {
		t.Fatalf("shared sidecar was not described correctly: %#v", asset)
	}
}

func TestEnablementControlsAreSelfDescribingUIDBoundJSONPatches(t *testing.T) {
	hco := &unstructured.Unstructured{}
	hco.SetNamespace("openshift-cnv")
	hco.SetName("kubevirt-hyperconverged")
	hco.SetUID("uid-1234")
	enablementResult := enablement(assets.FeatureStatus{Enablement: []assets.FeatureEnablementControl{{ID: "example", Label: "Enable example", Annotation: "platform.kubevirt.io/enable-example", Value: "true"}}}, hco, nil)
	plan := enablementResult.Controls[0].Action
	if plan == nil || plan.Target.Group != "hco.kubevirt.io" || plan.Target.Namespace != "openshift-cnv" || plan.Target.Name != "kubevirt-hyperconverged" || plan.Target.UID != "uid-1234" || plan.Method != "PATCH" || plan.PatchType != "application/json-patch+json" {
		t.Fatalf("unexpected activation plan: %#v", plan)
	}
	if len(plan.Patch) != 3 {
		t.Fatalf("unexpected activation patch: %#v", plan.Patch)
	}
	if plan.Patch[0].Op != "test" || plan.Patch[0].Path != "/metadata/uid" || plan.Patch[0].Value != "uid-1234" {
		t.Fatalf("activation patch must test the inspected HCO UID first: %#v", plan.Patch)
	}
	// The fixture HCO has no annotations object, so the patch creates it, but
	// only while it is still absent.
	if plan.Patch[1].Op != "test" || plan.Patch[1].Path != "/metadata/annotations" || plan.Patch[1].Value != nil {
		t.Fatalf("whole-map write must be guarded by an absence precondition: %#v", plan.Patch)
	}
	if plan.Patch[2].Op != "add" || plan.Patch[2].Path != "/metadata/annotations" {
		t.Fatalf("unexpected activation patch for annotation-free HCO: %#v", plan.Patch)
	}
	annotations, ok := plan.Patch[2].Value.(map[string]any)
	if !ok || annotations["platform.kubevirt.io/enable-example"] != "true" {
		t.Fatalf("unexpected activation patch for annotation-free HCO: %#v", plan.Patch)
	}

	hco.SetAnnotations(map[string]string{"existing": "keep"})
	enablementResult = enablement(assets.FeatureStatus{Enablement: []assets.FeatureEnablementControl{{ID: "example", Label: "Enable example", Annotation: "platform.kubevirt.io/enable-example", Value: "true"}}}, hco, nil)
	plan = enablementResult.Controls[0].Action
	if plan.Patch[1].Op != "add" || plan.Patch[1].Path != "/metadata/annotations/platform.kubevirt.io~1enable-example" || plan.Patch[1].Value != "true" {
		t.Fatalf("unexpected activation patch for annotated HCO: %#v", plan.Patch)
	}
}

func TestEnablementActionPatchAppliesToInspectedHCO(t *testing.T) {
	for _, annotated := range []bool{false, true} {
		hco := &unstructured.Unstructured{}
		hco.SetAPIVersion("hco.kubevirt.io/v1beta1")
		hco.SetKind("HyperConverged")
		hco.SetNamespace("openshift-cnv")
		hco.SetName("kubevirt-hyperconverged")
		hco.SetUID("uid-1234")
		if annotated {
			hco.SetAnnotations(map[string]string{"existing": "keep"})
		}
		enablementResult := enablement(assets.FeatureStatus{Enablement: []assets.FeatureEnablementControl{{ID: "example", Label: "Enable example", Annotation: "platform.kubevirt.io/enable-example", Value: "true"}}}, hco, nil)
		plan := enablementResult.Controls[0].Action
		patchBytes, err := json.Marshal(plan.Patch)
		if err != nil {
			t.Fatal(err)
		}
		patch, err := jsonpatch.DecodePatch(patchBytes)
		if err != nil {
			t.Fatal(err)
		}
		objectBytes, err := json.Marshal(hco.Object)
		if err != nil {
			t.Fatal(err)
		}
		patched, err := patch.Apply(objectBytes)
		if err != nil {
			t.Fatalf("applying generated patch (annotated=%v): %v", annotated, err)
		}
		var result map[string]any
		if err := json.Unmarshal(patched, &result); err != nil {
			t.Fatal(err)
		}
		got := result["metadata"].(map[string]any)["annotations"].(map[string]any)
		if got["platform.kubevirt.io/enable-example"] != "true" {
			t.Fatalf("enablement annotation not set (annotated=%v): %#v", annotated, got)
		}
		if annotated && got["existing"] != "keep" {
			t.Fatalf("existing annotation lost (annotated=%v): %#v", annotated, got)
		}

		// A replaced HCO must reject the action.
		hco.SetUID("uid-replaced")
		objectBytes, err = json.Marshal(hco.Object)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := patch.Apply(objectBytes); err == nil {
			t.Fatalf("patch applied to a replaced HCO (annotated=%v)", annotated)
		}
	}
}

// TestEnablementActionDoesNotClobberConcurrentlyCreatedAnnotations covers the
// window between rendering the snapshot and submitting the action. The
// whole-map write is only correct while annotations are absent, so a writer
// that creates them first must make the patch fail rather than lose its keys.
func TestEnablementActionDoesNotClobberConcurrentlyCreatedAnnotations(t *testing.T) {
	hco := &unstructured.Unstructured{}
	hco.SetAPIVersion("hco.kubevirt.io/v1beta1")
	hco.SetKind("HyperConverged")
	hco.SetNamespace("openshift-cnv")
	hco.SetName("kubevirt-hyperconverged")
	hco.SetUID("uid-1234")
	enablementResult := enablement(assets.FeatureStatus{Enablement: []assets.FeatureEnablementControl{{ID: "example", Label: "Enable example", Annotation: "platform.kubevirt.io/enable-example", Value: "true"}}}, hco, nil)

	patchBytes, err := json.Marshal(enablementResult.Controls[0].Action.Patch)
	if err != nil {
		t.Fatal(err)
	}
	patch, err := jsonpatch.DecodePatch(patchBytes)
	if err != nil {
		t.Fatal(err)
	}

	// Another writer annotates the same HCO after the snapshot was rendered.
	hco.SetAnnotations(map[string]string{"other-writer": "keep"})
	objectBytes, err := json.Marshal(hco.Object)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := patch.Apply(objectBytes); err == nil {
		t.Fatal("stale whole-map write applied over concurrently created annotations")
	}
}

func TestEnablementSupportsIndependentControls(t *testing.T) {
	hco := &unstructured.Unstructured{}
	hco.SetName("kubevirt-hyperconverged")
	enablement := enablement(assets.FeatureStatus{Enablement: []assets.FeatureEnablementControl{
		{ID: "core", Label: "Enable core", Annotation: "platform.kubevirt.io/enable-core", Value: "true"},
		{ID: "optional", Label: "Enable optional", Annotation: "platform.kubevirt.io/enable-optional", Value: "true"},
	}}, hco, nil)
	if len(enablement.Controls) != 2 || enablement.Controls[0].Action == nil || enablement.Controls[1].Action == nil {
		t.Fatalf("independent controls must retain individual actions: %#v", enablement)
	}
}

func TestEnablementPublishesPrerequisitesAndConfiguredControls(t *testing.T) {
	hco := &unstructured.Unstructured{}
	hco.SetAnnotations(map[string]string{"platform.kubevirt.io/enable-cpu-manager-perf-tunings": "true"})
	feature := assets.FeatureStatus{
		Enablement:    []assets.FeatureEnablementControl{{ID: "cpu-manager-tunings", Label: "Enable CPU Manager performance tunings", Annotation: "platform.kubevirt.io/enable-cpu-manager-perf-tunings", Value: "true"}},
		Prerequisites: []assets.FeaturePrerequisiteMetadata{{Type: "kubevirtFeatureGate", Name: "CPUManager", Reason: "CPU Manager must be enabled in KubeVirt first"}},
	}
	got := enablement(feature, hco, nil)
	if got.State != "configured" || !got.Controls[0].Configured || len(got.Prerequisites) != 1 || got.Prerequisites[0].Satisfied {
		t.Fatalf("unexpected CPU Manager enablement: %#v", got)
	}
}

func TestConfiguredControlSelectsOnlyItsAssetsForAvailability(t *testing.T) {
	store := NewStore()
	hco := &unstructured.Unstructured{}
	hco.SetAnnotations(map[string]string{"platform.kubevirt.io/enable-logging": "true"})
	catalog := &assets.FeatureCatalog{Features: []assets.FeatureStatus{{
		ID: "logging", Name: "Logging", Assets: []string{"core", "audit"},
		Enablement: []assets.FeatureEnablementControl{
			{ID: "core", Label: "Enable logging", Annotation: "platform.kubevirt.io/enable-logging", Value: "true", Assets: []string{"core"}},
			{ID: "audit", Label: "Collect audit logs", Annotation: "platform.kubevirt.io/enable-audit-logging", Value: "true", Assets: []string{"audit"}},
		},
	}}}
	core := &unstructured.Unstructured{}
	core.SetKind("ConfigMap")
	core.SetName("core")
	store.ObserveAsset("core", core, "synced", "")
	store.SetFeatures(catalog, map[string]bool{"Logging": true}, hco, nil)
	feature := store.Snapshot().Features[0]
	if feature.Enablement.State != "partiallyConfigured" || feature.Availability != "healthy" || len(feature.Evidence) != 1 || feature.Evidence[0].AssetID != "core" {
		t.Fatalf("core logging must not be held pending by an unselected audit control: %#v", feature)
	}
}

// TestSubOptionWithoutItsPrerequisiteIsNotReportedHealthy mirrors the logging
// catalog: audit collection runs through the ClusterLogForwarder that the core
// control creates. Enabling audit alone assesses only the audit-exclusive
// binding, which syncs, so without the prerequisite the feature would report
// healthy while collecting nothing.
func TestSubOptionWithoutItsPrerequisiteIsNotReportedHealthy(t *testing.T) {
	catalog := &assets.FeatureCatalog{Features: []assets.FeatureStatus{{
		ID: "logging", Name: "Logging", Assets: []string{"core", "audit-binding", "audit-dashboard"},
		Enablement: []assets.FeatureEnablementControl{
			{ID: "core", Label: "Enable logging", Annotation: "platform.kubevirt.io/enable-logging", Value: "true",
				Assets: []string{"core", "audit-dashboard"}},
			{ID: "audit", Label: "Collect audit logs", Annotation: "platform.kubevirt.io/enable-audit-logging", Value: "true",
				Assets: []string{"audit-binding", "audit-dashboard"}, RequiresEnablement: []string{"core"}},
		},
	}}}

	snapshot := func(t *testing.T, annotations map[string]string, synced ...string) Feature {
		t.Helper()
		store := NewStore()
		for _, id := range synced {
			object := &unstructured.Unstructured{}
			object.SetKind("ConfigMap")
			object.SetName(id)
			store.ObserveAsset(id, object, "synced", "")
		}
		hco := &unstructured.Unstructured{}
		hco.SetAnnotations(annotations)
		store.SetFeatures(catalog, map[string]bool{"Logging": true}, hco, nil)
		return store.Snapshot().Features[0]
	}

	audit := snapshot(t, map[string]string{"platform.kubevirt.io/enable-audit-logging": "true"}, "audit-binding")
	if audit.Availability != "partial" || audit.Reason != "prerequisiteNotConfigured" {
		t.Fatalf("audit without its prerequisite = %q/%q, want partial/prerequisiteNotConfigured", audit.Availability, audit.Reason)
	}

	// The prerequisite only constrains the control that declares it: the core
	// control stands alone, and its dual-gated dashboard stays unassessed.
	core := snapshot(t, map[string]string{"platform.kubevirt.io/enable-logging": "true"}, "core")
	if core.Availability != "healthy" || core.Reason != "" {
		t.Fatalf("core alone = %q/%q, want healthy", core.Availability, core.Reason)
	}

	both := snapshot(t, map[string]string{
		"platform.kubevirt.io/enable-logging":       "true",
		"platform.kubevirt.io/enable-audit-logging": "true",
	}, "core", "audit-binding", "audit-dashboard")
	if both.Availability != "healthy" || both.Reason != "" {
		t.Fatalf("fully configured = %q/%q, want healthy", both.Availability, both.Reason)
	}
}

// TestEnablementControlPublishesItsPrerequisites keeps the dependency visible
// to a consumer, so it can offer the prerequisite alongside the sub-option
// instead of only reporting the feature as partial afterwards.
func TestEnablementControlPublishesItsPrerequisites(t *testing.T) {
	feature := assets.FeatureStatus{
		Assets: []string{"core", "audit"},
		Enablement: []assets.FeatureEnablementControl{
			{ID: "core", Label: "Enable logging", Annotation: "platform.kubevirt.io/enable-logging", Value: "true", Assets: []string{"core"}},
			{ID: "audit", Label: "Collect audit logs", Annotation: "platform.kubevirt.io/enable-audit-logging", Value: "true",
				Assets: []string{"audit"}, RequiresEnablement: []string{"core"}},
		},
	}
	got := enablement(feature, nil, nil)
	if len(got.Controls) != 2 || len(got.Controls[0].RequiresEnablement) != 0 ||
		len(got.Controls[1].RequiresEnablement) != 1 || got.Controls[1].RequiresEnablement[0] != "core" {
		t.Fatalf("published controls = %#v, want audit requiring core", got.Controls)
	}
}

func TestRolloutReportsPartialNDPProtection(t *testing.T) {
	got := rollout(assets.FeatureStatus{Rollout: &assets.FeatureRollout{ExpectedDisruption: "nodeRebootPossible", Coverage: "partial", PolicyAssetIDs: []string{"thp-tuning-node-disruption-policy"}}})
	if !got.ContainsMachineConfig || got.ExpectedDisruption != "nodeRebootPossible" || got.RebootAvoidance.Coverage != "partial" {
		t.Fatalf("unexpected rollout: %#v", got)
	}
}

func TestRolloutMarksProtectionUnavailableWhenPolicyIsNotSynced(t *testing.T) {
	store := NewStore()
	store.features = []Feature{{
		Assets: []string{"machine-config"}, enabled: true,
		Rollout: &Rollout{ContainsMachineConfig: true, ExpectedDisruption: "serviceRestart", RebootAvoidance: &RebootAvoidance{Coverage: "full", PolicyAssetIDs: []string{"policy"}}},
	}}
	feature := store.Snapshot().Features[0]
	if feature.Rollout.RebootAvoidance.Coverage != "unavailable" {
		t.Fatalf("missing NDP policy must not be advertised as reboot protection: %#v", feature.Rollout)
	}
}

func TestStoreKeepsDistinctAssetsForSharedObject(t *testing.T) {
	store := NewStore()
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion("operator.openshift.io/v1")
	obj.SetKind("MachineConfiguration")
	obj.SetName("cluster")
	store.ObserveAsset("cpu-policy", obj, "synced", "")
	store.ObserveAsset("ksm-policy", obj, "synced", "")
	if got := store.Snapshot().Assets; len(got) != 2 || got[0].ID == got[1].ID {
		t.Fatalf("shared object observations were collapsed: %#v", got)
	}
}

func TestFeatureEvidenceIsNeverNull(t *testing.T) {
	store := NewStore()
	store.features = []Feature{{Name: "Disabled", enabled: false}}
	payload, err := json.Marshal(store.Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Features []struct {
			Evidence []FeatureEvidence `json:"evidence"`
		} `json:"features"`
	}
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Features) != 1 || decoded.Features[0].Evidence == nil {
		t.Fatalf("disabled feature has null evidence: %s", payload)
	}
}

func TestMarkFailedRefreshesLivenessTimestamp(t *testing.T) {
	store := NewStore()
	old := time.Now().UTC().Add(-time.Hour)
	store.lastFailedReconcile = &old
	store.state = "error"
	store.MarkFailed()
	response := store.Snapshot()
	if response.LastFailedReconcile == nil || !response.LastFailedReconcile.After(old) || response.ObservedAt == nil || !response.ObservedAt.After(old) {
		t.Fatalf("failed reconciliation did not refresh liveness: %#v", response)
	}
}

func TestAssetObservationReplacesUnavailablePlaceholder(t *testing.T) {
	store := NewStore()
	store.MarkAssetUnavailable("example", "missingCRD")
	object := &unstructured.Unstructured{}
	object.SetAPIVersion("v1")
	object.SetKind("ConfigMap")
	object.SetName("example")
	store.ObserveAsset("example", object, "synced", "")
	assets := store.Snapshot().Assets
	if len(assets) != 1 || assets[0].State != "synced" {
		t.Fatalf("unavailable placeholder was not replaced: %#v", assets)
	}
}

func TestSetDesiredDoesNotCrossStampDifferentAPIVersions(t *testing.T) {
	store := NewStore()
	old := &unstructured.Unstructured{}
	old.SetAPIVersion("old.example.io/v1")
	old.SetKind("Example")
	old.SetNamespace("openshift-cnv")
	old.SetName("shared")
	store.ObserveAsset("old", old, "synced", "")
	current := old.DeepCopy()
	current.SetAPIVersion("new.example.io/v1")
	store.SetDesired("current", current)
	if got := store.Snapshot().Assets; len(got) != 1 || got[0].ID != "old" {
		t.Fatalf("asset identity crossed API versions: %#v", got)
	}
}

func TestAssetReasonCodesIncludeEveryDeclaredReasonConstant(t *testing.T) {
	file, err := parseStatusSource()
	if err != nil {
		t.Fatalf("parse status source: %v", err)
	}

	declared := declaredAssetReasonConstants(file)
	listed, err := listedAssetReasonConstants(file)
	if err != nil {
		t.Fatal(err)
	}
	if len(declared) == 0 {
		t.Fatal("no AssetReason constants found")
	}
	if !reflect.DeepEqual(declared, listed) {
		t.Fatalf("AssetReasonCodes drift: declared=%v listed=%v", declared, listed)
	}
}

func parseStatusSource() (*ast.File, error) {
	return parser.ParseFile(token.NewFileSet(), "store.go", nil, 0)
}

func declaredAssetReasonConstants(file *ast.File) map[string]bool {
	declared := map[string]bool{}
	for _, declaration := range file.Decls {
		general, ok := declaration.(*ast.GenDecl)
		if !ok || general.Tok != token.CONST {
			continue
		}
		for _, spec := range general.Specs {
			valueSpec, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for _, name := range valueSpec.Names {
				if strings.HasPrefix(name.Name, "AssetReason") {
					declared[name.Name] = true
				}
			}
		}
	}
	return declared
}

func listedAssetReasonConstants(file *ast.File) (map[string]bool, error) {
	for _, declaration := range file.Decls {
		general, ok := declaration.(*ast.GenDecl)
		if !ok || general.Tok != token.VAR {
			continue
		}
		for _, spec := range general.Specs {
			valueSpec, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			if len(valueSpec.Names) != 1 || valueSpec.Names[0].Name != "AssetReasonCodes" || len(valueSpec.Values) != 1 {
				continue
			}
			literal, ok := valueSpec.Values[0].(*ast.CompositeLit)
			if !ok {
				return nil, fmt.Errorf("AssetReasonCodes must be a literal list of named constants")
			}
			listed := map[string]bool{}
			for _, element := range literal.Elts {
				identifier, ok := element.(*ast.Ident)
				if !ok {
					return nil, fmt.Errorf("AssetReasonCodes entry %T is not a named constant", element)
				}
				listed[identifier.Name] = true
			}
			return listed, nil
		}
	}
	return nil, fmt.Errorf("AssetReasonCodes declaration not found")
}

func TestSetUnavailableClearsInspectionContent(t *testing.T) {
	store := NewStore()
	object := &unstructured.Unstructured{}
	object.SetKind("ConfigMap")
	object.SetName("example")
	store.SetGolden("example-asset", object)
	store.SetDesired("example-asset", object)
	store.ObserveAsset("example-asset", object, "synced", "")
	store.SetUnavailable("disabled", "autopilotOptOut")

	snapshot := store.Snapshot()
	if snapshot.State != "disabled" || snapshot.Reason != "autopilotOptOut" || snapshot.Ready || len(snapshot.Assets) != 0 {
		t.Fatalf("unexpected unavailable snapshot: %#v", snapshot)
	}
	if len(store.golden) != 0 || len(store.desired) != 0 {
		t.Fatalf("rendered content was not cleared: golden=%v desired=%v", store.golden, store.desired)
	}
}

func TestMarkAssetUnavailableClearsRenderedData(t *testing.T) {
	store := NewStore()
	object := &unstructured.Unstructured{}
	object.SetKind("ConfigMap")
	object.SetName("example")
	store.SetGolden("example-asset", object)
	store.SetDesired("example-asset", object)
	store.ObserveAsset("example-asset", object, "synced", "")
	store.MarkAssetUnavailable("example-asset", "missingCRD")
	asset := store.Snapshot().Assets[0]
	if asset.State != "excluded" || asset.Reason != "missingCRD" || asset.GoldenKey != "" {
		t.Fatalf("unexpected unavailable asset: %#v", asset)
	}
}

func TestSetFeaturesPrunesAssetsNoLongerInCatalog(t *testing.T) {
	store := NewStore()
	object := &unstructured.Unstructured{}
	object.SetKind("ConfigMap")
	object.SetName("removed")
	store.SetGolden("removed-asset", object)
	store.SetDesired("removed-asset", object)
	store.ObserveAsset("removed-asset", object, "synced", "")
	catalog := &assets.FeatureCatalog{Features: []assets.FeatureStatus{{Name: "Current", Assets: []string{"current-asset"}}}}
	store.SetFeatures(catalog, nil, nil, nil)
	if got := store.Snapshot().Assets; len(got) != 0 {
		t.Fatalf("removed catalog asset remains observed: %#v", got)
	}
	if _, ok := store.golden["removed-asset"]; ok {
		t.Fatal("removed catalog asset remains golden")
	}
}

func TestFeatureAvailabilityUsesAssetEvidence(t *testing.T) {
	store := NewStore()
	store.features = []Feature{
		{Assets: []string{"healthy"}, enabled: true},
		{Assets: []string{"excluded"}, enabled: true},
		{Assets: []string{"staged"}, enabled: true},
		{Assets: []string{"failed"}, enabled: true},
		{Assets: []string{"unmanaged"}, enabled: true},
	}
	for id, state := range map[string]string{"healthy": "synced", "excluded": "excluded", "staged": "staged", "failed": "applyFailed", "unmanaged": "unmanaged"} {
		obj := &unstructured.Unstructured{}
		obj.SetKind("ConfigMap")
		obj.SetName(id)
		store.ObserveAsset(id, obj, state, "testReason")
	}
	got := store.Snapshot().Features
	want := []string{"healthy", "blocked", "pending", "degraded", "unmanaged"}
	for i, availability := range want {
		if got[i].Availability != availability || len(got[i].Evidence) != 1 || got[i].Evidence[0].AssetID == "" {
			t.Fatalf("feature %d = %#v, want availability %q with evidence", i, got[i], availability)
		}
	}
}

func TestFeatureAvailabilityReturnsAllEvidenceWhenDegraded(t *testing.T) {
	store := NewStore()
	store.features = []Feature{{Assets: []string{"failed", "synced", "staged"}, enabled: true}}
	for id, state := range map[string]string{"failed": "applyFailed", "synced": "synced", "staged": "staged"} {
		obj := &unstructured.Unstructured{}
		obj.SetKind("ConfigMap")
		obj.SetName(id)
		store.ObserveAsset(id, obj, state, "test")
	}
	feature := store.Snapshot().Features[0]
	if feature.Availability != "degraded" || len(feature.Evidence) != 3 {
		t.Fatalf("unexpected degraded feature evidence: %#v", feature)
	}
}

func TestFeatureAvailabilityIsPartialWhenSyncedAssetsCoexistWithExcludedAssets(t *testing.T) {
	store := NewStore()
	store.features = []Feature{{Assets: []string{"synced", "excluded"}, enabled: true}}
	for id, state := range map[string]string{"synced": "synced", "excluded": "excluded"} {
		obj := &unstructured.Unstructured{}
		obj.SetKind("ConfigMap")
		obj.SetName(id)
		store.ObserveAsset(id, obj, state, "missingCRD")
	}
	feature := store.Snapshot().Features[0]
	if feature.Availability != "partial" || feature.Reason != "someAssetsExcluded" || len(feature.Evidence) != 2 {
		t.Fatalf("mixed feature incorrectly reported as healthy: %#v", feature)
	}
}

func TestStoreReturnsAssetsInStableOrder(t *testing.T) {
	store := NewStore()
	for _, name := range []string{"z", "a"} {
		obj := &unstructured.Unstructured{}
		obj.SetKind("ConfigMap")
		obj.SetName(name)
		store.ObserveAsset("", obj, "synced", "")
	}
	assets := store.Snapshot().Assets
	if assets[0].Name != "a" || assets[1].Name != "z" {
		t.Fatalf("assets were not sorted: %#v", assets)
	}
}

func TestStoreOrdersSharedObjectsByAssetID(t *testing.T) {
	store := NewStore()
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion("operator.openshift.io/v1")
	obj.SetKind("MachineConfiguration")
	obj.SetName("cluster")
	store.ObserveAsset("z-policy", obj, "synced", "")
	store.ObserveAsset("a-policy", obj, "synced", "")
	assets := store.Snapshot().Assets
	if len(assets) != 2 || assets[0].ID != "a-policy" || assets[1].ID != "z-policy" {
		t.Fatalf("shared-object assets were not deterministically ordered: %#v", assets)
	}
}

func TestSnapshotMarksFailedReconciliationAsStale(t *testing.T) {
	store := NewStore()
	store.MarkReconciled()
	// Staleness is an ordering question, so the success must be observably
	// older than the failure. Consecutive time.Now() reads can return the same
	// instant where the clock is coarse, as on darwin, which would make the
	// strict After comparison report a fresh snapshot.
	past := time.Now().UTC().Add(-time.Minute)
	store.lastSuccessfulReconcile = &past
	store.MarkFailed()
	response := store.Snapshot()
	if response.Ready || response.State != "error" || !response.Stale || response.ObservedAt == nil || response.LastFailedReconcile == nil {
		t.Fatalf("unexpected stale snapshot: %#v", response)
	}
}

func TestMarkAssetUnavailableKeepsTransitionTimeForUnchangedExclusion(t *testing.T) {
	store := NewStore()
	object := &unstructured.Unstructured{}
	object.SetKind("ConfigMap")
	object.SetName("example")
	store.ObserveAsset("example-asset", object, "synced", "")
	store.MarkAssetUnavailable("example-asset", "missingCRD")
	// Backdate the recorded transition so a later restamp is observable: where
	// the clock is coarse, as on darwin, consecutive time.Now() reads can
	// return the same instant and a genuine restamp would be indistinguishable
	// from a retained timestamp.
	past := time.Now().UTC().Add(-time.Minute)
	entry := store.assets["asset/example-asset"]
	entry.LastTransitionTime = past
	store.assets["asset/example-asset"] = entry
	first := store.Snapshot().Assets[0]

	store.MarkAssetUnavailable("example-asset", "missingCRD")
	if again := store.Snapshot().Assets[0]; !again.LastTransitionTime.Equal(first.LastTransitionTime) {
		t.Fatalf("unchanged exclusion restamped the transition time: %s -> %s", first.LastTransitionTime, again.LastTransitionTime)
	}

	store.MarkAssetUnavailable("example-asset", "conditionNotMet")
	if changed := store.Snapshot().Assets[0]; !changed.LastTransitionTime.After(first.LastTransitionTime) {
		t.Fatalf("a changed exclusion reason must be a transition: %s", changed.LastTransitionTime)
	}
}

func TestMarkAssetUnavailableRecordsOptOutAsUnmanaged(t *testing.T) {
	store := NewStore()
	object := &unstructured.Unstructured{}
	object.SetKind("ConfigMap")
	object.SetName("example")
	store.ObserveAsset("example-asset", object, "synced", "")

	// A render failure on an opted-out resource reports the same state the
	// successful opt-out path records, so the feature rolls up as unmanaged
	// rather than blocked.
	store.MarkAssetUnavailable("example-asset", AssetReasonUserOptOut)
	if got := store.Snapshot().Assets[0]; got.State != "unmanaged" || got.Reason != AssetReasonUserOptOut {
		t.Fatalf("opt-out recorded as %q/%q, want unmanaged/%s", got.State, got.Reason, AssetReasonUserOptOut)
	}

	store.MarkAssetUnavailable("example-asset", AssetReasonMissingCRD)
	if got := store.Snapshot().Assets[0]; got.State != "excluded" {
		t.Fatalf("missing CRD recorded as %q, want excluded", got.State)
	}
}

func TestSetFeaturesRetainsAssetsExcludedFromFeatureTracking(t *testing.T) {
	store := NewStore()
	object := &unstructured.Unstructured{}
	object.SetKind("HyperConverged")
	object.SetName("kubevirt-hyperconverged")
	store.SetGolden("hco-golden-config", object)
	store.SetDesired("hco-golden-config", object)
	store.ObserveAsset("hco-golden-config", object, "synced", "")

	// The asset is in the catalog but deliberately not part of any feature.
	store.SetFeatures(&assets.FeatureCatalog{
		Features:  []assets.FeatureStatus{{ID: "other", Name: "other", Assets: []string{"other-asset"}}},
		AllAssets: []string{"hco-golden-config", "other-asset"},
	}, nil, nil, nil)

	snapshot := store.Snapshot()
	if len(snapshot.Assets) != 1 || snapshot.Assets[0].ID != "hco-golden-config" {
		t.Fatalf("feature refresh dropped a catalog asset: %#v", snapshot.Assets)
	}
	if _, ok := store.golden["hco-golden-config"]; !ok {
		t.Fatal("feature refresh dropped the golden object of a catalog asset")
	}
	if _, ok := store.desired["hco-golden-config"]; !ok {
		t.Fatal("feature refresh dropped the desired object of a catalog asset")
	}
}

// TestDualGatedAssetIsNotAssessedUntilEveryGateIsConfigured mirrors the logging
// catalog: the audit dashboard is gated on both enable-logging and
// enable-audit-logging, so it is listed under both controls. Enabling logging
// alone must not pull it into the rollup, or an otherwise healthy feature
// reports as partial because a deliberately inactive asset is excluded.
func TestDualGatedAssetIsNotAssessedUntilEveryGateIsConfigured(t *testing.T) {
	feature := assets.FeatureStatus{
		Assets: []string{"collector", "audit-dashboard"},
		Enablement: []assets.FeatureEnablementControl{
			{ID: "logging", Label: "Enable logging", Annotation: "platform.kubevirt.io/enable-logging", Value: "true",
				Assets: []string{"collector", "audit-dashboard"}},
			{ID: "audit-logging", Label: "Collect audit logs", Annotation: "platform.kubevirt.io/enable-audit-logging", Value: "true",
				Assets: []string{"audit-dashboard"}},
		},
	}
	hco := &unstructured.Unstructured{}
	hco.SetName("kubevirt-hyperconverged")

	hco.SetAnnotations(map[string]string{"platform.kubevirt.io/enable-logging": "true"})
	got := configuredControlAssets(feature, enablement(feature, hco, nil))
	if len(got) != 1 || got[0] != "collector" {
		t.Fatalf("logging-only assessed assets = %#v, want [collector]", got)
	}

	hco.SetAnnotations(map[string]string{
		"platform.kubevirt.io/enable-logging":       "true",
		"platform.kubevirt.io/enable-audit-logging": "true",
	})
	got = configuredControlAssets(feature, enablement(feature, hco, nil))
	if len(got) != 2 {
		t.Fatalf("fully configured assessed assets = %#v, want both", got)
	}
}

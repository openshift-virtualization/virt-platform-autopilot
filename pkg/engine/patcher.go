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
	"encoding/json"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/kubevirt/virt-platform-autopilot/pkg/assets"
	pkgcontext "github.com/kubevirt/virt-platform-autopilot/pkg/context"
	"github.com/kubevirt/virt-platform-autopilot/pkg/observability"
	"github.com/kubevirt/virt-platform-autopilot/pkg/overrides"
	"github.com/kubevirt/virt-platform-autopilot/pkg/status"
	"github.com/kubevirt/virt-platform-autopilot/pkg/throttling"
	"github.com/kubevirt/virt-platform-autopilot/pkg/util"
)

// driftChecker abstracts drift detection to allow injection in tests.
type driftChecker interface {
	DetectDrift(ctx context.Context, desired, live *unstructured.Unstructured) (bool, error)
}

// Patcher implements the Patched Baseline algorithm
type Patcher struct {
	renderer          *Renderer
	applier           *Applier
	driftDetector     driftChecker
	throttle          *throttling.TokenBucket
	thrashingDetector *throttling.ThrashingDetector
	client            client.Client
	eventRecorder     *util.EventRecorder
	staging           machineConfigStagingStore
}

// NewPatcher creates a new patcher
// The apiReader enables object adoption (detecting and labeling unlabeled objects)
// For tests with fake clients, pass nil for apiReader
func NewPatcher(c client.Client, apiReader client.Reader, loader *assets.Loader) *Patcher {
	renderer := NewRenderer(loader)
	renderer.SetClient(c) // Enable CRD introspection and object queries in templates

	return &Patcher{
		renderer:          renderer,
		applier:           NewApplier(c, apiReader),
		driftDetector:     NewDriftDetector(c),
		throttle:          throttling.NewTokenBucket(),
		thrashingDetector: throttling.NewThrashingDetector(),
		client:            c,
	}
}

// SetEventRecorder sets the event recorder for this patcher
func (p *Patcher) SetEventRecorder(recorder *util.EventRecorder) {
	p.eventRecorder = recorder
}

// CleanupExcludedAsset deletes per-asset Prometheus metrics for an asset that is no
// longer in the active set (allowlist narrowed, CRD removed, condition no longer met).
// It recovers the resource's identity with a configuration-tolerant render, so cleanup
// still works when cluster configuration is missing, then calls DeleteAssetMetrics.
// Silently returns if the identity cannot be resolved — the metric series either
// never existed or the template cannot resolve, both are safe to ignore.
func (p *Patcher) CleanupExcludedAsset(assetMeta *assets.AssetMetadata, renderCtx *pkgcontext.RenderContext, reason string) {
	observability.SetRenderFailure(assetMeta.Name, "", "")
	identity := p.renderer.RenderAssetIdentity(assetMeta, renderCtx)
	if identity == nil {
		status.DefaultStore.MarkAssetUnavailable(assetMeta.Name, reason)
		return
	}
	if desired, err := p.renderer.RenderAsset(assetMeta, renderCtx); err == nil && desired != nil {
		if !assetMeta.OmitFromGolden {
			status.DefaultStore.SetGolden(assetMeta.Name, desired)
		}
		status.DefaultStore.ClearDesired(assetMeta.Name)
		status.DefaultStore.ObserveAsset(assetMeta.Name, desired, "excluded", reason)
	} else {
		status.DefaultStore.MarkAssetUnavailable(assetMeta.Name, reason)
	}
	observability.DeleteAssetMetrics(identity.GetKind(), identity.GetName(), identity.GetNamespace())
	if _, err := p.clearMachineConfigStaging(context.Background(), identity, renderCtx); err != nil {
		log.Log.V(1).Info("Failed to clear staged MachineConfig update for excluded asset", "name", identity.GetName(), "error", err)
	}
}

// isRootExcluded reports whether the resource identified by kind, namespace,
// and name is excluded from management via the disabled-resources annotation
// on the HCO CR. An invalid annotation is logged and ignored.
func (p *Patcher) isRootExcluded(ctx context.Context, renderCtx *pkgcontext.RenderContext, kind, namespace, name string) bool {
	logger := log.FromContext(ctx)
	if renderCtx.HCO == nil {
		return false
	}
	disabled := renderCtx.HCO.GetAnnotations()[DisabledResourcesAnnotation]
	if disabled == "" {
		return false
	}
	rules, err := ParseDisabledResources(disabled)
	if err != nil {
		logger.Error(err, "Invalid disabled-resources annotation, ignoring",
			"annotation", disabled,
		)
		return false
	}
	return IsResourceExcluded(kind, namespace, name, rules)
}

// getLiveObject returns the live object identified by gvk and key. The cached
// Get is tried first; an unlabeled object the cache may filter out is adopted
// through a direct API read. It returns nil when the object does not exist.
func (p *Patcher) getLiveObject(ctx context.Context, gvk schema.GroupVersionKind, key client.ObjectKey) (*unstructured.Unstructured, error) {
	logger := log.FromContext(ctx)
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(gvk)
	if err := p.applier.Get(ctx, key, live); err == nil {
		return live, nil
	} else if !errors.IsNotFound(err) {
		return nil, fmt.Errorf("failed to get live object: %w", err)
	}
	// Object not found in cache - might be unlabeled and filtered out.
	// Try a direct API call to check if it exists but lacks the managed-by
	// label so it can be adopted.
	direct := &unstructured.Unstructured{}
	direct.SetGroupVersionKind(gvk)
	if err := p.applier.GetDirect(ctx, key, direct); err == nil {
		logger.V(1).Info("Adopting unlabeled object",
			"kind", gvk.Kind,
			"namespace", key.Namespace,
			"name", key.Name,
		)
		return direct, nil
	} else if !errors.IsNotFound(err) {
		return nil, fmt.Errorf("failed to get live object: %w", err)
	}
	return nil, nil
}

// isRenderOptedOut reports whether an asset whose rendering failed is opted
// out of management: root-excluded via the disabled-resources annotation, or
// unmanaged (mode: unmanaged) on the live object. The target identity is
// recovered with a configuration-tolerant render; when even that cannot
// resolve an object, the asset is treated as managed so the failure stays
// visible.
// It returns the matching asset reason so the inspection store can record why
// the asset is not managed instead of retaining its last observation.
func (p *Patcher) isRenderOptedOut(ctx context.Context, assetMeta *assets.AssetMetadata, renderCtx *pkgcontext.RenderContext) (bool, string) {
	identity := p.renderer.RenderAssetIdentity(assetMeta, renderCtx)
	if identity == nil {
		return false, ""
	}
	if p.isRootExcluded(ctx, renderCtx, identity.GetKind(), identity.GetNamespace(), identity.GetName()) {
		return true, status.AssetReasonRootExclusion
	}
	live, err := p.getLiveObject(ctx, identity.GroupVersionKind(), client.ObjectKey{
		Namespace: identity.GetNamespace(),
		Name:      identity.GetName(),
	})
	if err != nil || live == nil {
		// Lookup errors are inconclusive: treat the asset as managed so the
		// failure stays visible.
		return false, ""
	}
	if overrides.IsUnmanaged(live) {
		return true, status.AssetReasonUserOptOut
	}
	return false, ""
}

// ReconcileAsset performs the full Patched Baseline algorithm for an asset
// Returns true if the asset was applied, false if skipped/unchanged
//
//nolint:gocognit // This function implements the 7-step Patched Baseline Algorithm which is inherently complex
func (p *Patcher) ReconcileAsset(ctx context.Context, assetMeta *assets.AssetMetadata, renderCtx *pkgcontext.RenderContext) (bool, error) {
	logger := log.FromContext(ctx)

	logger.V(1).Info("Reconciling asset",
		"name", assetMeta.Name,
		"path", assetMeta.Path,
		"component", assetMeta.Component,
	)

	// Step 1: Render asset template → Opinionated State
	desired, err := p.renderer.RenderAsset(assetMeta, renderCtx)
	if err != nil {
		// The render failed, but the asset may be opted out of management:
		// a root-excluded or unmanaged resource is not our failure to report,
		// and recording it would keep the alert firing for a resource the
		// operator is not supposed to manage.
		if optedOut, reason := p.isRenderOptedOut(ctx, assetMeta, renderCtx); optedOut {
			observability.SetRenderFailure(assetMeta.Name, "", "")
			logger.V(1).Info("Asset render failed but resource is opted out of management, skipping",
				"name", assetMeta.Name,
				"error", err,
			)
			// This round succeeds, so nothing else will correct a stale
			// observation: record the opt-out rather than leaving the asset
			// reported as synced.
			status.DefaultStore.MarkAssetUnavailable(assetMeta.Name, reason)
			return false, nil
		}
		reason, code := renderFailureLabels(err)
		observability.SetRenderFailure(assetMeta.Name, reason, code)
		if p.eventRecorder != nil && renderCtx.HCO != nil {
			p.eventRecorder.RenderFailed(renderCtx.HCO, assetMeta.Name, err.Error())
		}
		return false, fmt.Errorf("failed to render asset %s: %w", assetMeta.Name, err)
	}
	observability.SetRenderFailure(assetMeta.Name, "", "")

	// Handle conditional assets that don't apply (template rendered empty)
	if desired == nil {
		logger.V(1).Info("Asset not applicable (conditions not met)",
			"name", assetMeta.Name,
		)
		status.DefaultStore.MarkAssetUnavailable(assetMeta.Name, status.AssetReasonNotRenderable)
		return false, nil
	}
	if !assetMeta.OmitFromGolden {
		status.DefaultStore.SetGolden(assetMeta.Name, desired)
	}

	// Root Exclusion: Check if this resource is explicitly disabled via annotation
	if p.isRootExcluded(ctx, renderCtx, desired.GetKind(), desired.GetNamespace(), desired.GetName()) {
		logger.Info("Skipping resource due to Root Exclusion",
			"kind", desired.GetKind(),
			"namespace", desired.GetNamespace(),
			"name", desired.GetName(),
			"annotation", DisabledResourcesAnnotation,
		)
		// Clear metrics that would be misleading if stale:
		// - compliance_status: staying at 1 would imply the operator is
		//   actively verifying the asset, which it is not.
		// - paused_resources: staying at 1 would imply an active edit war.
		// customization_info is intentionally left untouched: the underlying
		// annotations persist on the object while excluded, so the metric
		// accurately reflects their presence. When exclusion is lifted the
		// managed reconcile re-evaluates them from scratch.
		observability.ClearCompliance(desired)
		observability.SetPaused(desired, false)
		status.DefaultStore.ClearDesired(assetMeta.Name)
		status.DefaultStore.ObserveAsset(assetMeta.Name, desired, "excluded", status.AssetReasonRootExclusion)
		return false, nil
	}

	// A MachineConfig that explicitly depends on a Node Disruption Policy must
	// not reach MCO until the policy's effective status contains its exact
	// entries. Once ready, its updates are safe to apply immediately rather than
	// wait for an unrelated MCP rollout.
	if assetMeta.NodeDisruptionPolicy != nil {
		ready, err := p.prepareNodeDisruptionPolicyDependentMachineConfig(ctx, desired, assetMeta.NodeDisruptionPolicy.PolicyAsset(), renderCtx)
		if err != nil {
			return false, fmt.Errorf("node disruption policy readiness for asset %q: %w", assetMeta.Name, err)
		}
		if !ready {
			logger.Info("Node disruption policy is not effective yet; deferring MachineConfig",
				"asset", assetMeta.Name,
				"policyAsset", assetMeta.NodeDisruptionPolicy.Asset,
			)
			observability.SetCompliance(desired, observability.ComplianceDeferred)
			status.DefaultStore.ClearDesired(assetMeta.Name)
			status.DefaultStore.ObserveAsset(assetMeta.Name, desired, "staged", status.AssetReasonNodeDisruptionPolicyPending)
			return false, nil
		}
	}

	// Start reconciliation duration timer (will be observed at function exit)
	timer := observability.ReconcileDurationTimer(desired)
	defer timer.ObserveDuration()

	// Get live object from cluster
	// First try cached Get, then fall back to direct API call for adoption scenarios
	live, err := p.getLiveObject(ctx, desired.GroupVersionKind(), client.ObjectKey{
		Namespace: desired.GetNamespace(),
		Name:      desired.GetName(),
	})
	if err != nil {
		return false, err
	}
	liveExists := live != nil

	// Log if we need to re-label an existing object
	if liveExists && !HasManagedByLabel(live) {
		logger.V(1).Info("Re-labeling object with managed-by label",
			"kind", desired.GetKind(),
			"namespace", desired.GetNamespace(),
			"name", desired.GetName(),
		)
	}

	// Step 1.5: Check if reconciliation is paused due to edit war
	if liveExists && overrides.IsPaused(live) {
		logger.Info("Reconciliation paused due to edit war detection",
			"name", assetMeta.Name,
			"kind", desired.GetKind(),
			"namespace", desired.GetNamespace(),
			"objectName", desired.GetName(),
		)
		// Repopulate the gauge every reconcile: gauge.Set(1) is idempotent and has
		// zero side effects. Without this, the metric is absent after pod restart
		// because all in-memory gauges are lost on restart (CNV-94143).
		observability.SetPaused(desired, true)
		status.DefaultStore.ClearDesired(assetMeta.Name)
		status.DefaultStore.ObserveAsset(assetMeta.Name, desired, "staged", status.AssetReasonReconciliationPaused)
		return false, nil
	}

	// Step 1.6: Clear stale thrashing state when the user removes the pause annotation.
	// If in-memory state already reached the threshold (meaning the operator previously
	// set the pause annotation) but the annotation is now absent, the user intentionally
	// resumed reconciliation. Reset both the thrashing counter and the token bucket
	// so the next cycle starts clean and does not immediately re-trigger a pause.
	if liveExists {
		earlyKey := throttling.MakeResourceKey(
			desired.GetNamespace(),
			desired.GetName(),
			desired.GetKind(),
		)
		if p.thrashingDetector.GetAttempts(earlyKey) >= throttling.ThrashingThreshold {
			logger.Info("Pause annotation removed by user, resetting thrashing state",
				"name", assetMeta.Name,
				"key", earlyKey,
			)
			p.thrashingDetector.Reset(earlyKey)
			p.throttle.Reset(earlyKey)
		}
	}

	// Clear all stale customization series before re-evaluating this cycle.
	// SetCustomization is additive; without this, a series set in a prior reconcile
	// (e.g. "unmanaged") survives at 1 indefinitely after the annotation is removed
	// and the asset transitions to a different type.
	if liveExists {
		for _, ct := range []string{"patch", "ignore", "unmanaged"} {
			observability.ClearCustomization(desired, ct)
		}
	}

	// Step 2: Check opt-out annotation (mode: unmanaged)
	if liveExists && overrides.IsUnmanaged(live) {
		logger.V(1).Info("Asset is unmanaged, skipping",
			"name", assetMeta.Name,
			"kind", desired.GetKind(),
			"namespace", desired.GetNamespace(),
			"objectName", desired.GetName(),
		)
		// Clear stale managed-state metrics so they don't persist across an
		// unmanaged period or a paused→unmanaged transition.
		observability.ClearCompliance(desired)
		observability.SetPaused(desired, false)
		// Track unmanaged customization
		observability.SetCustomization(desired, "unmanaged")
		status.DefaultStore.ClearDesired(assetMeta.Name)
		status.DefaultStore.ObserveAsset(assetMeta.Name, desired, "unmanaged", status.AssetReasonUserOptOut)

		// Record event about unmanaged mode
		if p.eventRecorder != nil && renderCtx.HCO != nil {
			p.eventRecorder.UnmanagedMode(renderCtx.HCO, desired.GetKind(), desired.GetNamespace(), desired.GetName())
		}
		return false, nil
	}

	overridesApplied := false
	// Step 3: Apply user patch (in-memory) → Modified State
	// Copy patch annotation from live to desired, then apply it
	if liveExists {
		liveAnnotations := live.GetAnnotations()
		if patchStr, exists := liveAnnotations[overrides.PatchAnnotation]; exists && patchStr != "" {
			// Track patch customization
			observability.SetCustomization(desired, "patch")

			// Copy patch annotation to desired temporarily
			desiredAnnotations := desired.GetAnnotations()
			if desiredAnnotations == nil {
				desiredAnnotations = make(map[string]string)
			}
			desiredAnnotations[overrides.PatchAnnotation] = patchStr
			desired.SetAnnotations(desiredAnnotations)

			// Validate patch security before applying
			if err := overrides.ValidateAnnotations(desired); err != nil {
				logger.Error(err, "Patch validation failed, using desired without patch",
					"name", assetMeta.Name,
					"kind", desired.GetKind(),
				)
				// Record event about invalid/insecure patch
				if p.eventRecorder != nil && renderCtx.HCO != nil {
					p.eventRecorder.InvalidPatch(renderCtx.HCO, desired.GetKind(), desired.GetNamespace(), desired.GetName(), err.Error())
				}
				// Remove invalid patch annotation and continue with unpatched desired
				delete(desiredAnnotations, overrides.PatchAnnotation)
				desired.SetAnnotations(desiredAnnotations)
			} else {
				// ApplyJSONPatch reports that a patch ran, not that it changed
				// anything. Compare around the call so a no-op patch is not
				// published as a customization of the desired object. It mutates
				// Object in place, so both sides carry the same annotations.
				prePatch := desired.DeepCopy()
				patched, err := overrides.ApplyJSONPatch(desired)
				if err != nil {
					logger.Error(err, "Failed to apply JSON patch, using desired without patch",
						"name", assetMeta.Name,
					)
					// Record event about invalid patch
					if p.eventRecorder != nil && renderCtx.HCO != nil {
						p.eventRecorder.InvalidPatch(renderCtx.HCO, desired.GetKind(), desired.GetNamespace(), desired.GetName(), err.Error())
					}
					// Continue with unpatched desired (don't fail reconciliation)
				} else if patched && !sameJSONContent(prePatch, desired) {
					overridesApplied = true
				}
				if patched && p.eventRecorder != nil && renderCtx.HCO != nil {
					// Record successful patch application
					// Count operations in the patch string
					operations := countJSONPatchOperations(patchStr)
					p.eventRecorder.PatchApplied(renderCtx.HCO, desired.GetKind(), desired.GetNamespace(), desired.GetName(), operations)
				}
			}
		}
	}

	// Identify a MachineConfig update from the rendered desired state, before
	// masking. MaskIgnoredFields folds values read from the live object into
	// desired, so hashing its output would let drift on the live side restart the
	// staging clock of an update that has not itself changed.
	machineConfigHash := ""
	if liveExists && isMachineConfig(desired) {
		machineConfigHash, err = machineConfigDesiredHash(desired)
		if err != nil {
			return false, fmt.Errorf("machineconfig rollout coalescing: %w", err)
		}
	}

	// Step 4: Mask ignored fields → Effective Desired State
	if liveExists {
		// Check if ignore-fields annotation exists. The customization metric is
		// deliberately presence-based: the annotation is what the user set, and
		// it stays reported whether or not it currently masks a value.
		liveAnnotations := live.GetAnnotations()
		_, ignoreFieldsSet := liveAnnotations[overrides.AnnotationIgnoreFields]
		var preMask *unstructured.Unstructured
		if ignoreFieldsSet {
			observability.SetCustomization(desired, "ignore")
			preMask = desired.DeepCopy()
		}

		desired, err = overrides.MaskIgnoredFields(desired, live)
		if err != nil {
			if p.eventRecorder != nil && renderCtx.HCO != nil {
				p.eventRecorder.InvalidIgnoreFields(renderCtx.HCO, live.GetKind(), live.GetNamespace(), live.GetName(), err.Error())
			}
			// This round produced no effective desired object, so the previous
			// one must not keep vouching for the golden bytes: retaining it
			// would index a new template render as "applied".
			status.DefaultStore.ClearDesired(assetMeta.Name)
			return false, fmt.Errorf("failed to mask ignored fields: %w", err)
		}
		// An empty annotation, or one whose pointers already match live, masks
		// nothing. The store contract is that this flag means the effective
		// desired object actually differs from the rendered template.
		if ignoreFieldsSet && !sameJSONContent(preMask, desired) {
			overridesApplied = true
		}
	}

	// Step 5: Drift detection
	// Ensure the managed-by label is present on desired before comparison,
	// mirroring what Applier.Apply() does before the actual SSA apply.
	// Without this the label would always appear as a spurious diff.
	ensureManagedByLabel(desired)
	// Preserve the live admin coalescing bypass before SSA drift detection.
	// The rendered template never carries it; copying only inside coalescing
	// (after drift) made every reconcile look drifted and re-apply the MC.
	if liveExists && isMachineConfig(desired) {
		p.copyMachineConfigBypassAnnotation(desired, live)
	}
	// Cache the effective desired object for the authenticated status detail API.
	// It includes validated patches and ignored-field masking, unlike debug/render.
	status.DefaultStore.SetDesired(assetMeta.Name, desired, overridesApplied)

	hasDrift := false
	if liveExists {
		hasDrift, err = p.driftDetector.DetectDrift(ctx, desired, live)
		if err != nil {
			// SSA dry-run failed due to an infrastructure error (e.g. webhook TLS issue,
			// admission webhook unreachable). Do NOT fall back to SimpleDriftCheck here:
			// SimpleDriftCheck compares the minimal rendered template against the fully
			// webhook-defaulted live object, so it would always report drift and cause a
			// false-positive cascade into the thrashing detector.
			// Propagate the error so controller-runtime retries with proper backoff.
			logger.Info("SSA dry-run failed, skipping reconciliation until resolved",
				"error", err.Error(),
			)
			// Mark compliance as failed: the operator cannot verify or enforce the desired
			// state while drift detection is broken, so the metric must signal degraded
			// status to allow VirtPlatformAutopilotSyncFailed to fire.
			observability.SetCompliance(desired, observability.ComplianceFailed)
			status.DefaultStore.ObserveAsset(assetMeta.Name, desired, "applyFailed", status.AssetReasonDriftDetectionFailed)
			return false, fmt.Errorf("drift detection failed: %w", err)
		}
	} else {
		// Object doesn't exist - needs creation
		hasDrift = true
	}

	if !hasDrift {
		logger.V(1).Info("No drift detected, skipping apply",
			"name", assetMeta.Name,
		)
		observability.SetCompliance(desired, observability.ComplianceSynced)
		status.DefaultStore.ObserveAsset(assetMeta.Name, desired, "synced", "")
		observability.SetPaused(desired, false)
		return false, nil
	}

	// Existing MachineConfigs are expensive because each update can reboot a
	// pool. Stage them until an MCP is already Updating, unless explicitly
	// bypassed. New MachineConfigs remain immediate.
	if liveExists {
		apply, err := p.coalesceMachineConfigUpdate(ctx, desired, live, machineConfigHash, renderCtx)
		if err != nil {
			return false, fmt.Errorf("machineconfig rollout coalescing: %w", err)
		}
		if !apply {
			// A staged update is an intentional, observable deferral rather than a
			// failed reconciliation, and it is equally not a synced asset. Its own
			// compliance state keeps the generic sync-failed alert (which matches
			// == 0) quiet without claiming the live object matches the golden state.
			observability.SetCompliance(desired, observability.ComplianceDeferred)
			status.DefaultStore.ObserveAsset(assetMeta.Name, desired, "staged", status.AssetReasonMachineConfigRollout)
			return false, nil
		}
	}

	// Record drift detection (only when drift is found)
	if liveExists && p.eventRecorder != nil && renderCtx.HCO != nil {
		p.eventRecorder.DriftDetected(renderCtx.HCO, desired.GetKind(), desired.GetNamespace(), desired.GetName())
	}
	if liveExists {
		status.DefaultStore.ObserveAsset(assetMeta.Name, desired, "drifted", status.AssetReasonDetected)
	}

	// Pre-Step 6: verify the target namespace exists before consuming a rate-limit token.
	if ns := desired.GetNamespace(); ns != "" {
		nsObj := &unstructured.Unstructured{}
		nsObj.SetAPIVersion("v1")
		nsObj.SetKind("Namespace")
		if nsErr := p.client.Get(ctx, client.ObjectKey{Name: ns}, nsObj); nsErr != nil {
			if errors.IsNotFound(nsErr) {
				logger.Info("Target namespace not found, skipping asset (operator likely not installed)",
					"name", assetMeta.Name,
					"namespace", ns,
				)
				status.DefaultStore.ClearDesired(assetMeta.Name)
				status.DefaultStore.ObserveAsset(assetMeta.Name, desired, "excluded", status.AssetReasonNamespaceNotFound)
				observability.DeleteAssetMetrics(desired.GetKind(), desired.GetName(), desired.GetNamespace())
				return false, nil
			}
			return false, fmt.Errorf("failed to verify target namespace %s: %w", ns, nsErr)
		}
	}

	// Step 6: Anti-thrashing gate (two-level protection)
	resourceKey := throttling.MakeResourceKey(
		desired.GetNamespace(),
		desired.GetName(),
		desired.GetKind(),
	)

	if err := p.throttle.Record(resourceKey); err != nil {
		if throttling.IsThrottled(err) {
			// Token bucket exhausted - check thrashing detector
			shouldPause := p.thrashingDetector.RecordThrottle(resourceKey)

			if shouldPause {
				// Edit war detected - pause reconciliation
				logger.Info("Edit war detected, pausing reconciliation",
					"name", assetMeta.Name,
					"key", resourceKey,
					"attempts", p.thrashingDetector.GetAttempts(resourceKey),
				)

				// Emit metric and event only once when the threshold is first reached.
				// ShouldEmitMetric is a one-shot gate per episode; reuse it for the
				// event so a single edit war never floods the event store.
				if p.thrashingDetector.ShouldEmitMetric(resourceKey) {
					observability.IncThrashing(desired)
					if p.eventRecorder != nil && renderCtx.HCO != nil {
						p.eventRecorder.ThrashingDetected(
							renderCtx.HCO,
							desired.GetKind(),
							desired.GetNamespace(),
							desired.GetName(),
							p.thrashingDetector.GetAttempts(resourceKey),
						)
					}
				}

				// Set pause annotation on live object
				if liveExists {
					if err := p.setPauseAnnotation(ctx, live); err != nil {
						logger.Error(err, "Failed to set pause annotation", "key", resourceKey)
						// Continue anyway - operator will retry
					} else {
						// Record that this resource is now paused
						observability.SetPaused(desired, true)
					}
				}

				return false, fmt.Errorf("reconciliation paused due to edit war (threshold: %d throttles)", throttling.ThrashingThreshold)
			}

			// First or second throttle - log and continue
			logger.Info("Asset update throttled (anti-thrashing)",
				"name", assetMeta.Name,
				"key", resourceKey,
				"attempts", p.thrashingDetector.GetAttempts(resourceKey),
			)

			// Record throttling event (short-term rate limiting)
			if p.eventRecorder != nil && renderCtx.HCO != nil {
				throttledErr := err.(*throttling.ThrottledError)
				window := throttledErr.Window.String()
				p.eventRecorder.Throttled(renderCtx.HCO, desired.GetKind(), desired.GetNamespace(), desired.GetName(), throttledErr.Capacity, window)
			}
			return false, err
		}
		return false, err
	}

	// Step 7: Apply via Server-Side Apply
	applied, err := p.applier.Apply(ctx, desired, true)
	if err != nil {
		// If the target namespace doesn't exist, the operator is not installed —
		// the CRD is just a leftover. Treat this as a soft skip, same as a missing CRD.
		if desired.GetNamespace() != "" && isNamespaceNotFound(err) {
			logger.Info("Target namespace not found, skipping asset (operator likely not installed)",
				"name", assetMeta.Name,
				"namespace", desired.GetNamespace(),
			)
			status.DefaultStore.ClearDesired(assetMeta.Name)
			status.DefaultStore.ObserveAsset(assetMeta.Name, desired, "excluded", status.AssetReasonNamespaceNotFound)
			observability.DeleteAssetMetrics(desired.GetKind(), desired.GetName(), desired.GetNamespace())
			return false, nil
		}

		// Set compliance status to failed (0)
		observability.SetCompliance(desired, observability.ComplianceFailed)
		status.DefaultStore.ObserveAsset(assetMeta.Name, desired, "applyFailed", status.AssetReasonApplyFailed)

		// Record apply failure event
		if p.eventRecorder != nil && renderCtx.HCO != nil {
			p.eventRecorder.ApplyFailed(renderCtx.HCO, assetMeta.Name, err.Error())
		}
		return false, fmt.Errorf("failed to apply asset %s: %w", assetMeta.Name, err)
	}

	if applied {
		logger.Info("Successfully applied asset",
			"name", assetMeta.Name,
			"kind", desired.GetKind(),
			"namespace", desired.GetNamespace(),
			"objectName", desired.GetName(),
		)
		// Set compliance status to synced (1)
		observability.SetCompliance(desired, observability.ComplianceSynced)
		status.DefaultStore.ObserveAsset(assetMeta.Name, desired, "synced", "")

		// A staged MachineConfig update is only retired once its release has
		// actually reached the API server, so that a refusal further up (namespace
		// guard, token bucket) keeps the original staging timestamp.
		stage, err := p.clearMachineConfigStaging(ctx, desired, renderCtx)
		if err != nil {
			logger.Error(err, "Failed to clear staged MachineConfig update after apply",
				"name", desired.GetName(),
			)
		} else if stage != nil {
			logger.Info("Released staged MachineConfig update",
				"machineconfig", desired.GetName(),
				"matchingPools", stage.MatchingPools,
				"stagedAt", stage.StagedAt,
			)
			if p.eventRecorder != nil && renderCtx.HCO != nil {
				p.eventRecorder.MachineConfigUpdateReleased(renderCtx.HCO, desired.GetName(), stage.MatchingPools)
			}
		}

		// Reset thrashing detector - successful reconciliation resolves edit war
		p.thrashingDetector.RecordSuccess(resourceKey)

		// Clear paused state - resource is now active
		observability.SetPaused(desired, false)

		// Record successful asset application
		if p.eventRecorder != nil && renderCtx.HCO != nil {
			p.eventRecorder.AssetApplied(renderCtx.HCO, assetMeta.Name, desired.GetKind(), desired.GetNamespace(), desired.GetName())
		}
		// Also record drift correction since we just fixed it
		if liveExists && p.eventRecorder != nil && renderCtx.HCO != nil {
			p.eventRecorder.DriftCorrected(renderCtx.HCO, desired.GetKind(), desired.GetNamespace(), desired.GetName())
		}
	} else {
		// No drift detected or skipped - still compliant
		observability.SetCompliance(desired, observability.ComplianceSynced)
		status.DefaultStore.ObserveAsset(assetMeta.Name, desired, "synced", "")
	}

	return applied, nil
}

// ReconcileAssets reconciles multiple assets in order
func (p *Patcher) ReconcileAssets(ctx context.Context, assetMetas []assets.AssetMetadata, renderCtx *pkgcontext.RenderContext) (int, error) {
	// Opportunistically clean up stale throttle bucket entries (prevents memory leak)
	// This runs once per reconciliation loop to remove entries for deleted resources
	p.throttle.CleanupStale(throttling.DefaultTTL)

	appliedCount := 0
	var failedAssets []string
	var errors []error

	for i := range assetMetas {
		applied, err := p.ReconcileAsset(ctx, &assetMetas[i], renderCtx)
		if err != nil {
			// Collect error and failed asset name
			errors = append(errors, err)
			failedAssets = append(failedAssets, assetMetas[i].Name)

			// Continue with other assets even if one fails
			log.FromContext(ctx).Error(err, "Failed to reconcile asset, continuing with others",
				"asset", assetMetas[i].Name,
				"failedSoFar", len(failedAssets),
			)
			continue
		}

		if applied {
			appliedCount++
		}
	}

	// Return aggregated error if any assets failed
	// This ensures reconciliation fails and retries, but only after attempting all assets
	if len(errors) > 0 {
		// Build detailed error message with all failures
		var errMsgs []string
		for i, err := range errors {
			errMsgs = append(errMsgs, fmt.Sprintf("[%s: %v]", failedAssets[i], err))
		}

		return appliedCount, fmt.Errorf("failed to reconcile %d/%d assets: %s",
			len(failedAssets),
			len(assetMetas),
			strings.Join(errMsgs, "; "),
		)
	}

	return appliedCount, nil
}

// setPauseAnnotation sets the reconcile-paused annotation on a live object
// This annotation signals that reconciliation should stop due to an edit war
func (p *Patcher) setPauseAnnotation(ctx context.Context, obj *unstructured.Unstructured) error {
	// Get fresh copy to avoid conflicts
	fresh := &unstructured.Unstructured{}
	fresh.SetGroupVersionKind(obj.GroupVersionKind())
	objKey := client.ObjectKey{
		Namespace: obj.GetNamespace(),
		Name:      obj.GetName(),
	}

	if err := p.client.Get(ctx, objKey, fresh); err != nil {
		return fmt.Errorf("failed to get fresh copy for pause annotation: %w", err)
	}

	// Add pause annotation
	annotations := fresh.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string)
	}
	annotations[overrides.AnnotationReconcilePaused] = "true"
	fresh.SetAnnotations(annotations)

	// Update the object
	if err := p.client.Update(ctx, fresh); err != nil {
		return fmt.Errorf("failed to set pause annotation: %w", err)
	}

	return nil
}

// isNamespaceNotFound reports whether err is a 404 caused by a missing namespace.
// When the API server rejects an apply because the target namespace doesn't exist it
// returns a NotFound error whose message contains `namespaces "<name>" not found`,
// which is distinguishable from a resource-level 404.
func isNamespaceNotFound(err error) bool {
	return errors.IsNotFound(err) && strings.Contains(err.Error(), "namespaces \"")
}

// sameJSONContent reports whether two objects carry the same JSON content.
// ApplyJSONPatch round-trips the object through encoding/json, which decodes
// every number as float64 while a rendered template holds int64, so
// reflect.DeepEqual reports a difference for a value that never changed.
// Marshalling sorts map keys, making the encoded form a stable comparison.
// An unmarshallable object is reported as different so a real change is never
// mistaken for a no-op.
func sameJSONContent(a, b *unstructured.Unstructured) bool {
	left, err := json.Marshal(a.Object)
	if err != nil {
		return false
	}
	right, err := json.Marshal(b.Object)
	if err != nil {
		return false
	}
	return string(left) == string(right)
}

// countJSONPatchOperations counts the number of operations in a JSON patch string
// Returns the count or 0 if parsing fails
func countJSONPatchOperations(patchStr string) int {
	var patch []map[string]any
	if err := json.Unmarshal([]byte(patchStr), &patch); err != nil {
		return 0
	}
	return len(patch)
}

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
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"k8s.io/client-go/kubernetes"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// getOperatorPod returns the live autopilot pod by app label.
//
// Deleting the pod makes the ReplicaSet create its replacement right away, so
// for up to terminationGracePeriodSeconds the old pod is still listed while
// Terminating. List returns pods in name order, and the generated suffixes make
// that order arbitrary, so pods under deletion are skipped: a restart-count
// baseline read from the outgoing pod would never be exceeded by its
// replacement, which starts counting from zero.
func getOperatorPod() *corev1.Pod {
	podList := &corev1.PodList{}
	ExpectWithOffset(1, k8sClient.List(ctx, podList,
		client.InNamespace(operatorNamespace),
		client.MatchingLabels{"app": operatorAppLabel},
	)).To(Succeed())
	ExpectWithOffset(1, podList.Items).NotTo(BeEmpty(), "Operator pod should exist")

	for i := range podList.Items {
		if podList.Items[i].DeletionTimestamp == nil {
			return &podList.Items[i]
		}
	}
	// Every pod is terminating — the replacement has not been created yet.
	// Return the first one so callers polling inside Eventually retry rather
	// than fail outright.
	return &podList.Items[0]
}

// getManagerRestartCount returns the restart count for the "manager" container in the autopilot pod.
func getManagerRestartCount() int32 {
	pod := getOperatorPod()
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == "manager" {
			return cs.RestartCount
		}
	}
	// If there's only one container, use it regardless of name
	if len(pod.Status.ContainerStatuses) == 1 {
		return pod.Status.ContainerStatuses[0].RestartCount
	}
	Fail("manager container not found in autopilot pod")
	return -1
}

// waitForOperatorRestart polls until the autopilot container restart count
// exceeds prevCount, then waits for the pod to become healthy.
func waitForOperatorRestart(prevCount int32) {
	By(fmt.Sprintf("waiting for operator restart count to exceed %d", prevCount))
	Eventually(func() int32 {
		return getManagerRestartCount()
	}, 3*time.Minute, 2*time.Second).Should(BeNumerically(">", prevCount),
		"Operator container restart count should increase")

	waitForOperatorHealthy()
}

// isOperatorReady returns true if the autopilot pod is Running with its manager container Ready.
func isOperatorReady() bool {
	pod := getOperatorPod()
	if pod.Status.Phase != corev1.PodRunning {
		return false
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == "manager" || len(pod.Status.ContainerStatuses) == 1 {
			return cs.Ready
		}
	}
	return false
}

// waitForOperatorHealthy waits for the autopilot pod to become Running and Ready,
// then verifies it remains stable (no crash-loop) for a short observation window.
func waitForOperatorHealthy() {
	By("waiting for autopilot pod to become healthy")
	Eventually(isOperatorReady, 3*time.Minute, 2*time.Second).Should(BeTrue(),
		"Operator pod should be Running and Ready")

	By("verifying autopilot pod remains healthy")
	Consistently(isOperatorReady, 5*time.Second, 500*time.Millisecond).Should(BeTrue(),
		"Operator pod should remain Running and Ready")
}

// ensureCRDInstalled fails the test if the given CRD is not installed on the cluster.
func ensureCRDInstalled(name string) {
	By(fmt.Sprintf("ensuring CRD %s is installed", name))
	existing := &apiextensionsv1.CustomResourceDefinition{}
	ExpectWithOffset(1, k8sClient.Get(ctx, types.NamespacedName{Name: name}, existing)).To(Succeed(),
		fmt.Sprintf("CRD %s must be installed on the cluster", name)) // For kind, run kind-cluster.sh install-crds
}

func waitForCRDEstablished(name string) {
	By(fmt.Sprintf("waiting for CRD %s to become Established", name))
	EventuallyWithOffset(2, func() bool {
		fetched := &apiextensionsv1.CustomResourceDefinition{}
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: name}, fetched); err != nil {
			return false
		}
		for _, c := range fetched.Status.Conditions {
			if c.Type == apiextensionsv1.Established {
				return c.Status == apiextensionsv1.ConditionTrue
			}
		}
		return false
	}, 30*time.Second, 1*time.Second).Should(BeTrue(),
		fmt.Sprintf("CRD %s should become Established", name))
}

// installCRDFromFile applies a CRD YAML file (relative to the project root)
// using server-side apply, matching what kind-cluster.sh install-crds does.
func installCRDFromFile(relativePath string) {
	// test/e2e/*.go → project root is ../../
	_, thisFile, _, _ := runtime.Caller(0)
	absPath := filepath.Join(filepath.Dir(thisFile), "..", "..", relativePath)
	By(fmt.Sprintf("installing CRD from %s", absPath))
	cmd := exec.CommandContext(ctx, "kubectl", "apply", "--server-side", "-f", absPath)
	output, err := cmd.CombinedOutput()
	ExpectWithOffset(1, err).NotTo(HaveOccurred(),
		fmt.Sprintf("kubectl apply failed for %s: %s", absPath, string(output)))
}

// resetOperatorRestartBackoff replaces the operator pod so the next
// self-restart is the first one kubelet has seen for that container.
//
// Creating or deleting a managed CRD makes the operator shut down gracefully so
// the deployment brings it back with reconfigured watches. Kubelet applies its
// exponential restart backoff to every restart of the same container, exit code
// 0 included, so successive self-restarts take roughly 10s, 20s, 40s, 80s,
// 160s. waitForOperatorRestart allows three minutes, which covers four rungs
// but not the fifth, and Ginkgo's randomized container order decides how many
// restarts accumulate on one pod. Resetting here keeps every wait at the first
// rung, so no caller has to budget for how many restarts a suite performs.
//
// The backoff is keyed per pod UID, so a replacement pod starts from an empty
// ladder. This must run before the restart baseline is captured.
func resetOperatorRestartBackoff() {
	By("replacing the operator pod to reset kubelet's restart backoff")
	restartOperatorPod()
}

// installCRDAndWaitForOperatorRestart installs a CRD and waits for the
// operator to restart itself in reaction. Only managed CRDs trigger the
// self-restart, and the restart baseline must be captured before the
// install, so this stays separate from waitForCRDEstablished. Callers must
// ensure the install produces a genuine create event (remove any
// pre-installed CRD first).
//
// The replacement pod comes up while the CRD is still absent, so it does not
// register a watch for it and the install still produces the create event the
// self-restart depends on.
func installCRDAndWaitForOperatorRestart(relativePath, crdName string) {
	resetOperatorRestartBackoff()
	prevCount := getManagerRestartCount()
	installCRDFromFile(relativePath)
	waitForCRDEstablished(crdName)
	waitForOperatorRestart(prevCount)
	waitForOperatorHealthy()
}

// removeCRDAndWaitForOperatorRestart removes a CRD and waits for the operator
// self-restart that deleting a managed CRD triggers. Callers must ensure the
// CRD is installed first: deleting an absent CRD fires no event, so the
// restart wait would time out.
func removeCRDAndWaitForOperatorRestart(crdName string) {
	resetOperatorRestartBackoff()
	prevCount := getManagerRestartCount()
	removeCRD(crdName)
	waitForOperatorRestart(prevCount)
	waitForOperatorHealthy()
}

// removeCRD deletes a CRD and waits for it to be fully removed.
func removeCRD(name string) {
	By(fmt.Sprintf("removing CRD %s", name))
	crd := &apiextensionsv1.CustomResourceDefinition{
		Name: name,
	}
	// Ignore NotFound errors - CRD may already be gone
	_ = k8sClient.Delete(ctx, crd)

	By(fmt.Sprintf("waiting for CRD %s to be deleted", name))
	EventuallyWithOffset(1, func() bool {
		err := k8sClient.Get(ctx, types.NamespacedName{Name: name}, &apiextensionsv1.CustomResourceDefinition{})
		return err != nil // true when NotFound
	}, 60*time.Second, 1*time.Second).Should(BeTrue(),
		fmt.Sprintf("CRD %s should be deleted", name))
}

// unstructuredRef builds an Unstructured object reference for use with Patch/Delete calls.
func unstructuredRef(gvk schema.GroupVersionKind, name, namespace string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	obj.SetName(name)
	obj.SetNamespace(namespace)
	return obj
}

// getUnstructuredResource fetches a resource as an Unstructured object.
// Pass empty namespace for cluster-scoped resources.
func getUnstructuredResource(gvk schema.GroupVersionKind, name, namespace string) (*unstructured.Unstructured, error) {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	key := types.NamespacedName{Name: name, Namespace: namespace}
	err := k8sClient.Get(ctx, key, obj)
	return obj, err
}

// EventFilter specifies criteria for finding events in the operator namespace.
// Zero-value fields are not applied (match everything).
type EventFilter struct {
	Reason string
	Since  time.Time
	Kind   string
	Name   string
}

// findEvents returns events in the operator namespace matching all non-zero filter fields.
// Kind and Name are matched as substrings in event.Note.
// When Since is set, an event matches if it was first observed at/after Since,
// or if it has a Series whose last firing is at/after Since.
func findEvents(filter EventFilter) []eventsv1.Event {
	eventList := &eventsv1.EventList{}
	listOpts := []client.ListOption{client.InNamespace(operatorNamespace)}
	if filter.Reason != "" {
		listOpts = append(listOpts, &client.ListOptions{
			FieldSelector: fields.OneTermEqualSelector("reason", filter.Reason),
		})
	}
	ExpectWithOffset(1, k8sClient.List(ctx, eventList, listOpts...)).To(Succeed())

	var matched []eventsv1.Event
	for _, event := range eventList.Items {
		if filter.Reason != "" && event.Reason != filter.Reason {
			continue
		}
		if !filter.Since.IsZero() {
			firstOK := !event.EventTime.Time.Before(filter.Since)
			seriesOK := event.Series != nil && !event.Series.LastObservedTime.Time.Before(filter.Since)
			if !firstOK && !seriesOK {
				continue
			}
		}
		if filter.Kind != "" && !strings.Contains(event.Note, filter.Kind) {
			continue
		}
		if filter.Name != "" && !strings.Contains(event.Note, filter.Name) {
			continue
		}
		matched = append(matched, event)
	}
	return matched
}

// AutopilotEvents captures event counts by reason from the operator namespace.
type AutopilotEvents struct {
	ReconcileSucceeded      int
	AssetApplied            int
	DriftDetected           int
	DriftCorrected          int
	CRDMissing              int
	CRDDiscovered           int
	PatchApplied            int
	InvalidPatch            int
	InvalidIgnoreFields     int
	Throttled               int
	ThrashingDetected       int
	AssetSkipped            int
	UnmanagedMode           int
	ApplyFailed             int
	RenderFailed            int
	NoDriftDetected         int
	HardwareDetectionFailed int
	TombstoneDeleted        int
	TombstoneFailed         int
	TombstoneSkipped        int
}

// eventFirings returns the total number of times an event has fired.
// Series.Count already includes the initial firing (starts at 2 on the
// second occurrence), so we return it directly when present.
func eventFirings(event eventsv1.Event) int {
	if event.Series != nil {
		return int(event.Series.Count)
	}
	return 1
}

// captureAutopilotEvents counts autopilot event firings in the operator namespace.
// When since is non-zero, only events fired at or after that time are counted.
func captureAutopilotEvents(since ...time.Time) AutopilotEvents {
	var filter EventFilter
	if len(since) > 0 {
		filter.Since = since[0]
	}
	events := findEvents(filter)

	var e AutopilotEvents
	for _, event := range events {
		n := eventFirings(event)
		switch event.Reason {
		case "ReconcileSucceeded":
			e.ReconcileSucceeded += n
		case "AssetApplied":
			e.AssetApplied += n
		case "DriftDetected":
			e.DriftDetected += n
		case "DriftCorrected":
			e.DriftCorrected += n
		case "CRDMissing":
			e.CRDMissing += n
		case "CRDDiscovered":
			e.CRDDiscovered += n
		case "PatchApplied":
			e.PatchApplied += n
		case "InvalidPatch":
			e.InvalidPatch += n
		case "InvalidIgnoreFields":
			e.InvalidIgnoreFields += n
		case "Throttled":
			e.Throttled += n
		case "ThrashingDetected":
			e.ThrashingDetected += n
		case "AssetSkipped":
			e.AssetSkipped += n
		case "UnmanagedMode":
			e.UnmanagedMode += n
		case "ApplyFailed":
			e.ApplyFailed += n
		case "RenderFailed":
			e.RenderFailed += n
		case "NoDriftDetected":
			e.NoDriftDetected += n
		case "HardwareDetectionFailed":
			e.HardwareDetectionFailed += n
		case "TombstoneDeleted":
			e.TombstoneDeleted += n
		case "TombstoneFailed":
			e.TombstoneFailed += n
		case "TombstoneSkipped":
			e.TombstoneSkipped += n
		}
	}
	return e
}

// AssetMetrics captures all Prometheus metrics for a specific managed asset.
// Values are -1 when the metric is not found (not yet emitted by the operator).
type AssetMetrics struct {
	ComplianceStatus       float64 // 1=synced, 0=drifted/failed, -1=not found
	ReconcileDurationCount int     // how many times this asset was reconciled
	ReconcileDurationSum   float64 // total reconciliation time in seconds
	ThrashingTotal         int     // anti-thrashing gate hits
	PausedResources        float64 // 1=paused, 0=active, -1=not found
	CustomizationInfo      float64 // 1=customized, -1=not found
	MissingDependency      float64 // 1=missing, 0=present, -1=not found
	DependencyOptedIn      float64 // 1=feature enabled, 0=not enabled, -1=not found
	TombstoneStatus        float64 // 1=exists, 0=deleted, -1=error, -2=skipped, or -1=not found
}

// captureAssetMetrics fetches all metrics for a specific asset from the operator's /metrics endpoint.
// Labels are matched by kind/name/namespace. For missing_dependency the labels are group/version/kind
// so it uses the kind parameter only.
func captureAssetMetrics(kind, name, namespace string) AssetMetrics {
	body := fetchMetricsBody()
	labels := map[string]string{"kind": kind, "name": name, "namespace": namespace}

	m := AssetMetrics{
		ComplianceStatus:       findMetricValueInBody(body, "kubevirt_autopilot_compliance_status", labels),
		ReconcileDurationCount: int(findMetricValueInBody(body, "kubevirt_autopilot_reconcile_duration_seconds_count", labels)),
		ReconcileDurationSum:   findMetricValueInBody(body, "kubevirt_autopilot_reconcile_duration_seconds_sum", labels),
		ThrashingTotal:         int(findMetricValueInBody(body, "kubevirt_autopilot_thrashing_total", labels)),
		PausedResources:        findMetricValueInBody(body, "kubevirt_autopilot_paused_resources", labels),
		CustomizationInfo:      findMetricValueInBody(body, "kubevirt_autopilot_customization_info", labels),
		MissingDependency:      findMetricValueInBody(body, "kubevirt_autopilot_missing_dependency", map[string]string{"kind": kind}),
		DependencyOptedIn:      findMetricValueInBody(body, "kubevirt_autopilot_dependency_opted_in", map[string]string{"kind": kind}),
		TombstoneStatus:        findMetricValueInBody(body, "kubevirt_autopilot_tombstone_status", labels),
	}

	if m.ReconcileDurationCount < 0 {
		m.ReconcileDurationCount = 0
	}
	if m.ThrashingTotal < 0 {
		m.ThrashingTotal = 0
	}

	return m
}

func parseMetricValue(line string) float64 {
	parts := strings.Fields(line)
	if len(parts) == 2 {
		val, err := strconv.ParseFloat(parts[1], 64)
		if err == nil {
			return val
		}
	}
	return -1
}

func matchesLabels(line string, labels map[string]string) bool {
	for k, v := range labels {
		if !strings.Contains(line, fmt.Sprintf(`%s="%s"`, k, v)) {
			return false
		}
	}
	return true
}

func findMetricValueInBody(body, metricName string, labels map[string]string) float64 {
	for line := range strings.SplitSeq(body, "\n") {
		if strings.HasPrefix(line, "#") || line == "" {
			continue
		}
		if !strings.HasPrefix(line, metricName) {
			continue
		}
		if matchesLabels(line, labels) {
			return parseMetricValue(line)
		}
	}
	return -1
}

func findMetricValue(metricName string, labels map[string]string) float64 {
	return findMetricValueInBody(fetchMetricsBody(), metricName, labels)
}

// deleteResource deletes a resource by GVK, name, and namespace. Safe to call if the resource doesn't exist.
func deleteResource(gvk schema.GroupVersionKind, name, namespace string) {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	obj.SetName(name)
	obj.SetNamespace(namespace)
	_ = k8sClient.Delete(ctx, obj)

	EventuallyWithOffset(1, func() bool {
		err := k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: namespace}, obj)
		return apierrors.IsNotFound(err)
	}, 2*time.Minute, 10*time.Second).Should(BeTrue(),
		fmt.Sprintf("%s/%s should be fully deleted", gvk.Kind, name))
}

// gateAnnotationKeys returns the distinct opt-in annotation keys required by the
// given assets, skipping assets whose gate CRDs are not all installed (matching
// the per-asset allGateCRDsInstalled skip used throughout the suites).
func gateAnnotationKeys(assets []testAsset) []string {
	seen := map[string]bool{}
	var keys []string
	for _, a := range assets {
		if a.GateAnnotation == "" {
			continue
		}
		if !allGateCRDsInstalled(a) {
			continue
		}
		if !seen[a.GateAnnotation] {
			seen[a.GateAnnotation] = true
			keys = append(keys, a.GateAnnotation)
		}
	}
	return keys
}

// enableAssetGates sets the opt-in HCO annotations required to install
// annotation-gated assets (Tech Preview / opt-in features such as Kubelet
// Performance) so the suites that exercise them find the resources present.
// It is a no-op when no gated asset applies (e.g. gate CRD absent on Kind).
func enableAssetGates(assets []testAsset) {
	keys := gateAnnotationKeys(assets)
	if len(keys) == 0 {
		return
	}
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%q:\"true\"", k))
	}
	By("enabling opt-in asset gates on HCO: " + strings.Join(keys, ", "))
	patch := []byte(fmt.Sprintf(`{"metadata":{"annotations":{%s}}}`, strings.Join(parts, ",")))
	EventuallyWithOffset(1, func() error {
		return k8sClient.Patch(ctx, hcoRef(), client.RawPatch(types.MergePatchType, patch))
	}, timeout, interval).Should(Succeed(), "opt-in gate annotations should be set on HCO")
}

// disableAssetGates removes the opt-in HCO annotations set by enableAssetGates.
func disableAssetGates(assets []testAsset) {
	keys := gateAnnotationKeys(assets)
	if len(keys) == 0 {
		return
	}
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%q:null", k))
	}
	By("removing opt-in asset gates from HCO: " + strings.Join(keys, ", "))
	patch := []byte(fmt.Sprintf(`{"metadata":{"annotations":{%s}}}`, strings.Join(parts, ",")))
	EventuallyWithOffset(1, func() error {
		return k8sClient.Patch(ctx, hcoRef(), client.RawPatch(types.MergePatchType, patch))
	}, timeout, interval).Should(Succeed(), "opt-in gate annotations should be removed from HCO")
}

// ensureHCOExists fails the test if the HCO instance does not exist on the cluster.
func ensureHCOExists() {
	By("ensuring HCO instance exists")
	hco := unstructuredRef(hcoGVK, hcoName, operatorNamespace)
	ExpectWithOffset(1, k8sClient.Get(ctx, client.ObjectKey{Name: hcoName, Namespace: operatorNamespace}, hco)).To(Succeed(),
		fmt.Sprintf("HCO %s/%s must exist on the cluster", operatorNamespace, hcoName))
}

// removeManagedByLabel patches the HCO to remove the managed-by label.
// Used to set up the "unlabeled adoption" scenario.
func removeManagedByLabel(labelKey string) {
	patch := []byte(fmt.Sprintf(`{"metadata":{"labels":{"%s":null}}}`, labelKey))
	ref := hcoRef()
	EventuallyWithOffset(1, func() error {
		return k8sClient.Patch(ctx, ref, client.RawPatch(types.MergePatchType, patch))
	}, timeout, interval).Should(Succeed(), "managed-by label should be removed from HCO")
}

// patchAutopilotAndWait patches the autopilot annotation on the HCO and waits for
// the triggered reconciliation to complete before returning.
// If the annotation already has the desired value,
// it returns immediately (no-op).
// The autopilot is GA and enabled by default: only "false" disables it. Removing the
// annotation (value "" or "null") keeps the autopilot enabled, so that path waits for a
// ReconcileSucceeded event just like the explicit enable paths. For disable, it waits a
// short period since no ReconcileSucceeded event is emitted when the operator goes idle.
func patchAutopilotAndWait(value string) {
	ref := hcoRef()

	// Check current value — skip if already set
	current := unstructuredRef(hcoGVK, hcoName, operatorNamespace)
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: hcoName, Namespace: operatorNamespace}, current); err == nil {
		annotations := current.GetAnnotations()
		currentVal := annotations[autopilotAnnotation]
		isRemove := value == "" || value == "null"
		if isRemove && currentVal == "" {
			return
		}
		if !isRemove && currentVal == value {
			return
		}
	}

	if value == "false" {
		EventuallyWithOffset(1, func() error {
			return k8sClient.Patch(ctx, ref, client.RawPatch(types.MergePatchType, autopilotPatch(value)))
		}, 2*time.Minute, 2*time.Second).Should(Succeed())

		EventuallyWithOffset(1, func() string {
			obj := unstructuredRef(hcoGVK, hcoName, operatorNamespace)
			if err := k8sClient.Get(ctx, client.ObjectKey{Name: hcoName, Namespace: operatorNamespace}, obj); err != nil {
				return "error"
			}
			return obj.GetAnnotations()[autopilotAnnotation]
		}, timeout, interval).Should(Equal("false"),
			"Autopilot annotation should be set to false on HCO")

		var prev AutopilotEvents
		EventuallyWithOffset(1, func() bool {
			current := captureAutopilotEvents()
			stable := prev == current
			prev = current
			return stable
		}, timeout, 2*time.Second).Should(BeTrue(),
			"Autopilot events should stabilize after disabling")
		waitForOperatorHealthy()
		return
	}

	patchTime := time.Now()
	EventuallyWithOffset(1, func() error {
		return k8sClient.Patch(ctx, ref, client.RawPatch(types.MergePatchType, autopilotPatch(value)))
	}, 2*time.Minute, 2*time.Second).Should(Succeed())

	EventuallyWithOffset(1, func() bool {
		for _, event := range findEvents(EventFilter{Reason: "ReconcileSucceeded", Since: patchTime}) {
			if event.Regarding.Name == hcoName {
				return true
			}
		}
		return false
	}, 2*time.Minute, 2*time.Second).Should(BeTrue(), "Reconciliation should complete after patching autopilot")
	waitForOperatorHealthy()
	waitForMCPStable()
}

// autopilotPatch returns a JSON merge patch that sets the autopilot annotation.
// Pass "" or "null" to remove the annotation, or a value like "true" or "swap-enable,prometheus-alerts".
func autopilotPatch(value string) []byte {
	if value == "" || value == "null" {
		return []byte(fmt.Sprintf(`{"metadata":{"annotations":{"%s":null}}}`, autopilotAnnotation))
	}
	return []byte(fmt.Sprintf(`{"metadata":{"annotations":{"%s":"%s"}}}`, autopilotAnnotation, value))
}

var hcoGVK = schema.GroupVersionKind{Group: "hco.kubevirt.io", Version: "v1", Kind: "HyperConverged"}

func hcoRef() *unstructured.Unstructured {
	return unstructuredRef(hcoGVK, hcoName, operatorNamespace)
}

// isOpenShiftCluster returns true when the ClusterVersion CRD exists,
// which is always present on OCP but never on Kind.
func isOpenShiftCluster() bool {
	crd := &apiextensionsv1.CustomResourceDefinition{}
	err := k8sClient.Get(ctx, types.NamespacedName{Name: "clusterversions.config.openshift.io"}, crd)
	return err == nil
}

func crdInstalled(name string) bool {
	crd := &apiextensionsv1.CustomResourceDefinition{}
	return k8sClient.Get(ctx, types.NamespacedName{Name: name}, crd) == nil
}

// allGateCRDsInstalled returns true when every CRD listed in asset.GateCRDs is
// present on the cluster. An asset with no gate CRDs is always considered
// installed (unconditional assets like Service or MachineConfig).
func allGateCRDsInstalled(asset testAsset) bool {
	for _, crd := range asset.GateCRDs {
		if !crdInstalled(crd) {
			return false
		}
	}
	return true
}

// skipIfUnmanagedOnOCP skips the current spec when the asset is a
// PrometheusRule running on OpenShift. The anti-thrashing and alert
// suites set PrometheusRule to unmanaged mode to protect alert "for"
// durations, which makes drift-detection tests for that asset a no-op.
func skipIfUnmanagedOnOCP(asset testAsset) {
	if asset.GVK.Kind == "PrometheusRule" && isOpenShiftCluster() {
		Skip("PrometheusRule is set to unmanaged on OCP to protect alert durations")
	}
}

const (
	modeAnnotation = "platform.kubevirt.io/mode"
	modeUnmanaged  = "unmanaged"
)

// --- Alert test helpers (OCP-only) ---

func touchHCO() {
	setAnnotation(hcoGVK, hcoName, operatorNamespace, "e2e.test/touch", fmt.Sprintf("%d", time.Now().UnixNano()))
}

func createBlockingWebhook(asset testAsset) {
	plural := asset.Plural
	failurePolicy := admissionregistrationv1.Fail
	sideEffects := admissionregistrationv1.SideEffectClassNone
	port := int32(443)

	webhook := &admissionregistrationv1.ValidatingWebhookConfiguration{
		Name: asset.webhookName(),
		Webhooks: []admissionregistrationv1.ValidatingWebhook{
			{
				Name: "block." + plural + ".e2e.test",
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: operatorNamespace,
						Name:      "e2e-nonexistent-webhook",
						Port:      &port,
					},
				},
				Rules: []admissionregistrationv1.RuleWithOperations{
					{
						Operations: []admissionregistrationv1.OperationType{
							admissionregistrationv1.Create,
							admissionregistrationv1.Update,
						},
						APIGroups:   []string{asset.GVK.Group},
						APIVersions: []string{asset.GVK.Version},
						Resources:   []string{plural},
					},
				},
				FailurePolicy: &failurePolicy,
				SideEffects:   &sideEffects,
				ObjectSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						managedByLabel: managedByValue,
					},
				},
				AdmissionReviewVersions: []string{"v1"},
			},
		},
	}

	By(fmt.Sprintf("creating blocking webhook %s", asset.webhookName()))
	ExpectWithOffset(1, k8sClient.Create(ctx, webhook)).To(Succeed())
}

func deleteBlockingWebhook(asset testAsset) {
	By(fmt.Sprintf("deleting blocking webhook %s", asset.webhookName()))
	webhook := &admissionregistrationv1.ValidatingWebhookConfiguration{
		Name: asset.webhookName(),
	}
	err := k8sClient.Delete(ctx, webhook)
	if err != nil && !apierrors.IsNotFound(err) {
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
	}
}

func patchAlertForDurations() {
	By("patching all alert 'for' durations to 15s")
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(prometheusRuleGVK)
	ExpectWithOffset(1, k8sClient.Get(ctx, types.NamespacedName{
		Name:      prometheusRuleName,
		Namespace: operatorNamespace,
	}, obj)).To(Succeed())

	groups, found, err := unstructured.NestedSlice(obj.Object, "spec", "groups")
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	ExpectWithOffset(1, found).To(BeTrue(), "PrometheusRule should have spec.groups")

	for _, group := range groups {
		groupMap, ok := group.(map[string]any)
		ExpectWithOffset(1, ok).To(BeTrue())
		rules, ok := groupMap["rules"].([]any)
		ExpectWithOffset(1, ok).To(BeTrue())
		for _, rule := range rules {
			ruleMap, ok := rule.(map[string]any)
			ExpectWithOffset(1, ok).To(BeTrue())
			if _, hasFor := ruleMap["for"]; hasFor {
				ruleMap["for"] = "15s"
			}
		}
	}

	ExpectWithOffset(1, unstructured.SetNestedSlice(obj.Object, groups, "spec", "groups")).To(Succeed())
	ExpectWithOffset(1, k8sClient.Update(ctx, obj)).To(Succeed())
}

type prometheusQueryResponse struct {
	Status string `json:"status"`
	Data   struct {
		ResultType string `json:"resultType"`
		Result     []any  `json:"result"`
	} `json:"data"`
}

func queryPrometheus(promQL string) *prometheusQueryResponse {
	route := &unstructured.Unstructured{}
	route.SetGroupVersionKind(schema.GroupVersionKind{
		Group: "route.openshift.io", Version: "v1", Kind: "Route",
	})
	if err := k8sClient.Get(ctx, types.NamespacedName{
		Name: "thanos-querier", Namespace: "openshift-monitoring",
	}, route); err != nil {
		GinkgoWriter.Printf("queryPrometheus: cannot get thanos-querier route: %v\n", err)
		return nil
	}
	host, _, _ := unstructured.NestedString(route.Object, "spec", "host")
	if host == "" {
		GinkgoWriter.Println("queryPrometheus: route has no host")
		return nil
	}

	clientset, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		GinkgoWriter.Printf("queryPrometheus: cannot create clientset: %v\n", err)
		return nil
	}

	expSeconds := int64(600)
	tokenReq, err := clientset.CoreV1().ServiceAccounts("openshift-monitoring").
		CreateToken(ctx, "prometheus-k8s", &authenticationv1.TokenRequest{
			Spec: authenticationv1.TokenRequestSpec{
				ExpirationSeconds: &expSeconds,
			},
		}, metav1.CreateOptions{})
	if err != nil {
		GinkgoWriter.Printf("queryPrometheus: cannot create SA token: %v\n", err)
		return nil
	}

	reqURL := fmt.Sprintf("https://%s/api/v1/query", host)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		GinkgoWriter.Printf("queryPrometheus: cannot build request: %v\n", err)
		return nil
	}
	q := httpReq.URL.Query()
	q.Set("query", promQL)
	httpReq.URL.RawQuery = q.Encode()
	httpReq.Header.Set("Authorization", "Bearer "+tokenReq.Status.Token)

	httpClient := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec
		},
	}
	httpResp, err := httpClient.Do(httpReq)
	if err != nil {
		GinkgoWriter.Printf("queryPrometheus: HTTP error: %v\n", err)
		return nil
	}
	defer httpResp.Body.Close()

	body, err := io.ReadAll(httpResp.Body)
	if err != nil {
		GinkgoWriter.Printf("queryPrometheus: cannot read body: %v\n", err)
		return nil
	}

	var resp prometheusQueryResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		GinkgoWriter.Printf("queryPrometheus: unmarshal error: %v, body: %s\n", err, string(body))
		return nil
	}

	return &resp
}

// queryPrometheusScalar runs an instant query and returns the sample value of
// the first result. It returns an error (rather than failing) so it composes
// with Eventually while a target is still being scraped for the first time.
func queryPrometheusScalar(promQL string) (float64, error) {
	resp := queryPrometheus(promQL)
	if resp == nil {
		return 0, fmt.Errorf("no response from Prometheus for %q", promQL)
	}
	if resp.Status != "success" {
		return 0, fmt.Errorf("query %q returned status %q", promQL, resp.Status)
	}
	if len(resp.Data.Result) == 0 {
		return 0, fmt.Errorf("query %q returned no results", promQL)
	}
	resultMap, ok := resp.Data.Result[0].(map[string]any)
	if !ok {
		return 0, fmt.Errorf("query %q: unexpected result format", promQL)
	}
	value, ok := resultMap["value"].([]any)
	if !ok || len(value) != 2 {
		return 0, fmt.Errorf("query %q: missing instant-vector value", promQL)
	}
	valStr, ok := value[1].(string)
	if !ok {
		return 0, fmt.Errorf("query %q: value is not a string", promQL)
	}
	f, err := strconv.ParseFloat(valStr, 64)
	if err != nil {
		return 0, fmt.Errorf("query %q: cannot parse value %q: %w", promQL, valStr, err)
	}
	return f, nil
}

func queryFiringAlert(alertName string, attempt, maxAttempts int, labelFilters ...string) map[string]string {
	promQL := fmt.Sprintf(`ALERTS{alertname="%s",alertstate="firing"`, alertName)
	for i := 0; i+1 < len(labelFilters); i += 2 {
		promQL += fmt.Sprintf(`,%s="%s"`, labelFilters[i], labelFilters[i+1])
	}
	promQL += "}"
	resp := queryPrometheus(promQL)
	if resp == nil {
		GinkgoWriter.Printf("queryFiringAlert(%s) [%d/%d]: no response\n", alertName, attempt, maxAttempts)
		return nil
	}
	if resp.Status != "success" || len(resp.Data.Result) == 0 {
		GinkgoWriter.Printf("queryFiringAlert(%s) [%d/%d]: not firing yet\n", alertName, attempt, maxAttempts)
		return nil
	}

	resultMap, ok := resp.Data.Result[0].(map[string]any)
	if !ok {
		GinkgoWriter.Printf("queryFiringAlert(%s) [%d/%d]: unexpected result format\n", alertName, attempt, maxAttempts)
		return nil
	}
	metricRaw, ok := resultMap["metric"].(map[string]any)
	if !ok {
		GinkgoWriter.Printf("queryFiringAlert(%s) [%d/%d]: missing metric labels\n", alertName, attempt, maxAttempts)
		return nil
	}

	labels := make(map[string]string, len(metricRaw))
	for k, v := range metricRaw {
		labels[k] = fmt.Sprint(v)
	}

	GinkgoWriter.Printf("queryFiringAlert(%s) [%d/%d]: firing — kind=%s name=%s severity=%s\n",
		alertName, attempt, maxAttempts, labels["kind"], labels["name"], labels["severity"])
	return labels
}

type missingDependency struct {
	Kind    string
	Group   string
	Version string
}

// discoveredAsset identifies a managed asset found in the operator metrics at runtime.
type discoveredAsset struct {
	Kind      string
	Name      string
	Namespace string
}

func (a discoveredAsset) label() string {
	if a.Namespace != "" {
		return fmt.Sprintf("%s/%s/%s", a.Kind, a.Namespace, a.Name)
	}
	return fmt.Sprintf("%s/%s", a.Kind, a.Name)
}

// discoverActiveAssets parses the operator metrics endpoint and returns all assets
// found in either kubevirt_autopilot_paused_resources or kubevirt_autopilot_compliance_status.
// The union covers paused assets (which emit paused_resources=1 but never reach
// compliance_status) and any asset visible only in compliance_status due to timing.
// Covers both GA and opt-in assets without requiring a hardcoded list.
func discoverActiveAssets() []discoveredAsset {
	body := fetchMetricsBody()
	seen := map[string]bool{}
	var assets []discoveredAsset

	for line := range strings.SplitSeq(body, "\n") {
		if strings.HasPrefix(line, "#") || line == "" {
			continue
		}
		if !strings.HasPrefix(line, "kubevirt_autopilot_paused_resources") &&
			!strings.HasPrefix(line, "kubevirt_autopilot_compliance_status") {
			continue
		}
		kind := parseMetricLabel(line, "kind")
		name := parseMetricLabel(line, "name")
		namespace := parseMetricLabel(line, "namespace")
		if kind == "" || name == "" {
			continue
		}
		key := kind + "/" + namespace + "/" + name
		if seen[key] {
			continue
		}
		seen[key] = true
		assets = append(assets, discoveredAsset{Kind: kind, Name: name, Namespace: namespace})
	}
	return assets
}

// classifyMissingDependencies returns two slices: deps with dependency_opted_in==1
// (alert-triggering) and deps with dependency_opted_in==0 (alert-suppressed).
// Both slices only include CRDs where missing_dependency==1.
func classifyMissingDependencies() (optedIn, notOptedIn []missingDependency) {
	body := fetchMetricsBody()

	optedInKeys := map[string]bool{}
	for line := range strings.SplitSeq(body, "\n") {
		if strings.HasPrefix(line, "#") || line == "" {
			continue
		}
		if strings.HasPrefix(line, "kubevirt_autopilot_dependency_opted_in") && parseMetricValue(line) == 1 {
			key := parseMetricLabel(line, "group") + "/" + parseMetricLabel(line, "version") + "/" + parseMetricLabel(line, "kind")
			optedInKeys[key] = true
		}
	}

	for line := range strings.SplitSeq(body, "\n") {
		if strings.HasPrefix(line, "#") || line == "" {
			continue
		}
		if strings.HasPrefix(line, "kubevirt_autopilot_missing_dependency") && parseMetricValue(line) == 1 {
			group := parseMetricLabel(line, "group")
			version := parseMetricLabel(line, "version")
			kind := parseMetricLabel(line, "kind")
			dep := missingDependency{Kind: kind, Group: group, Version: version}
			if optedInKeys[group+"/"+version+"/"+kind] {
				optedIn = append(optedIn, dep)
			} else {
				notOptedIn = append(notOptedIn, dep)
			}
		}
	}
	return optedIn, notOptedIn
}

// getMissingOptedInDependenciesFromMetrics returns only CRDs that are both
// missing (missing_dependency==1) and opted in (dependency_opted_in==1).
// These are the only deps for which VirtPlatformAutopilotDependencyMissing fires.
func getMissingOptedInDependenciesFromMetrics() []missingDependency {
	opted, _ := classifyMissingDependencies()
	return opted
}

// getMissingNonOptedInDependenciesFromMetrics returns CRDs that are missing
// (missing_dependency==1) but NOT opted in (dependency_opted_in==0).
// VirtPlatformAutopilotDependencyMissing must NOT fire for these.
func getMissingNonOptedInDependenciesFromMetrics() []missingDependency {
	_, notOpted := classifyMissingDependencies()
	return notOpted
}

func parseMetricLabel(line, key string) string {
	search := key + `="`
	idx := strings.Index(line, search)
	if idx < 0 {
		return ""
	}
	start := idx + len(search)
	end := strings.Index(line[start:], `"`)
	if end < 0 {
		return ""
	}
	return line[start : start+end]
}

// --- Anti-thrashing test helpers ---

// triggerEditWar repeatedly modifies the managed-by label to trigger drift
// detection until the operator exhausts its token-bucket budget and sets the
// pause annotation. We modify managed-by (not add a new label) because SSA
// drift detection only sees changes to fields owned by the operator's field
// manager — an extra unmanaged label would be invisible to the dry-run diff.
func triggerEditWar(gvk schema.GroupVersionKind, name, namespace string) {
	driftPatch := []byte(fmt.Sprintf(`{"metadata":{"labels":{"%s":"tampered"}}}`, managedByLabel))
	ref := unstructuredRef(gvk, name, namespace)

	Eventually(func() bool {
		obj, err := getUnstructuredResource(gvk, name, namespace)
		if err != nil {
			return false
		}
		if ann := obj.GetAnnotations(); ann != nil && ann[pauseAnnotation] == "true" {
			return true
		}
		_ = k8sClient.Patch(ctx, ref, client.RawPatch(types.MergePatchType, driftPatch))
		touchHCO()
		return false
	}, 5*time.Minute, 2*time.Second).Should(BeTrue(),
		fmt.Sprintf("Operator should set pause annotation on %s/%s after detecting edit war", gvk.Kind, name))
}

// removePauseAnnotation removes the reconcile-paused annotation from a managed resource.
func removePauseAnnotation(gvk schema.GroupVersionKind, name, namespace string) {
	patch := []byte(fmt.Sprintf(`{"metadata":{"annotations":{"%s":null}}}`, pauseAnnotation))
	ref := unstructuredRef(gvk, name, namespace)

	EventuallyWithOffset(1, func() error {
		return k8sClient.Patch(ctx, ref, client.RawPatch(types.MergePatchType, patch))
	}, timeout, interval).Should(Succeed(),
		fmt.Sprintf("Should remove pause annotation from %s/%s", gvk.Kind, name))
}

// queryAlertNotFiring returns true when the given alert is NOT firing in Prometheus.
func queryAlertNotFiring(alertName string, attempt, maxAttempts int, labelFilters ...string) bool {
	labels := queryFiringAlert(alertName, attempt, maxAttempts, labelFilters...)
	return labels == nil
}

// getOperatorLogs returns the operator pod logs since the given time.
// Uses SinceSeconds (relative, kubelet-evaluated) instead of SinceTime
// to avoid clock-skew issues between the test runner and the Kind node.
func getOperatorLogs(since time.Time) string {
	pod := getOperatorPod()
	clientset, err := kubernetes.NewForConfig(cfg)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())

	container := "manager"
	if len(pod.Spec.Containers) == 1 {
		container = pod.Spec.Containers[0].Name
	}

	sinceSeconds := int64(time.Since(since).Seconds()) + 120
	logs, err := clientset.CoreV1().Pods(operatorNamespace).
		GetLogs(pod.Name, &corev1.PodLogOptions{
			Container:    container,
			SinceSeconds: &sinceSeconds,
		}).DoRaw(context.Background())
	ExpectWithOffset(1, err).NotTo(HaveOccurred())

	return string(logs)
}

// --- User override helpers ---

func setAnnotation(gvk schema.GroupVersionKind, name, namespace, key, value string) {
	patch := []byte(fmt.Sprintf(`{"metadata":{"annotations":{%q:%q}}}`, key, value))
	ref := unstructuredRef(gvk, name, namespace)
	ExpectWithOffset(1, k8sClient.Patch(ctx, ref, client.RawPatch(types.MergePatchType, patch))).To(Succeed(),
		fmt.Sprintf("should set annotation %s on %s/%s", key, gvk.Kind, name))
}

func removeAnnotation(gvk schema.GroupVersionKind, name, namespace, key string) {
	patch := []byte(fmt.Sprintf(`{"metadata":{"annotations":{%q:null}}}`, key))
	ref := unstructuredRef(gvk, name, namespace)
	ExpectWithOffset(1, k8sClient.Patch(ctx, ref, client.RawPatch(types.MergePatchType, patch))).To(Succeed(),
		fmt.Sprintf("should remove annotation %s from %s/%s", key, gvk.Kind, name))
}

func setLabel(gvk schema.GroupVersionKind, name, namespace, key, value string) {
	patch := []byte(fmt.Sprintf(`{"metadata":{"labels":{%q:%q}}}`, key, value))
	ref := unstructuredRef(gvk, name, namespace)
	ExpectWithOffset(1, k8sClient.Patch(ctx, ref, client.RawPatch(types.MergePatchType, patch))).To(Succeed(),
		fmt.Sprintf("should set label %s on %s/%s", key, gvk.Kind, name))
}

func tamperField(asset testAsset, patchJSON string) {
	ref := unstructuredRef(asset.GVK, asset.Name, asset.Namespace)
	ExpectWithOffset(1, k8sClient.Patch(ctx, ref, client.RawPatch(types.MergePatchType, []byte(patchJSON)))).To(Succeed(),
		fmt.Sprintf("should tamper field on %s/%s", asset.GVK.Kind, asset.Name))
}

func readOverrideFieldValue(obj *unstructured.Unstructured, asset testAsset) string {
	val, found, _ := unstructured.NestedFieldNoCopy(obj.Object, asset.Override.FieldPath()...)
	if !found {
		return ""
	}
	return fmt.Sprintf("%v", val)
}

func pollResourceField(asset testAsset, readFn func(*unstructured.Unstructured) string) func() (string, error) {
	return func() (string, error) {
		obj, err := getUnstructuredResource(asset.GVK, asset.Name, asset.Namespace)
		if err != nil {
			return "", err
		}
		return readFn(obj), nil
	}
}

func findCustomizationMetric(kind, name, namespace, custType string) float64 {
	return findMetricValue("kubevirt_autopilot_customization_info", map[string]string{
		"kind": kind, "name": name, "namespace": namespace, "type": custType,
	})
}

// waitForMCPStable waits until every MachineConfigPool on the cluster has
// Updated=True, Updating=False, and Degraded=False. On non-OCP clusters
// (e.g. Kind) the function returns immediately.
// The elapsed wait time is logged so CI runs show how long MCP rollouts blocked the suite.
func waitForMCPStable() {
	if !isOpenShiftCluster() || !crdInstalled("machineconfigpools.machineconfiguration.openshift.io") {
		GinkgoWriter.Println("waitForMCPStable: skipping — MachineConfigPool not available on this cluster")
		return
	}

	mcpGVK := schema.GroupVersionKind{
		Group:   "machineconfiguration.openshift.io",
		Version: "v1",
		Kind:    "MachineConfigPoolList",
	}

	start := time.Now()
	By("waiting for all MachineConfigPools to be stable (Updated, not Updating, not Degraded)")

	allMCPsStable := func() (string, error) {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(mcpGVK)
		if err := k8sClient.List(ctx, list); err != nil {
			return "", fmt.Errorf("listing MachineConfigPools: %w", err)
		}
		for _, mcp := range list.Items {
			name := mcp.GetName()
			conditions, found, err := unstructured.NestedSlice(mcp.Object, "status", "conditions")
			if err != nil || !found {
				return fmt.Sprintf("MCP %s has no conditions yet", name), nil
			}
			condMap := make(map[string]string)
			for _, c := range conditions {
				cm, ok := c.(map[string]any)
				if !ok {
					continue
				}
				cType, _ := cm["type"].(string)
				cStatus, _ := cm["status"].(string)
				condMap[cType] = cStatus
			}
			if condMap["Updated"] != "True" || condMap["Updating"] != "False" || condMap["Degraded"] != "False" {
				return fmt.Sprintf("MCP %s not stable: Updated=%s Updating=%s Degraded=%s",
					name, condMap["Updated"], condMap["Updating"], condMap["Degraded"]), nil
			}
		}
		return "", nil
	}

	Eventually(allMCPsStable, 30*time.Minute, 30*time.Second).Should(BeEmpty(),
		"All MachineConfigPools should become stable")

	// MCO can start a second rollout immediately after the first completes (e.g.
	// when the autopilot's corrections change the rendered config again). Hold the
	// stability check for 30s to detect that case before the caller proceeds.
	Consistently(allMCPsStable, 30*time.Second, 5*time.Second).Should(BeEmpty(),
		"All MachineConfigPools must remain stable — a second MCO rollout may have started")

	elapsed := time.Since(start)
	GinkgoWriter.Printf("MachineConfigPools stable after %s\n", elapsed.Truncate(time.Second))
}

// --- Tombstone test helpers ---

// createTombstoneResource creates a tombstone target resource on the cluster.
// When withLabel is true, the resource carries the managed-by label that the
// tombstone reconciler checks before deletion.
func createTombstoneResource(ts testTombstone, withLabel bool) {
	existing := unstructuredRef(ts.GVK, ts.Name, ts.Namespace)
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: ts.Name, Namespace: ts.Namespace}, existing); err == nil {
		ExpectWithOffset(1, k8sClient.Delete(ctx, existing)).To(Succeed(),
			fmt.Sprintf("should delete pre-existing %s before re-creating", ts.label()))
		EventuallyWithOffset(1, func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: ts.Name, Namespace: ts.Namespace},
				unstructuredRef(ts.GVK, ts.Name, ts.Namespace)))
		}, timeout, interval).Should(BeTrue(),
			fmt.Sprintf("pre-existing %s should be fully deleted", ts.label()))
	}

	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(ts.GVK)
	obj.SetName(ts.Name)
	if ts.Namespace != "" {
		obj.SetNamespace(ts.Namespace)
	}
	if withLabel {
		obj.SetLabels(map[string]string{
			managedByLabel: managedByValue,
		})
	}

	if len(ts.Spec) > 0 {
		ExpectWithOffset(1, unstructured.SetNestedMap(obj.Object, ts.Spec, "spec")).To(Succeed())
	}

	ExpectWithOffset(1, k8sClient.Create(ctx, obj)).To(Succeed(),
		fmt.Sprintf("should create tombstone target %s", ts.label()))
}

// createTombstoneBlockingWebhook installs a ValidatingWebhookConfiguration that
// rejects DELETE operations on the given resource type. The webhook targets
// resources with the managed-by label and points to a nonexistent service so
// that failurePolicy=Fail causes all matching deletes to be rejected.
func createTombstoneBlockingWebhook(ts testTombstone) {
	failurePolicy := admissionregistrationv1.Fail
	sideEffects := admissionregistrationv1.SideEffectClassNone
	port := int32(443)

	webhook := &admissionregistrationv1.ValidatingWebhookConfiguration{
		Name: ts.webhookName(),
		Webhooks: []admissionregistrationv1.ValidatingWebhook{
			{
				Name: "block-delete." + ts.Plural + ".e2e.test",
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: operatorNamespace,
						Name:      "e2e-nonexistent-webhook",
						Port:      &port,
					},
				},
				Rules: []admissionregistrationv1.RuleWithOperations{
					{
						Operations: []admissionregistrationv1.OperationType{
							admissionregistrationv1.Delete,
						},
						APIGroups:   []string{ts.GVK.Group},
						APIVersions: []string{ts.GVK.Version},
						Resources:   []string{ts.Plural},
					},
				},
				FailurePolicy: &failurePolicy,
				SideEffects:   &sideEffects,
				ObjectSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						managedByLabel: managedByValue,
					},
				},
				AdmissionReviewVersions: []string{"v1"},
			},
		},
	}

	By(fmt.Sprintf("creating tombstone-blocking webhook %s", ts.webhookName()))
	ExpectWithOffset(1, k8sClient.Create(ctx, webhook)).To(Succeed())
}

// deleteTombstoneBlockingWebhook removes the DELETE-blocking webhook for
// tombstone tests. Safe to call when the webhook does not exist.
func deleteTombstoneBlockingWebhook(ts testTombstone) {
	By(fmt.Sprintf("deleting tombstone-blocking webhook %s", ts.webhookName()))
	webhook := &admissionregistrationv1.ValidatingWebhookConfiguration{
		Name: ts.webhookName(),
	}
	err := k8sClient.Delete(ctx, webhook)
	if err != nil && !apierrors.IsNotFound(err) {
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
	}
}

// waitForReconcileSucceeded waits until at least one ReconcileSucceeded event
// on the HCO is observed since the given timestamp.
func waitForReconcileSucceeded(since time.Time) {
	EventuallyWithOffset(1, func() bool {
		for _, event := range findEvents(EventFilter{Reason: "ReconcileSucceeded", Since: since}) {
			if event.Regarding.Name == hcoName {
				return true
			}
		}
		return false
	}, 2*time.Minute, 2*time.Second).Should(BeTrue(),
		"operator must emit at least one ReconcileSucceeded")
}

// exclusionEntryYAML returns a single disabled-resources YAML list entry.
// namespace is optional; omit for cluster-scoped resources.
func exclusionEntryYAML(kind, name, namespace string) string {
	if namespace != "" {
		return fmt.Sprintf("- kind: %s\n  name: %s\n  namespace: %s", kind, name, namespace)
	}
	return fmt.Sprintf("- kind: %s\n  name: %s", kind, name)
}

// --- MachineConfig coalescing test helpers ---

var mcpGVK = schema.GroupVersionKind{
	Group:   "machineconfiguration.openshift.io",
	Version: "v1",
	Kind:    "MachineConfigPool",
}

// createTestMCP creates a MachineConfigPool that selects MachineConfigs carrying
// the "machineconfiguration.openshift.io/role=worker" label (matching the kubelet-perf
// MC) and immediately sets its Updating condition to the requested state.
func createTestMCP(name string) {
	pool := &unstructured.Unstructured{}
	pool.SetGroupVersionKind(mcpGVK)
	pool.SetName(name)
	ExpectWithOffset(1, unstructured.SetNestedMap(pool.Object, map[string]any{
		"machineConfigSelector": map[string]any{
			"matchLabels": map[string]any{
				"machineconfiguration.openshift.io/role": "worker",
			},
		},
	}, "spec")).To(Succeed())
	ExpectWithOffset(1, k8sClient.Create(ctx, pool)).To(Succeed(),
		fmt.Sprintf("should create test MachineConfigPool %s", name))
	setMCPUpdating(name, false)
	// Wait for the manager's MCP informer to propagate the creation watch event
	// into the controller cache before returning. k8sClient.List reads from the
	// API server directly and cannot substitute for this: by the time Create
	// returns the MCP is already in etcd, so a List always succeeds immediately
	// without giving the informer goroutine time to run. On Kind (localhost) the
	// watch event arrives in <10ms; 500ms provides a safe margin against goroutine
	// scheduling delays on loaded CI runners.
	time.Sleep(500 * time.Millisecond)
}

// setMCPUpdating patches the status conditions of a MachineConfigPool so that
// Updating equals the requested state. Updating=True signals the controller to
// release any staged MachineConfig updates for pools that select the same MC.
func setMCPUpdating(name string, updating bool) {
	updatingStatus := "False"
	updatedStatus := "True"
	if updating {
		updatingStatus = "True"
		updatedStatus = "False"
	}
	patch := fmt.Sprintf(
		`{"status":{"conditions":[`+
			`{"type":"Updated","status":%q,"lastTransitionTime":"2026-01-01T00:00:00Z","reason":"test","message":""},`+
			`{"type":"Updating","status":%q,"lastTransitionTime":"2026-01-01T00:00:00Z","reason":"test","message":""},`+
			`{"type":"Degraded","status":"False","lastTransitionTime":"2026-01-01T00:00:00Z","reason":"test","message":""},`+
			`{"type":"RenderDegraded","status":"False","lastTransitionTime":"2026-01-01T00:00:00Z","reason":"test","message":""}]}}`,
		updatedStatus, updatingStatus)
	pool := &unstructured.Unstructured{}
	pool.SetGroupVersionKind(mcpGVK)
	pool.SetName(name)
	ExpectWithOffset(1, k8sClient.Status().Patch(ctx, pool, client.RawPatch(types.MergePatchType, []byte(patch)))).To(Succeed(),
		fmt.Sprintf("should set MachineConfigPool %s Updating=%s", name, updatingStatus))
}

// deleteTestMCP removes a MachineConfigPool created by createTestMCP. Safe when absent.
func deleteTestMCP(name string) {
	pool := &unstructured.Unstructured{}
	pool.SetGroupVersionKind(mcpGVK)
	pool.SetName(name)
	_ = k8sClient.Delete(ctx, pool)
}

// stagingEntry mirrors the machineConfigStage struct written by the operator into
// the staging ConfigMap. It is intentionally a local copy so the e2e package
// does not import internal engine types.
type stagingEntry struct {
	StagedAt      time.Time `json:"stagedAt"`
	DesiredHash   string    `json:"desiredHash"`
	MatchingPools []string  `json:"matchingPools"`
}

// getStagingEntry reads and decodes the staging ConfigMap entry for the given
// MachineConfig name. Returns nil when absent or when the entry cannot be decoded.
func getStagingEntry(mcName string) *stagingEntry {
	cm := &corev1.ConfigMap{}
	if err := k8sClient.Get(ctx, types.NamespacedName{
		Namespace: operatorNamespace,
		Name:      "virt-platform-autopilot-mc-staging",
	}, cm); err != nil {
		return nil
	}
	raw, ok := cm.Data[mcName]
	if !ok {
		return nil
	}
	var entry stagingEntry
	if err := json.Unmarshal([]byte(raw), &entry); err != nil {
		return nil
	}
	return &entry
}

// stagingEntryExists returns a function that reports whether a valid staging
// entry exists for the given MachineConfig name. Suitable for Eventually/Consistently.
func stagingEntryExists(mcName string) func() bool {
	return func() bool {
		return getStagingEntry(mcName) != nil
	}
}

// deleteStagingConfigMap removes the MC staging ConfigMap. Safe when absent.
func deleteStagingConfigMap() {
	cm := &corev1.ConfigMap{}
	cm.SetName("virt-platform-autopilot-mc-staging")
	cm.SetNamespace(operatorNamespace)
	_ = k8sClient.Delete(ctx, cm)
}

// findMCStagedMetric returns the value of the named machineconfig staging gauge
// for the given MachineConfig + pool pair. Returns -1 when absent.
// Pass "kubevirt_autopilot_machineconfig_update_staged" or
// "kubevirt_autopilot_machineconfig_update_staged_since_seconds" as metric.
func findMCStagedMetric(mcName, poolName, metric string) float64 {
	return findMetricValue(metric, map[string]string{
		"machineconfig": mcName,
		"pool":          poolName,
	})
}

// waitForMCComplianceStatus polls until the named MachineConfig reaches the given compliance status.
// Use observability.ComplianceSynced (1.0) or observability.ComplianceDeferred (2.0).
func waitForMCComplianceStatus(mcName string, status float64) {
	EventuallyWithOffset(1, func() float64 {
		return captureAssetMetrics("MachineConfig", mcName, "").ComplianceStatus
	}, 2*timeout, interval).Should(Equal(status),
		fmt.Sprintf("%s should reach compliance_status=%.0f", mcName, status))
}

// findRealWorkerMCPName returns the name of the first MachineConfigPool on the
// cluster whose machineConfigSelector matches the kubelet-perf MC role label.
// Returns "" when no matching pool exists (e.g. Kind without a real MCO).
func findRealWorkerMCPName() string {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(mcpGVK.GroupVersion().WithKind("MachineConfigPoolList"))
	if err := k8sClient.List(ctx, list); err != nil {
		return ""
	}
	for _, pool := range list.Items {
		selector, _, _ := unstructured.NestedMap(pool.Object, "spec", "machineConfigSelector")
		labels, _, _ := unstructured.NestedStringMap(selector, "matchLabels")
		if labels["machineconfiguration.openshift.io/role"] == "worker" {
			return pool.GetName()
		}
	}
	return ""
}

// tamperAllAssetsParallel calls each asset's TamperFn concurrently. GinkgoRecover
// is deferred in each goroutine so assertion failures surface correctly.
func tamperAllAssetsParallel(assets []coalescingAsset) {
	var wg sync.WaitGroup
	for _, asset := range assets {
		wg.Go(func() {
			defer GinkgoRecover()
			asset.TamperFn()
		})
	}
	wg.Wait()
}

// cleanupCoalescingContext removes all test MCPs and the staging ConfigMap, then
// waits for every coalescing asset to return to compliance. Touching the HCO
// triggers a reconcile that restores any tampered spec field.
func cleanupCoalescingContext(pools ...string) {
	for _, name := range pools {
		deleteTestMCP(name)
	}
	touchHCO()
	deleteStagingConfigMap()
	for _, asset := range coalescingAssetsUnderTest {
		waitForMCComplianceStatus(asset.Name, 1.0)
	}
}

// restartOperatorPod deletes the operator pod and waits for a replacement pod
// with a new UID to become Running, then waits for the operator to be healthy.
func restartOperatorPod() {
	By("deleting operator pod to trigger restart")
	operatorPod := getOperatorPod()
	oldUID := operatorPod.UID
	ExpectWithOffset(1, k8sClient.Delete(ctx, operatorPod)).To(Succeed())

	By("waiting for replacement pod with new UID to become Running and Ready")
	EventuallyWithOffset(1, func() bool {
		podList := &corev1.PodList{}
		if err := k8sClient.List(ctx, podList,
			client.InNamespace(operatorNamespace),
			client.MatchingLabels{"app": operatorAppLabel},
		); err != nil {
			return false
		}
		for _, p := range podList.Items {
			if p.UID == oldUID || p.Status.Phase != corev1.PodRunning {
				continue
			}
			for _, cs := range p.Status.ContainerStatuses {
				if (cs.Name == "manager" || len(p.Status.ContainerStatuses) == 1) && cs.Ready {
					return true
				}
			}
		}
		return false
	}, timeout, interval).Should(BeTrue(),
		"replacement operator pod should be Running and Ready after deletion")
	waitForOperatorHealthy()
}

// setRealMCPPaused patches spec.paused on a real MachineConfigPool.
// true prevents MCO from draining nodes; false resumes the rollout.
func setRealMCPPaused(name string, paused bool) {
	pool := &unstructured.Unstructured{}
	pool.SetGroupVersionKind(mcpGVK)
	pool.SetName(name)
	value := "false"
	if paused {
		value = "true"
	}
	ExpectWithOffset(1, k8sClient.Patch(ctx, pool,
		client.RawPatch(types.MergePatchType, []byte(`{"spec":{"paused":`+value+`}}`)))).To(Succeed(),
		fmt.Sprintf("should set MachineConfigPool %s paused=%v", name, paused))
}

// workerMCPHasMachines returns true when the named MachineConfigPool has at least
// one machine assigned. Used to skip tests on compact clusters where the worker pool
// is empty.
func workerMCPHasMachines(name string) bool {
	mcp, err := getUnstructuredResource(mcpGVK, name, "")
	if err != nil {
		return false
	}
	count, _, _ := unstructured.NestedInt64(mcp.Object, "status", "machineCount")
	return count > 0
}

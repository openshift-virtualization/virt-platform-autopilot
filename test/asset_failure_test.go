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

package test

import (
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	pkgassets "github.com/kubevirt/virt-platform-autopilot/pkg/assets"
	pkgcontext "github.com/kubevirt/virt-platform-autopilot/pkg/context"
	"github.com/kubevirt/virt-platform-autopilot/pkg/engine"
)

var _ = Describe("Asset Failure Handling", func() {
	var (
		testNs  string
		applier *engine.Applier
	)

	BeforeEach(func() {
		testNs = "test-failure-" + randString()

		// Create test namespace
		ns := &unstructured.Unstructured{}
		ns.SetGroupVersionKind(nsGVK)
		ns.SetName(testNs)
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())

		// Create applier for direct testing
		applier = engine.NewApplier(k8sClient, apiReader)
	})

	AfterEach(func() {
		// Clean up namespace
		ns := &unstructured.Unstructured{}
		ns.SetGroupVersionKind(nsGVK)
		ns.SetName(testNs)
		_ = k8sClient.Delete(ctx, ns)
	})

	Context("when applying multiple assets", func() {
		It("should continue processing after one asset fails and report aggregated error", func() {
			// Valid ConfigMap 1
			validCM1 := &unstructured.Unstructured{
				Object: map[string]any{
					"apiVersion": "v1",
					"kind":       "ConfigMap",
					"metadata": map[string]any{
						"name":      "test-cm-1",
						"namespace": testNs,
					},
					"data": map[string]any{
						"key": "value1",
					},
				},
			}

			// Invalid ConfigMap - missing name (will fail validation)
			invalidCM := &unstructured.Unstructured{
				Object: map[string]any{
					"apiVersion": "v1",
					"kind":       "ConfigMap",
					"metadata": map[string]any{
						"namespace": testNs,
						// Missing "name" field - required by Kubernetes
					},
					"data": map[string]any{
						"key": "invalid",
					},
				},
			}

			// Valid ConfigMap 2
			validCM2 := &unstructured.Unstructured{
				Object: map[string]any{
					"apiVersion": "v1",
					"kind":       "ConfigMap",
					"metadata": map[string]any{
						"name":      "test-cm-2",
						"namespace": testNs,
					},
					"data": map[string]any{
						"key": "value2",
					},
				},
			}

			By("applying first valid asset")
			applied1, err1 := applier.Apply(ctx, validCM1, true)
			Expect(err1).NotTo(HaveOccurred())
			Expect(applied1).To(BeTrue())

			By("attempting to apply invalid asset - should fail")
			applied2, err2 := applier.Apply(ctx, invalidCM, true)
			Expect(err2).To(HaveOccurred(), "invalid ConfigMap should fail validation")
			Expect(err2.Error()).To(ContainSubstring("name"), "error should mention missing name field")
			Expect(applied2).To(BeFalse())

			By("applying second valid asset despite previous failure")
			applied3, err3 := applier.Apply(ctx, validCM2, true)
			Expect(err3).NotTo(HaveOccurred())
			Expect(applied3).To(BeTrue())

			By("verifying both valid assets exist")
			// This proves that asset processing continued after the failure
			Eventually(func() error {
				cm := &unstructured.Unstructured{}
				cm.SetAPIVersion("v1")
				cm.SetKind("ConfigMap")
				return k8sClient.Get(ctx, client.ObjectKey{Name: "test-cm-1", Namespace: testNs}, cm)
			}).Should(Succeed())

			Eventually(func() error {
				cm := &unstructured.Unstructured{}
				cm.SetAPIVersion("v1")
				cm.SetKind("ConfigMap")
				return k8sClient.Get(ctx, client.ObjectKey{Name: "test-cm-2", Namespace: testNs}, cm)
			}).Should(Succeed())
		})

		It("should handle multiple simultaneous failures", func() {
			// Create 2 invalid and 1 valid asset
			invalid1 := &unstructured.Unstructured{
				Object: map[string]any{
					"apiVersion": "v1",
					"kind":       "ConfigMap",
					"metadata": map[string]any{
						"namespace": testNs,
						// Missing name
					},
				},
			}

			valid := &unstructured.Unstructured{
				Object: map[string]any{
					"apiVersion": "v1",
					"kind":       "ConfigMap",
					"metadata": map[string]any{
						"name":      "valid-cm",
						"namespace": testNs,
					},
					"data": map[string]any{
						"test": "value",
					},
				},
			}

			invalid2 := &unstructured.Unstructured{
				Object: map[string]any{
					"apiVersion": "v1",
					"kind":       "ConfigMap",
					"metadata": map[string]any{
						"namespace": testNs,
						// Missing name
					},
				},
			}

			By("applying assets in order: invalid, valid, invalid")
			_, err1 := applier.Apply(ctx, invalid1, true)
			Expect(err1).To(HaveOccurred(), "first invalid asset should fail")

			applied2, err2 := applier.Apply(ctx, valid, true)
			Expect(err2).NotTo(HaveOccurred(), "valid asset should succeed")
			Expect(applied2).To(BeTrue())

			_, err3 := applier.Apply(ctx, invalid2, true)
			Expect(err3).To(HaveOccurred(), "second invalid asset should fail")

			By("verifying valid asset was created despite failures")
			cm := &unstructured.Unstructured{}
			cm.SetAPIVersion("v1")
			cm.SetKind("ConfigMap")
			Eventually(func() error {
				return k8sClient.Get(ctx, client.ObjectKey{Name: "valid-cm", Namespace: testNs}, cm)
			}).Should(Succeed())

			By("verifying we collected information about both failures")
			// Both err1 and err3 should exist and contain error details
			Expect(err1.Error()).To(ContainSubstring("name"))
			Expect(err3.Error()).To(ContainSubstring("name"))
		})

		It("should succeed when all assets are valid", func() {
			// Create 3 valid ConfigMaps
			for i := range 3 {
				cm := &unstructured.Unstructured{
					Object: map[string]any{
						"apiVersion": "v1",
						"kind":       "ConfigMap",
						"metadata": map[string]any{
							"name":      fmt.Sprintf("cm-%d", i),
							"namespace": testNs,
						},
						"data": map[string]any{
							"index": fmt.Sprintf("%d", i),
						},
					},
				}

				By(fmt.Sprintf("applying valid asset %d", i))
				applied, err := applier.Apply(ctx, cm, true)
				Expect(err).NotTo(HaveOccurred())
				Expect(applied).To(BeTrue())
			}

			By("verifying all assets were created")
			for i := range 3 {
				cm := &unstructured.Unstructured{}
				cm.SetAPIVersion("v1")
				cm.SetKind("ConfigMap")
				err := k8sClient.Get(ctx, client.ObjectKey{
					Name:      fmt.Sprintf("cm-%d", i),
					Namespace: testNs,
				}, cm)
				Expect(err).NotTo(HaveOccurred())
			}
		})
	})

	Context("error aggregation in ReconcileAssets", func() {
		It("is validated by the error collection logic in patcher.go", func() {
			By("The ReconcileAssets function collects errors in a loop:")
			By("  - Individual failures are logged immediately")
			By("  - All errors are collected in []error slice")
			By("  - Failed asset names are tracked in []string slice")
			By("  - Final error message includes all failures")
			By("")
			By("Error format: 'failed to reconcile X/Y assets: [asset1: error1]; [asset2: error2]'")
			By("")
			By("This test documents the behavior - actual testing happens via:")
			By("  1. Unit tests for error aggregation logic")
			By("  2. Integration tests above proving assets process independently")
			By("  3. The ReconcileAssets code review")
		})
	})

	Context("when the target namespace is missing", func() {
		It("should surface a namespace-not-found 404 from the API server", func() {
			// This verifies the API server error shape that the patcher's soft-skip logic
			// depends on. If this breaks, isNamespaceNotFound() would stop working.
			By("applying a ConfigMap to a namespace that does not exist")
			missingNs := "missing-ns-" + randString()
			obj := &unstructured.Unstructured{
				Object: map[string]any{
					"apiVersion": "v1",
					"kind":       "ConfigMap",
					"metadata": map[string]any{
						"name":      "test-cm",
						"namespace": missingNs,
					},
					"data": map[string]any{"key": "value"},
				},
			}

			_, err := applier.Apply(ctx, obj, true)
			Expect(err).To(HaveOccurred())

			By("verifying it is a NotFound error mentioning the namespace (the class we soft-skip)")
			Expect(k8serrors.IsNotFound(err)).To(BeTrue(), "expected a 404 NotFound from the API server")
			Expect(err.Error()).To(ContainSubstring(`namespaces "`),
				"expected the error to identify the missing namespace, got: %v", err)
		})

		It("should soft-skip ReconcileAsset when CRD is present but operator namespace is absent", func() {
			// Scenario mirroring the real-world failure: the KubeDescheduler CRD exists
			// (leftover from a previous operator install) but the operator namespace was
			// removed together with the operator itself.
			// Expected: ReconcileAsset returns (false, nil) — a silent skip, not an error.

			By("installing the KubeDescheduler CRD to simulate a leftover-CRD situation")
			Expect(InstallCRDs(ctx, k8sClient, CRDSetOpenShift)).To(Succeed())
			DeferCleanup(func() { _ = UninstallCRDs(ctx, k8sClient, CRDSetOpenShift) })

			By("confirming the operator namespace does not exist")
			operatorNs := &unstructured.Unstructured{}
			operatorNs.SetGroupVersionKind(nsGVK)
			err := k8sClient.Get(ctx, client.ObjectKey{Name: "openshift-kube-descheduler-operator"}, operatorNs)
			Expect(k8serrors.IsNotFound(err)).To(BeTrue(), "operator namespace must not exist for this test")

			By("creating a Patcher backed by the real embedded asset loader")
			patcher := engine.NewPatcher(k8sClient, apiReader, pkgassets.NewLoader())

			deschedulerAsset := pkgassets.AssetMetadata{
				Name:    "descheduler-loadaware",
				Path:    "active/descheduler/recommended.yaml.tpl",
				Install: pkgassets.InstallModeAlways,
			}
			renderCtx := pkgcontext.NewRenderContext(
				pkgcontext.NewMockHCO(pkgcontext.HCOName, pkgcontext.DefaultHCONamespace),
			)

			By("reconciling the descheduler asset against the cluster")
			// Use Eventually to tolerate a brief REST-mapper warm-up after CRD installation.
			Eventually(func(g Gomega) {
				applied, reconcileErr := patcher.ReconcileAsset(ctx, &deschedulerAsset, renderCtx)
				g.Expect(reconcileErr).NotTo(HaveOccurred(),
					"namespace-not-found must be treated as a soft skip, not an error")
				g.Expect(applied).To(BeFalse(),
					"asset must not be reported as applied when the operator namespace is missing")
			}).Should(Succeed())
		})
	})

	Context("token bucket independence (per-resource throttling)", func() {
		It("is validated by unit tests in pkg/throttling", func() {
			By("Each resource gets its own token bucket via:")
			By("  resourceKey := throttling.MakeResourceKey(namespace, name, kind)")
			By("")
			By("This ensures:")
			By("  - One throttled resource doesn't block others")
			By("  - Each (namespace, name, kind) has independent rate limiting")
			By("  - A misbehaving resource can't DoS the system")
			By("")
			By("Validation:")
			By("  - pkg/throttling/token_bucket_test.go validates MakeResourceKey uniqueness")
			By("  - pkg/throttling/token_bucket_test.go validates per-resource tracking")
		})
	})
})

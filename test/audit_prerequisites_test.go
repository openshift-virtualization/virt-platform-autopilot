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
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/kubevirt/virt-platform-autopilot/pkg/assets"
	"github.com/kubevirt/virt-platform-autopilot/pkg/audit"
	pkgcontext "github.com/kubevirt/virt-platform-autopilot/pkg/context"
	"github.com/kubevirt/virt-platform-autopilot/pkg/engine"
)

var _ = Describe("Audit prerequisite discovery lifecycle", func() {
	It("rediscovers unlabeled logging after delayed API installation, changes and removal", func() {
		// Isolate fixed logging namespaces and CRD discovery from the shared suite.
		loggingEnv := &envtest.Environment{}
		loggingConfig, err := loggingEnv.Start()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(loggingEnv.Stop()).To(Succeed()) })
		loggingClient, err := client.New(loggingConfig, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		result, err := audit.Discover(ctx, loggingClient)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.State).To(Equal(audit.Missing))

		// This minimal Loki schema tests API lifecycle, not Loki admission policy.
		preserve := true
		lokiCRD := &apiextensionsv1.CustomResourceDefinition{
			Name: "lokistacks.loki.grafana.com",
			Spec: apiextensionsv1.CustomResourceDefinitionSpec{
				Group: "loki.grafana.com",
				Names: apiextensionsv1.CustomResourceDefinitionNames{
					Plural: "lokistacks", Singular: "lokistack", Kind: "LokiStack", ListKind: "LokiStackList",
				},
				Scope: apiextensionsv1.NamespaceScoped,
				Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
					Name: "v1", Served: true, Storage: true,
					Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
						Type: "object",
						Properties: map[string]apiextensionsv1.JSONSchemaProps{
							"spec":   {Type: "object", XPreserveUnknownFields: &preserve},
							"status": {Type: "object", XPreserveUnknownFields: &preserve},
						},
					}},
					Subresources: &apiextensionsv1.CustomResourceSubresources{Status: &apiextensionsv1.CustomResourceSubresourceStatus{}},
				}},
			},
		}
		crdOptions := envtest.CRDInstallOptions{
			CRDs:               []*apiextensionsv1.CustomResourceDefinition{lokiCRD},
			Paths:              []string{filepath.Join("crds", "observability", "observability.openshift.io_clusterlogforwarders.yaml")},
			ErrorIfPathMissing: true,
		}
		_, err = envtest.InstallCRDs(loggingConfig, crdOptions)
		Expect(err).NotTo(HaveOccurred())

		namespace := &corev1.Namespace{Name: "openshift-logging"}
		Expect(loggingClient.Create(ctx, namespace)).To(Succeed())
		stack := &unstructured.Unstructured{}
		stack.SetGroupVersionKind(schema.GroupVersionKind{Group: "loki.grafana.com", Version: "v1", Kind: "LokiStack"})
		stack.SetName("logging-loki")
		stack.SetNamespace(namespace.Name)
		Expect(unstructured.SetNestedField(stack.Object, "openshift-logging", "spec", "tenants", "mode")).To(Succeed())
		Expect(loggingClient.Create(ctx, stack)).To(Succeed())

		loader := assets.NewLoader()
		registry, err := assets.NewRegistry(loader)
		Expect(err).NotTo(HaveOccurred())
		asset, err := registry.GetAsset("logging-collector")
		Expect(err).NotTo(HaveOccurred())
		renderer := engine.NewRenderer(loader)
		renderer.SetClient(loggingClient)
		hco := pkgcontext.NewMockHCO("hco", "openshift-cnv")
		hco.SetAnnotations(map[string]string{"platform.kubevirt.io/enable-audit-logging": "true"})
		forwarder, err := renderer.RenderAsset(asset, pkgcontext.NewRenderContext(hco))
		Expect(err).NotTo(HaveOccurred())
		forwarder.SetLabels(nil)
		Expect(loggingClient.Create(ctx, forwarder)).To(Succeed())

		result, err = audit.Discover(ctx, loggingClient)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.State).To(Equal(audit.Pending))
		Expect(result.Configuration).To(BeNil())

		conditions := []any{
			map[string]any{"type": "observability.openshift.io/Valid", "status": "True", "observedGeneration": forwarder.GetGeneration(), "reason": "ValidationSuccess", "message": "", "lastTransitionTime": "2026-01-01T00:00:00Z"},
			map[string]any{"type": "observability.openshift.io/Authorized", "status": "True", "observedGeneration": forwarder.GetGeneration(), "reason": "ClusterRolesExist", "message": "", "lastTransitionTime": "2026-01-01T00:00:00Z"},
		}
		Expect(unstructured.SetNestedSlice(forwarder.Object, conditions, "status", "conditions")).To(Succeed())
		Expect(loggingClient.Status().Update(ctx, forwarder)).To(Succeed())
		result, err = audit.Discover(ctx, loggingClient)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.State).To(Equal(audit.Configured))
		Expect(result.Configuration.Stack.Name).To(Equal("logging-loki"))
		Expect(result.Configuration.DataModel).To(Equal("Otel"))
		Expect(result.RolloutReady).To(BeFalse(), "configuration is not operand readiness")

		pipelines, _, err := unstructured.NestedSlice(forwarder.Object, "spec", "pipelines")
		Expect(err).NotTo(HaveOccurred())
		var withoutAudit []any
		for _, pipeline := range pipelines {
			if pipeline.(map[string]any)["name"] != "audit-logs" {
				withoutAudit = append(withoutAudit, pipeline)
			}
		}
		Expect(unstructured.SetNestedSlice(forwarder.Object, withoutAudit, "spec", "pipelines")).To(Succeed())
		Expect(loggingClient.Update(ctx, forwarder)).To(Succeed())
		result, err = audit.Discover(ctx, loggingClient)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.State).To(Equal(audit.Missing))
		Expect(result.Configuration).To(BeNil())

		Expect(unstructured.SetNestedSlice(forwarder.Object, pipelines, "spec", "pipelines")).To(Succeed())
		Expect(loggingClient.Update(ctx, forwarder)).To(Succeed())
		result, err = audit.Discover(ctx, loggingClient)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.State).To(Equal(audit.Pending), "restored configuration needs current-generation validation")
		for _, condition := range conditions {
			condition.(map[string]any)["observedGeneration"] = forwarder.GetGeneration()
		}
		Expect(unstructured.SetNestedSlice(forwarder.Object, conditions, "status", "conditions")).To(Succeed())
		Expect(loggingClient.Status().Update(ctx, forwarder)).To(Succeed())

		Expect(unstructured.SetNestedField(stack.Object, "static", "spec", "tenants", "mode")).To(Succeed())
		Expect(loggingClient.Update(ctx, stack)).To(Succeed())
		result, err = audit.Discover(ctx, loggingClient)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.State).To(Equal(audit.Incompatible))
		Expect(result.Configuration).To(BeNil())

		Expect(loggingClient.Delete(ctx, stack)).To(Succeed())
		result, err = audit.Discover(ctx, loggingClient)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.State).To(Equal(audit.Pending))
		Expect(result.Configuration).To(BeNil())

		Expect(loggingClient.Delete(ctx, forwarder)).To(Succeed())
		result, err = audit.Discover(ctx, loggingClient)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.State).To(Equal(audit.Missing))

		Expect(envtest.UninstallCRDs(loggingConfig, crdOptions)).To(Succeed())
		result, err = audit.Discover(ctx, loggingClient)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.State).To(Equal(audit.Missing))
	})
})

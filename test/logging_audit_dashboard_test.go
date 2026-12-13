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
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/kubevirt/virt-platform-autopilot/pkg/assets"
	pkgcontext "github.com/kubevirt/virt-platform-autopilot/pkg/context"
	"github.com/kubevirt/virt-platform-autopilot/pkg/engine"
)

var _ = Describe("Audit dashboard API compatibility", func() {
	It("selects Otel using the installed logging schema and applies the forwarder", func() {
		Expect(apiextensionsv1.AddToScheme(k8sClient.Scheme())).To(Succeed())
		crdOptions := envtest.CRDInstallOptions{
			Paths:              []string{filepath.Join("crds", "observability", "observability.openshift.io_clusterlogforwarders.yaml")},
			ErrorIfPathMissing: true,
		}
		_, err := envtest.InstallCRDs(cfg, crdOptions)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			Expect(envtest.UninstallCRDs(cfg, crdOptions)).To(Succeed())
		})
		ns := &unstructured.Unstructured{}
		ns.SetGroupVersionKind(nsGVK)
		ns.SetName("openshift-logging")
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		DeferCleanup(func() {
			Expect(k8sClient.Delete(ctx, ns)).To(Succeed())
		})

		loader := assets.NewLoader()
		registry, err := assets.NewRegistry(loader)
		Expect(err).NotTo(HaveOccurred())
		asset, err := registry.GetAsset("logging-collector")
		Expect(err).NotTo(HaveOccurred())
		renderer := engine.NewRenderer(loader)
		renderer.SetClient(k8sClient)
		hco := pkgcontext.NewMockHCO("hco", "openshift-cnv")
		hco.SetAnnotations(map[string]string{
			"platform.kubevirt.io/enable-logging":       "true",
			"platform.kubevirt.io/enable-audit-logging": "true",
		})
		forwarder, err := renderer.RenderAsset(asset, pkgcontext.NewRenderContext(hco))
		Expect(err).NotTo(HaveOccurred())
		Expect(forwarder).NotTo(BeNil())
		Expect(forwarder.GetAnnotations()).To(HaveKeyWithValue("observability.openshift.io/tech-preview-otlp-output", "enabled"))
		outputs, found, err := unstructured.NestedSlice(forwarder.Object, "spec", "outputs")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		Expect(outputs).To(HaveLen(2))
		dataModel, found, err := unstructured.NestedString(outputs[1].(map[string]any), "lokiStack", "dataModel")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		Expect(dataModel).To(Equal("Otel"))
		_, err = engine.NewApplier(k8sClient, apiReader).Apply(ctx, forwarder, true)
		Expect(err).NotTo(HaveOccurred())
	})

	It("renders without logging APIs and applies schema-valid Perses resources", func() {
		loader := assets.NewLoader()
		registry, err := assets.NewRegistry(loader)
		Expect(err).NotTo(HaveOccurred())
		dashboardAsset, err := registry.GetAsset("logging-audit-dashboard")
		Expect(err).NotTo(HaveOccurred())
		datasourceAsset, err := registry.GetAsset("logging-audit-datasource")
		Expect(err).NotTo(HaveOccurred())
		renderer := engine.NewRenderer(loader)
		renderer.SetClient(k8sClient)
		hco := pkgcontext.NewMockHCO("hco", "audit-dashboard-"+randString())
		hco.SetAnnotations(map[string]string{
			"platform.kubevirt.io/enable-logging":       "true",
			"platform.kubevirt.io/enable-audit-logging": "true",
		})
		renderCtx := pkgcontext.NewRenderContext(hco)

		By("rendering the dashboard without logging operators or readiness checks")
		stack := &unstructured.Unstructured{}
		stack.SetAPIVersion("loki.grafana.com/v1")
		stack.SetKind("LokiStack")
		err = k8sClient.Get(ctx, client.ObjectKey{Namespace: "openshift-logging", Name: "logging-loki"}, stack)
		Expect(meta.IsNoMatchError(err)).To(BeTrue())
		dashboard, err := renderer.RenderAsset(dashboardAsset, renderCtx)
		Expect(err).NotTo(HaveOccurred())
		Expect(dashboard).NotTo(BeNil())

		By("installing only the actual Perses dashboard and datasource CRDs")
		crdOptions := envtest.CRDInstallOptions{
			Paths: []string{
				filepath.Join("crds", "observability", "perses.dev_persesdashboards.yaml"),
				filepath.Join("crds", "observability", "perses.dev_persesdatasources.yaml"),
			},
			ErrorIfPathMissing: true,
		}
		_, err = envtest.InstallCRDs(cfg, crdOptions)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			Expect(envtest.UninstallCRDs(cfg, crdOptions)).To(Succeed())
		})
		ns := &unstructured.Unstructured{}
		ns.SetGroupVersionKind(nsGVK)
		ns.SetName(hco.GetNamespace())
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		DeferCleanup(func() {
			Expect(k8sClient.Delete(ctx, ns)).To(Succeed())
		})

		By("validating the complete dashboard and TLS datasource against the API server")
		datasource, err := renderer.RenderAsset(datasourceAsset, renderCtx)
		Expect(err).NotTo(HaveOccurred())
		Expect(datasource).NotTo(BeNil())
		applier := engine.NewApplier(k8sClient, apiReader)
		for _, object := range []*unstructured.Unstructured{datasource, dashboard} {
			desiredSpec := object.DeepCopy().Object["spec"]
			_, err := applier.Apply(ctx, object, true)
			Expect(err).NotTo(HaveOccurred())
			stored := object.DeepCopy()
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(object), stored)).To(Succeed())
			Expect(stored.Object["spec"]).To(Equal(desiredSpec))
			_, err = applier.Apply(ctx, object.DeepCopy(), true)
			Expect(err).NotTo(HaveOccurred())
		}
	})
})

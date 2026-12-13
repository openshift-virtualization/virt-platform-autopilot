package engine

import (
	"context"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/kubevirt/virt-platform-autopilot/pkg/assets"
	pkgcontext "github.com/kubevirt/virt-platform-autopilot/pkg/context"
)

func auditTestContext() *pkgcontext.RenderContext {
	hco := &unstructured.Unstructured{}
	hco.SetNamespace("custom-cnv")
	hco.SetAnnotations(map[string]string{
		"platform.kubevirt.io/enable-logging":       "true",
		"platform.kubevirt.io/enable-audit-logging": "true",
	})
	return &pkgcontext.RenderContext{HCO: hco}
}

func auditTestSet(t *testing.T, object *unstructured.Unstructured, value any, path ...string) {
	t.Helper()
	if err := unstructured.SetNestedField(object.Object, value, path...); err != nil {
		t.Fatal(err)
	}
}

func auditTestRender(t *testing.T, name string, reader client.Reader, ctx *pkgcontext.RenderContext) (*unstructured.Unstructured, error) {
	t.Helper()
	loader := assets.NewLoader()
	registry, err := assets.NewRegistry(loader)
	if err != nil {
		t.Fatal(err)
	}
	asset, err := registry.GetAsset(name)
	if err != nil {
		t.Fatal(err)
	}
	if asset.RequiredCRD == "" {
		t.Fatalf("%s must retain automatic CRD detection", name)
	}
	renderer := NewRenderer(loader)
	renderer.SetClient(reader)
	return renderer.RenderAsset(asset, ctx)
}

func TestAuditDashboardDoesNotReadLoggingState(t *testing.T) {
	for _, tt := range []struct {
		name   string
		reader client.Reader
	}{
		{name: "offline"},
		{name: "logging objects absent", reader: fake.NewClientBuilder().Build()},
		{name: "logging reads forbidden", reader: loggingFailingReader{Reader: fake.NewClientBuilder().Build(), operation: "get"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dashboard, err := auditTestRender(t, "logging-audit-dashboard", tt.reader, auditTestContext())
			if err != nil {
				t.Fatal(err)
			}
			if dashboard == nil {
				t.Fatal("dashboard must render without querying logging state")
			}
			auditTestCheckDashboard(t, dashboard)
		})
	}
}

func auditTestCheckDashboard(t *testing.T, dashboard *unstructured.Unstructured) {
	t.Helper()
	if dashboard.GetNamespace() != "custom-cnv" || dashboard.GetName() != "ocp-audit-log-viewer" {
		t.Fatalf("unexpected dashboard identity: %s/%s", dashboard.GetNamespace(), dashboard.GetName())
	}
	content, err := dashboard.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"LokiLogQuery", "LokiLogQLVariable", "loki-audit", "{{.user_username}}", "${exclude_sa}"} {
		if !strings.Contains(string(content), expected) {
			t.Errorf("rendered dashboard lost %q", expected)
		}
	}
	if strings.Contains(string(content), "loki-datasource") {
		t.Error("upstream datasource reference was not replaced")
	}
}

func TestAuditDashboardResourceVariable(t *testing.T) {
	dashboard, err := auditTestRender(t, "logging-audit-dashboard", nil, auditTestContext())
	if err != nil {
		t.Fatal(err)
	}
	if dashboard == nil {
		t.Fatal("expected audit dashboard to render")
	}
	variables, _, err := unstructured.NestedSlice(dashboard.Object, "spec", "config", "variables")
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range variables {
		variable := item.(map[string]any)
		if dig("spec", "name", "", variable) != "resource" {
			continue
		}
		want := `count by (objectRef_resource) (count_over_time({log_type="audit", openshift_log_source="kubeAPI"} | json objectRef_resource="objectRef.resource" [1h]))`
		if got := dig("spec", "plugin", "spec", "expr", "", variable); got != want {
			t.Errorf("resource query = %q, want %q", got, want)
		}
		return
	}
	t.Fatal("resource variable not found")
}

func TestAuditOTLPRouting(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := apiextensionsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name               string
		supported, enabled bool
		wantOTLPAnnotation string
	}{
		{name: "separate OTLP audit output", supported: true, enabled: true, wantOTLPAnnotation: "enabled"},
		{name: "legacy logging API", enabled: true},
		{name: "audit opt-in still required", supported: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			openapi := &unstructured.Unstructured{Object: map[string]any{}}
			enums := []any{"Viaq"}
			if tt.supported {
				enums = append(enums, "Otel")
			}
			auditTestSet(t, openapi, "object", "type")
			auditTestSet(t, openapi, "array", "properties", "spec", "properties", "outputs", "type")
			auditTestSet(t, openapi, enums, "properties", "spec", "properties", "outputs", "items", "properties", "lokiStack", "properties", "dataModel", "enum")
			crd := &apiextensionsv1.CustomResourceDefinition{}
			crd.Name = "clusterlogforwarders.observability.openshift.io"
			validation := &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{}}
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(openapi.Object, validation.OpenAPIV3Schema); err != nil {
				t.Fatal(err)
			}
			crd.Spec.Versions = []apiextensionsv1.CustomResourceDefinitionVersion{{Name: "v1", Storage: true, Schema: validation}}
			ctx := auditTestContext()
			if !tt.enabled {
				ctx.HCO.SetAnnotations(nil)
			}
			reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(crd).Build()
			forwarder, err := auditTestRender(t, "logging-collector", reader, ctx)
			if err != nil {
				t.Fatal(err)
			}
			if got, present := forwarder.GetAnnotations()["observability.openshift.io/tech-preview-otlp-output"]; got != tt.wantOTLPAnnotation || present != (tt.wantOTLPAnnotation != "") {
				t.Errorf("OTLP annotation = %q (present=%t), want %q (present=%t)", got, present, tt.wantOTLPAnnotation, tt.wantOTLPAnnotation != "")
			}
			auditTestCheckRouting(t, forwarder, tt.enabled, tt.supported && tt.enabled)
		})
	}
}

func auditTestCheckRouting(t *testing.T, forwarder *unstructured.Unstructured, auditEnabled, otel bool) {
	t.Helper()
	outputs, _, err := unstructured.NestedSlice(forwarder.Object, "spec", "outputs")
	if err != nil {
		t.Fatal(err)
	}
	wantOutputs := 1
	auditOutput := "default-lokistack"
	if otel {
		wantOutputs = 2
		auditOutput = "audit-lokistack"
	}
	if len(outputs) != wantOutputs {
		t.Fatalf("outputs = %d, want %d", len(outputs), wantOutputs)
	}
	if otel && dig("lokiStack", "dataModel", "", outputs[1].(map[string]any)) != "Otel" {
		t.Error("audit output must explicitly select Otel")
	}
	if dig("lokiStack", "dataModel", "", outputs[0].(map[string]any)) != "" {
		t.Error("application/infrastructure data model was changed")
	}
	pipelines, _, err := unstructured.NestedSlice(forwarder.Object, "spec", "pipelines")
	if err != nil {
		t.Fatal(err)
	}
	wantPipelines := 2
	if auditEnabled {
		wantPipelines++
	}
	if len(pipelines) != wantPipelines {
		t.Fatalf("pipelines = %d, want %d", len(pipelines), wantPipelines)
	}
	for _, item := range pipelines {
		pipeline := item.(map[string]any)
		want := "default-lokistack"
		if pipeline["name"] == "audit-logs" {
			want = auditOutput
		}
		outputRefs := pipeline["outputRefs"].([]any)
		if len(outputRefs) != 1 || outputRefs[0] != want {
			t.Errorf("pipeline %s output refs = %v, want [%s]", pipeline["name"], outputRefs, want)
		}
	}
}

func TestAuditDatasource(t *testing.T) {
	datasource, err := auditTestRender(t, "logging-audit-datasource", nil, auditTestContext())
	if err != nil {
		t.Fatal(err)
	}
	if datasource.GetNamespace() != "custom-cnv" || datasource.GetName() != "loki-audit" {
		t.Fatalf("unexpected datasource identity: %s/%s", datasource.GetNamespace(), datasource.GetName())
	}
	for _, tt := range []struct {
		path []string
		want string
	}{
		{[]string{"spec", "config", "plugin", "kind"}, "LokiDatasource"},
		{[]string{"spec", "config", "plugin", "spec", "proxy", "spec", "url"}, "https://logging-loki-gateway-http.openshift-logging.svc.cluster.local:8080/api/logs/v1/audit"},
		{[]string{"spec", "config", "plugin", "spec", "proxy", "spec", "headers", "X-Scope-OrgID"}, "audit"},
		{[]string{"spec", "config", "plugin", "spec", "proxy", "spec", "secret"}, "loki-audit-secret"},
		{[]string{"spec", "client", "tls", "caCert", "certPath"}, "/ca/service-ca.crt"},
	} {
		got, _, err := unstructured.NestedString(datasource.Object, tt.path...)
		if err != nil || got != tt.want {
			t.Errorf("%v = %q, error = %v; want %q", tt.path, got, err, tt.want)
		}
	}
	isDefault, found, err := unstructured.NestedBool(datasource.Object, "spec", "config", "default")
	if err != nil || !found || isDefault {
		t.Error("audit datasource must explicitly declare default: false")
	}
	if dig("spec", "client", "tls", "enable", false, datasource.Object) != true {
		t.Error("datasource must configure the operator-generated TLS secret")
	}
}

func TestAuditDashboardIdentityAndOptOut(t *testing.T) {
	loader := assets.NewLoader()
	registry, err := assets.NewRegistry(loader)
	if err != nil {
		t.Fatal(err)
	}
	asset, err := registry.GetAsset("logging-audit-dashboard")
	if err != nil {
		t.Fatal(err)
	}
	reader := fake.NewClientBuilder().Build()
	failing := loggingFailingReader{Reader: reader, operation: "get"}
	renderer := NewRenderer(loader)
	renderer.SetClient(failing)
	ctx := auditTestContext()
	identity := renderer.RenderAssetIdentity(asset, ctx)
	if identity == nil || identity.GetKind() != "PersesDashboard" || identity.GetName() != "ocp-audit-log-viewer" || identity.GetNamespace() != "custom-cnv" {
		t.Fatalf("identity-only rendering must not depend on logging APIs: %v", identity)
	}
	annotations := ctx.HCO.GetAnnotations()
	annotations[DisabledResourcesAnnotation] = "- kind: PersesDashboard\n  namespace: custom-cnv\n  name: ocp-audit-log-viewer"
	ctx.HCO.SetAnnotations(annotations)
	patcher := NewPatcher(reader, reader, loader)
	patcher.renderer.SetClient(failing)
	applied, err := patcher.ReconcileAsset(context.Background(), asset, ctx)
	if err != nil || applied {
		t.Fatalf("excluded dashboard must not fail due to unreadable logging APIs: applied=%t, error=%v", applied, err)
	}
	live := identity.DeepCopy()
	live.SetGroupVersionKind(schema.GroupVersionKind{Group: "perses.dev", Version: "v1alpha2", Kind: "PersesDashboard"})
	live.SetAnnotations(map[string]string{"platform.kubevirt.io/mode": "unmanaged"})
	unmanagedReader := fake.NewClientBuilder().WithObjects(live).Build()
	patcher = NewPatcher(unmanagedReader, unmanagedReader, loader)
	patcher.renderer.SetClient(failing)
	ctx = auditTestContext()
	applied, err = patcher.ReconcileAsset(context.Background(), asset, ctx)
	if err != nil || applied {
		t.Fatalf("unmanaged dashboard must not fail due to unreadable logging APIs: applied=%t, error=%v", applied, err)
	}
}

func TestAuditAssetsRequireBothOptIns(t *testing.T) {
	registry, err := assets.NewRegistry(assets.NewLoader())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"logging-audit-dashboard", "logging-audit-datasource"} {
		asset, err := registry.GetAsset(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, logging := range []string{"false", "true"} {
			for _, audit := range []string{"false", "true"} {
				evaluator := &assets.DefaultConditionEvaluator{Annotations: map[string]string{
					"platform.kubevirt.io/enable-logging": logging, "platform.kubevirt.io/enable-audit-logging": audit,
				}}
				got, err := registry.ShouldApply(context.Background(), asset, evaluator)
				if err != nil || got != (logging == "true" && audit == "true") {
					t.Fatalf("%s logging=%s audit=%s: applies=%t, error=%v", name, logging, audit, got, err)
				}
			}
		}
	}
}

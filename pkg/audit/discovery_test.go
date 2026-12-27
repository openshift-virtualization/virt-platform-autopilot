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

package audit

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

func discoveryFixtures(t *testing.T) (unstructured.Unstructured, unstructured.Unstructured) {
	t.Helper()
	stack := unstructured.Unstructured{}
	require.NoError(t, yaml.Unmarshal([]byte(`
apiVersion: loki.grafana.com/v1
kind: LokiStack
metadata:
  name: manual-stack
  namespace: openshift-logging
  generation: 2
spec:
  tenants:
    mode: openshift-logging
status:
  conditions:
    - type: Ready
      status: "True"
      observedGeneration: 2
`), &stack))
	forwarder := unstructured.Unstructured{}
	require.NoError(t, yaml.Unmarshal([]byte(`
apiVersion: observability.openshift.io/v1
kind: ClusterLogForwarder
metadata:
  name: manual-forwarder
  namespace: openshift-logging
  generation: 3
spec:
  outputs:
    - name: local-loki
      type: lokiStack
      lokiStack:
        target:
          name: manual-stack
          namespace: openshift-logging
      tls:
        ca:
          configMapName: openshift-service-ca.crt
          key: service-ca.crt
  pipelines:
    - name: audit
      inputRefs: [audit]
      outputRefs: [local-loki]
status:
  conditions:
    - type: observability.openshift.io/Valid
      status: "True"
      observedGeneration: 3
    - type: observability.openshift.io/Authorized
      status: "True"
      observedGeneration: 3
    - type: Ready
      status: "True"
      observedGeneration: 3
`), &forwarder))
	return stack, forwarder
}

func TestEvaluate(t *testing.T) {
	tests := []struct {
		name         string
		change       func(*testing.T, *unstructured.Unstructured, *unstructured.Unstructured)
		changeOutput func(*testing.T, map[string]any)
		state        State
		ready        bool
		dataModel    string
	}{
		{name: "administrator-managed logging needs no autopilot labels or annotations", state: Configured, ready: true},
		{
			name: "explicit Viaq data model",
			changeOutput: func(t *testing.T, output map[string]any) {
				require.NoError(t, unstructured.SetNestedField(output, "Viaq", "lokiStack", "dataModel"))
			},
			state: Configured, ready: true,
		},
		{
			name: "Otel data model",
			changeOutput: func(t *testing.T, output map[string]any) {
				require.NoError(t, unstructured.SetNestedField(output, "Otel", "lokiStack", "dataModel"))
			},
			state: Configured, ready: true, dataModel: "Otel",
		},
		{
			name: "unsupported data model",
			changeOutput: func(t *testing.T, output map[string]any) {
				require.NoError(t, unstructured.SetNestedField(output, "future-model", "lokiStack", "dataModel"))
			},
			state: Incompatible,
		},
		{
			name: "cross-namespace target",
			changeOutput: func(t *testing.T, output map[string]any) {
				require.NoError(t, unstructured.SetNestedField(output, "other-namespace", "lokiStack", "target", "namespace"))
			},
			state: Incompatible,
		},
		{
			name: "unverified TLS",
			changeOutput: func(t *testing.T, output map[string]any) {
				require.NoError(t, unstructured.SetNestedField(output, true, "tls", "insecureSkipVerify"))
			},
			state: Incompatible,
		},
		{
			name: "custom trust source",
			changeOutput: func(t *testing.T, output map[string]any) {
				require.NoError(t, unstructured.SetNestedField(output, "custom-ca", "tls", "ca", "configMapName"))
			},
			state: Incompatible,
		},
		{
			name: "unsupported audit output",
			changeOutput: func(t *testing.T, output map[string]any) {
				require.NoError(t, unstructured.SetNestedField(output, "http", "type"))
			},
			state: Incompatible,
		},
		{
			name: "logging without an audit pipeline",
			change: func(t *testing.T, _, f *unstructured.Unstructured) {
				set(t, f, []any{}, "spec", "pipelines")
			},
			state: Missing,
		},
		{
			name: "an unused audit output does not prove collection",
			change: func(t *testing.T, _, f *unstructured.Unstructured) {
				set(t, f, []any{map[string]any{"inputRefs": []any{"infrastructure"}, "outputRefs": []any{"local-loki"}}}, "spec", "pipelines")
			},
			state: Missing,
		},
		{
			name: "custom kube API audit input",
			change: func(t *testing.T, _, f *unstructured.Unstructured) {
				set(t, f, []any{map[string]any{"name": "kube-audit", "type": "audit", "audit": map[string]any{"sources": []any{"kubeAPI"}}}}, "spec", "inputs")
				set(t, f, []any{map[string]any{"inputRefs": []any{"kube-audit"}, "outputRefs": []any{"local-loki"}}}, "spec", "pipelines")
			},
			state: Configured, ready: true,
		},
		{
			name: "auditd-only input is not Kubernetes audit collection",
			change: func(t *testing.T, _, f *unstructured.Unstructured) {
				set(t, f, []any{map[string]any{"name": "os-audit", "type": "audit", "audit": map[string]any{"sources": []any{"auditd"}}}}, "spec", "inputs")
				set(t, f, []any{map[string]any{"inputRefs": []any{"os-audit"}, "outputRefs": []any{"local-loki"}}}, "spec", "pipelines")
			},
			state: Missing,
		},
		{
			name: "incompatible tenant mode",
			change: func(t *testing.T, s, _ *unstructured.Unstructured) {
				set(t, s, "static", "spec", "tenants", "mode")
			},
			state: Incompatible,
		},
		{
			name: "custom gateway certificate is not assumed to use service CA trust",
			change: func(t *testing.T, s, _ *unstructured.Unstructured) {
				set(t, s, map[string]any{"secretName": "custom-tls"}, "spec", "tenants", "gateway", "tls")
			},
			state: Incompatible,
		},
		{
			name: "logging operator has not validated configuration",
			change: func(t *testing.T, _, f *unstructured.Unstructured) {
				set(t, f, []any{}, "status", "conditions")
			},
			state: Pending,
		},
		{
			name: "previous-generation authorization is not current",
			change: func(_ *testing.T, _, f *unstructured.Unstructured) {
				f.SetGeneration(4)
			},
			state: Pending,
		},
		{
			name: "logging operator rejects collector permissions",
			change: func(t *testing.T, _, f *unstructured.Unstructured) {
				set(t, f, []any{
					map[string]any{"type": "observability.openshift.io/Valid", "status": "True", "observedGeneration": int64(3)},
					map[string]any{"type": "observability.openshift.io/Authorized", "status": "False", "observedGeneration": int64(3)},
				}, "status", "conditions")
			},
			state: Incompatible,
		},
		{
			name: "configuration does not imply rollout readiness",
			change: func(t *testing.T, s, _ *unstructured.Unstructured) {
				set(t, s, []any{map[string]any{"type": "Ready", "status": "False", "observedGeneration": int64(2)}}, "status", "conditions")
			},
			state: Configured,
		},
		{
			name: "stale readiness is not current readiness",
			change: func(_ *testing.T, s, _ *unstructured.Unstructured) {
				s.SetGeneration(3)
			},
			state: Configured,
		},
		{
			name: "operator-unmanaged collector is unsupported",
			change: func(t *testing.T, _, f *unstructured.Unstructured) {
				set(t, f, "Unmanaged", "spec", "managementState")
			},
			state: Incompatible,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stack, forwarder := discoveryFixtures(t)
			if tt.change != nil {
				tt.change(t, &stack, &forwarder)
			}
			if tt.changeOutput != nil {
				outputs, _, err := unstructured.NestedSlice(forwarder.Object, "spec", "outputs")
				require.NoError(t, err)
				tt.changeOutput(t, outputs[0].(map[string]any))
				set(t, &forwarder, outputs, "spec", "outputs")
			}
			result, err := evaluate([]unstructured.Unstructured{stack}, []unstructured.Unstructured{forwarder})
			require.NoError(t, err)
			require.Equal(t, tt.state, result.State)
			require.Equal(t, tt.ready, result.RolloutReady)
			if tt.state != Configured {
				require.Nil(t, result.Configuration)
				return
			}
			require.NotNil(t, result.Configuration)
			require.Equal(t, "manual-stack", result.Configuration.Stack.Name)
			require.Equal(t, "https://manual-stack-gateway-http.openshift-logging.svc:8080/api/logs/v1/audit", result.Configuration.GatewayURL)
			require.Equal(t, "openshift-service-ca.crt", result.Configuration.CAConfigMap.Name)
			require.Equal(t, "service-ca.crt", result.Configuration.CAKey)
			model := tt.dataModel
			if model == "" {
				model = "Viaq"
			}
			require.Equal(t, model, result.Configuration.DataModel)
		})
	}
}

func TestEvaluateMissingAndAmbiguousTargets(t *testing.T) {
	stack, forwarder := discoveryFixtures(t)
	result, err := evaluate(nil, []unstructured.Unstructured{forwarder})
	require.NoError(t, err)
	require.Equal(t, Pending, result.State)
	require.Nil(t, result.Configuration)

	otherStack := stack.DeepCopy()
	otherStack.SetName("other-stack")
	result, err = evaluate([]unstructured.Unstructured{*otherStack, stack}, []unstructured.Unstructured{forwarder, forwarder})
	require.NoError(t, err)
	require.Equal(t, Configured, result.State)
	require.Equal(t, "manual-stack", result.Configuration.Stack.Name, "select only the pipeline target, not the first stack")

	otherForwarder := forwarder.DeepCopy()
	otherForwarder.SetName("other-forwarder")
	outputs, _, err := unstructured.NestedSlice(otherForwarder.Object, "spec", "outputs")
	require.NoError(t, err)
	output := outputs[0].(map[string]any)
	require.NoError(t, unstructured.SetNestedField(output, "other-stack", "lokiStack", "target", "name"))
	set(t, otherForwarder, outputs, "spec", "outputs")
	for _, forwarders := range [][]unstructured.Unstructured{{forwarder, *otherForwarder}, {*otherForwarder, forwarder}} {
		result, err = evaluate([]unstructured.Unstructured{stack, *otherStack}, forwarders)
		require.ErrorContains(t, err, "multiple LokiStack targets")
		require.Equal(t, Unknown, result.State)
		require.Nil(t, result.Configuration)
	}

	require.NoError(t, unstructured.SetNestedField(output, "manual-stack", "lokiStack", "target", "name"))
	require.NoError(t, unstructured.SetNestedField(output, "Otel", "lokiStack", "dataModel"))
	set(t, otherForwarder, outputs, "spec", "outputs")
	result, err = evaluate([]unstructured.Unstructured{stack}, []unstructured.Unstructured{forwarder, *otherForwarder})
	require.ErrorContains(t, err, "multiple LokiStack targets or data models")
	require.Equal(t, Unknown, result.State)
	require.Nil(t, result.Configuration)
}

func TestMalformedDiscoveryDataFailsClosed(t *testing.T) {
	stack, forwarder := discoveryFixtures(t)
	set(t, &forwarder, "sensitive-value", "spec", "pipelines")
	result, err := evaluate([]unstructured.Unstructured{stack}, []unstructured.Unstructured{forwarder})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "sensitive-value")
	require.Equal(t, Unknown, result.State)
	require.Nil(t, result.Configuration)
}

type discoveryReader struct {
	stack, forwarder unstructured.Unstructured
	failKind         string
	err              error
}

func (r discoveryReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return errors.New("unexpected Get: discovery must not read credentials")
}

func (r discoveryReader) List(_ context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if list.GetObjectKind().GroupVersionKind().Kind == r.failKind {
		return r.err
	}
	options := &client.ListOptions{}
	options.ApplyOptions(opts)
	if options.Namespace != loggingNamespace || options.LabelSelector != nil {
		return errors.New("discovery must include unlabeled resources in the supported namespace")
	}
	objects, ok := list.(*unstructured.UnstructuredList)
	if !ok {
		return errors.New("unexpected list type")
	}
	if strings.HasPrefix(objects.GetKind(), "LokiStack") {
		objects.Items = []unstructured.Unstructured{r.stack}
	} else {
		objects.Items = []unstructured.Unstructured{r.forwarder}
	}
	return nil
}

func TestDiscoverErrorsAndAbsence(t *testing.T) {
	stack, forwarder := discoveryFixtures(t)
	for _, kind := range []string{"LokiStackList", "ClusterLogForwarderList"} {
		t.Run(kind, func(t *testing.T) {
			reader := discoveryReader{stack: stack, forwarder: forwarder, failKind: kind,
				err: &meta.NoKindMatchError{GroupKind: schema.GroupKind{Kind: kind}}}
			result, err := Discover(context.Background(), reader)
			require.NoError(t, err)
			require.Equal(t, Missing, result.State)
			require.Nil(t, result.Configuration)

			reader.err = apierrors.NewForbidden(schema.GroupResource{Resource: kind}, "", errors.New("denied"))
			result, err = Discover(context.Background(), reader)
			require.ErrorIs(t, err, reader.err)
			require.Equal(t, Unknown, result.State)
			require.Nil(t, result.Configuration)

			reader.err = apierrors.NewTimeoutError("API unavailable", 1)
			result, err = Discover(context.Background(), reader)
			require.ErrorIs(t, err, reader.err)
			require.Equal(t, Unknown, result.State)
			require.Nil(t, result.Configuration)
		})
	}
	result, err := Discover(context.Background(), discoveryReader{stack: stack, forwarder: forwarder})
	require.NoError(t, err)
	require.Equal(t, Configured, result.State)
}

func set(t *testing.T, object *unstructured.Unstructured, value any, path ...string) {
	t.Helper()
	require.NoError(t, unstructured.SetNestedField(object.Object, value, path...))
}

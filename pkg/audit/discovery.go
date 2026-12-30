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

// Package audit discovers logging prerequisites without managing logging resources
// or granting access to the audit tenant.
package audit

import (
	"context"
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const loggingNamespace = "openshift-logging"

// State describes configuration discovery, not query health or permission to
// provision an audit reader. The zero value is deliberately not Configured.
type State string

const (
	Unknown      State = "unknown"
	Missing      State = "missing"
	Incompatible State = "incompatible"
	Pending      State = "pending"
	Configured   State = "configured"
)

// Configuration contains non-secret metadata for the discovered audit target.
// It is an internal prerequisite result, not the UI capability/credential contract.
type Configuration struct {
	Stack       types.NamespacedName
	GatewayURL  string
	CAConfigMap types.NamespacedName
	CAKey       string
	DataModel   string
}

// Result separates validated configuration from operand rollout observations.
// Neither Configured nor RolloutReady proves ingestion or successful queries.
type Result struct {
	State         State
	Reason        string
	Configuration *Configuration
	RolloutReady  bool
}

type forwarderSpec struct {
	ManagementState string `json:"managementState,omitempty"`
	Inputs          []struct {
		Name  string `json:"name"`
		Type  string `json:"type"`
		Audit *struct {
			Sources []string `json:"sources,omitempty"`
		} `json:"audit,omitempty"`
	} `json:"inputs,omitempty"`
	Outputs []struct {
		Name      string `json:"name"`
		Type      string `json:"type"`
		LokiStack struct {
			Target struct {
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"target"`
			DataModel string `json:"dataModel,omitempty"`
		} `json:"lokiStack"`
		TLS struct {
			InsecureSkipVerify bool `json:"insecureSkipVerify,omitempty"`
			CA                 struct {
				ConfigMapName string `json:"configMapName"`
				Key           string `json:"key"`
			} `json:"ca"`
		} `json:"tls"`
	} `json:"outputs"`
	Pipelines []struct {
		InputRefs  []string `json:"inputRefs"`
		OutputRefs []string `json:"outputRefs"`
	} `json:"pipelines"`
}

// Discover must receive an unfiltered API reader. Managed-object caches exclude
// administrator-managed logging and must not be used as evidence of absence.
func Discover(ctx context.Context, reader client.Reader) (Result, error) {
	stacks, err := list(ctx, reader, schema.GroupVersionKind{Group: "loki.grafana.com", Version: "v1", Kind: "LokiStackList"})
	if err != nil {
		return Result{State: Unknown, Reason: "discoveryFailed"}, err
	}
	forwarders, err := list(ctx, reader, schema.GroupVersionKind{Group: "observability.openshift.io", Version: "v1", Kind: "ClusterLogForwarderList"})
	if err != nil {
		return Result{State: Unknown, Reason: "discoveryFailed"}, err
	}
	if stacks == nil || forwarders == nil {
		return Result{State: Missing, Reason: "loggingAPIUnavailable"}, nil
	}
	return evaluate(stacks.Items, forwarders.Items)
}

func list(ctx context.Context, reader client.Reader, gvk schema.GroupVersionKind) (*unstructured.UnstructuredList, error) {
	objects := &unstructured.UnstructuredList{}
	objects.SetGroupVersionKind(gvk)
	if err := reader.List(ctx, objects, client.InNamespace(loggingNamespace)); err != nil {
		if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("discover audit prerequisites: list %s in %s: %w", gvk.Kind, loggingNamespace, err)
	}
	return objects, nil
}

func evaluate(stacks, forwarders []unstructured.Unstructured) (Result, error) {
	result := Result{State: Missing, Reason: "auditPipelineNotConfigured"}
	var selected *Configuration
	rolloutReady := true
	pending := false
	incompatible := false
	for i := range forwarders {
		forwarder := &forwarders[i]
		targets, unsupported, err := auditTargets(forwarder)
		if err != nil {
			return Result{State: Unknown, Reason: "invalidDiscoveryData"}, err
		}
		incompatible = incompatible || unsupported
		if len(targets) == 0 {
			continue
		}
		conditions, err := readConditions(forwarder)
		if err != nil {
			return Result{State: Unknown, Reason: "invalidDiscoveryData"}, err
		}
		validation := validationState(conditions, forwarder.GetGeneration())
		pending = pending || validation == Pending
		incompatible = incompatible || validation == Incompatible
		rolloutReady = rolloutReady && ready(conditions, forwarder.GetGeneration())
		for _, config := range targets {
			if selected != nil && *selected != config {
				return Result{State: Unknown, Reason: "ambiguousAuditTargets"}, fmt.Errorf("audit pipelines reference multiple LokiStack targets or data models; configure one unambiguous audit target")
			}
			selected = &config
		}
	}
	if selected != nil {
		state, stackReady, err := evaluateStack(stacks, selected.Stack.Name)
		if err != nil {
			return Result{State: Unknown, Reason: "invalidDiscoveryData"}, err
		}
		pending = pending || state == Pending
		incompatible = incompatible || state == Incompatible
		rolloutReady = rolloutReady && stackReady
	}
	if incompatible {
		return Result{State: Incompatible, Reason: "unsupportedAuditConfiguration"}, nil
	}
	if pending {
		return Result{State: Pending, Reason: "awaitingLoggingConfiguration"}, nil
	}
	if selected != nil {
		return Result{State: Configured, Reason: "auditCollectionConfigured", Configuration: selected, RolloutReady: rolloutReady}, nil
	}
	return result, nil
}

func validationState(conditions []metav1.Condition, generation int64) State {
	state := Configured
	for _, conditionType := range []string{"observability.openshift.io/Valid", "observability.openshift.io/Authorized"} {
		condition := meta.FindStatusCondition(conditions, conditionType)
		if condition == nil || condition.ObservedGeneration != generation || condition.Status == metav1.ConditionUnknown {
			state = Pending
		} else if condition.Status != metav1.ConditionTrue {
			return Incompatible
		}
	}
	return state
}

func auditTargets(forwarder *unstructured.Unstructured) ([]Configuration, bool, error) {
	spec := forwarderSpec{}
	specFields, _, err := unstructured.NestedMap(forwarder.Object, "spec")
	if err != nil {
		return nil, false, fmt.Errorf("read audit forwarder %s spec: %w", forwarder.GetName(), err)
	}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(specFields, &spec); err != nil {
		// Conversion errors can contain configuration values.
		return nil, false, fmt.Errorf("decode audit forwarder %s spec", forwarder.GetName())
	}
	outputRefs := auditOutputRefs(spec)
	var targets []Configuration
	unsupported := false
	for _, output := range spec.Outputs {
		if !outputRefs[output.Name] {
			continue
		}
		target := output.LokiStack.Target
		if output.Type != "lokiStack" || target.Namespace != loggingNamespace || target.Name == "" ||
			output.TLS.InsecureSkipVerify ||
			output.TLS.CA.ConfigMapName != "openshift-service-ca.crt" || output.TLS.CA.Key != "service-ca.crt" ||
			(output.LokiStack.DataModel != "" && output.LokiStack.DataModel != "Viaq" && output.LokiStack.DataModel != "Otel") ||
			spec.ManagementState == "Unmanaged" || !forwarder.GetDeletionTimestamp().IsZero() {
			unsupported = true
			continue
		}
		dataModel := output.LokiStack.DataModel
		if dataModel == "" {
			dataModel = "Viaq"
		}
		targets = append(targets, Configuration{
			Stack:       types.NamespacedName{Namespace: loggingNamespace, Name: target.Name},
			GatewayURL:  fmt.Sprintf("https://%s-gateway-http.%s.svc:8080/api/logs/v1/audit", target.Name, loggingNamespace),
			CAConfigMap: types.NamespacedName{Namespace: loggingNamespace, Name: output.TLS.CA.ConfigMapName},
			CAKey:       output.TLS.CA.Key,
			DataModel:   dataModel,
		})
	}
	return targets, unsupported, nil
}

func evaluateStack(stacks []unstructured.Unstructured, name string) (State, bool, error) {
	index := slices.IndexFunc(stacks, func(stack unstructured.Unstructured) bool { return stack.GetName() == name })
	if index < 0 {
		return Pending, false, nil
	}
	stack := &stacks[index]
	compatible, err := compatibleStack(stack)
	if err != nil {
		return Unknown, false, err
	}
	if !compatible {
		return Incompatible, false, nil
	}
	conditions, err := readConditions(stack)
	if err != nil {
		return Unknown, false, err
	}
	return Configured, ready(conditions, stack.GetGeneration()), nil
}

func auditOutputRefs(spec forwarderSpec) map[string]bool {
	auditInputs := []string{"audit"}
	for _, input := range spec.Inputs {
		if input.Type == "audit" && input.Audit != nil &&
			(len(input.Audit.Sources) == 0 || slices.Contains(input.Audit.Sources, "kubeAPI")) {
			auditInputs = append(auditInputs, input.Name)
		}
	}
	outputRefs := map[string]bool{}
	for _, pipeline := range spec.Pipelines {
		if !slices.ContainsFunc(pipeline.InputRefs, func(input string) bool { return slices.Contains(auditInputs, input) }) {
			continue
		}
		for _, output := range pipeline.OutputRefs {
			outputRefs[output] = true
		}
	}
	return outputRefs
}

func compatibleStack(stack *unstructured.Unstructured) (bool, error) {
	mode, _, err := unstructured.NestedString(stack.Object, "spec", "tenants", "mode")
	if err != nil {
		return false, fmt.Errorf("read LokiStack %s tenant mode: %w", stack.GetName(), err)
	}
	managementState, _, err := unstructured.NestedString(stack.Object, "spec", "managementState")
	if err != nil {
		return false, fmt.Errorf("read LokiStack %s management state: %w", stack.GetName(), err)
	}
	_, customTLS, err := unstructured.NestedFieldNoCopy(stack.Object, "spec", "tenants", "gateway", "tls")
	if err != nil {
		return false, fmt.Errorf("read LokiStack %s gateway TLS: %w", stack.GetName(), err)
	}
	return mode == "openshift-logging" && managementState != "Unmanaged" && !customTLS && stack.GetDeletionTimestamp().IsZero(), nil
}

func readConditions(object *unstructured.Unstructured) ([]metav1.Condition, error) {
	conditions, _, err := unstructured.NestedSlice(object.Object, "status", "conditions")
	if err != nil {
		return nil, fmt.Errorf("read %s %s conditions: %w", object.GetKind(), object.GetName(), err)
	}
	var decoded struct {
		Conditions []metav1.Condition `json:"conditions"`
	}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(map[string]any{"conditions": conditions}, &decoded); err != nil {
		return nil, fmt.Errorf("decode %s %s conditions", object.GetKind(), object.GetName())
	}
	return decoded.Conditions, nil
}

func ready(conditions []metav1.Condition, generation int64) bool {
	condition := meta.FindStatusCondition(conditions, "Ready")
	return condition != nil && condition.Status == metav1.ConditionTrue && condition.ObservedGeneration == generation
}

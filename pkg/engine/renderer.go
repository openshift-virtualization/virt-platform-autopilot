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
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"text/template"

	sprig "github.com/Masterminds/sprig/v3"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/yaml"

	embeddedassets "github.com/kubevirt/virt-platform-autopilot/assets"
	"github.com/kubevirt/virt-platform-autopilot/pkg/assets"
	pkgcontext "github.com/kubevirt/virt-platform-autopilot/pkg/context"
	"github.com/kubevirt/virt-platform-autopilot/pkg/tlsprofile"
)

// Renderer handles template rendering with RenderContext
type Renderer struct {
	loader *assets.Loader
	client client.Reader // Optional: for CRD introspection and object queries
}

// NewRenderer creates a new template renderer
func NewRenderer(loader *assets.Loader) *Renderer {
	return &Renderer{
		loader: loader,
	}
}

// SetClient sets the Kubernetes client for CRD introspection and object queries
func (r *Renderer) SetClient(c client.Reader) {
	r.client = c
}

// RenderAsset renders an asset template with the given context
// Returns nil if template conditions evaluate to empty (e.g., hardware not present)
func (r *Renderer) RenderAsset(assetMeta *assets.AssetMetadata, ctx *pkgcontext.RenderContext) (*unstructured.Unstructured, error) {
	ctx.Params = assetMeta.TemplateParams

	// Check if this is a template file
	if !assets.IsTemplate(assetMeta.Path) {
		// Load as static YAML
		return r.loader.LoadAssetAsUnstructured(assetMeta.Path)
	}

	// Load template content
	templateContent, err := r.loader.LoadAssetTemplate(assetMeta.Path)
	if err != nil {
		return nil, fmt.Errorf("failed to load template %s: %w", assetMeta.Path, err)
	}

	// Render template
	rendered, err := r.renderTemplate(assetMeta.Name, templateContent, ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to render template %s: %w", assetMeta.Path, err)
	}

	// Handle empty rendering (conditional templates that don't apply)
	if len(bytes.TrimSpace(rendered)) == 0 {
		return nil, nil
	}

	// Parse rendered YAML
	obj, err := assets.ParseYAML(rendered)
	if err != nil {
		return nil, fmt.Errorf("failed to parse rendered template %s: %w", assetMeta.Path, err)
	}

	return obj, nil
}

// RenderMultiAsset renders a template that may contain multiple YAML documents
func (r *Renderer) RenderMultiAsset(assetMeta *assets.AssetMetadata, ctx *pkgcontext.RenderContext) ([]*unstructured.Unstructured, error) {
	ctx.Params = assetMeta.TemplateParams

	// Check if this is a template file
	if !assets.IsTemplate(assetMeta.Path) {
		// Load as static YAML (may be multi-doc)
		data, err := r.loader.LoadAsset(assetMeta.Path)
		if err != nil {
			return nil, err
		}
		return assets.ParseMultiYAML(data)
	}

	// Load template content
	templateContent, err := r.loader.LoadAssetTemplate(assetMeta.Path)
	if err != nil {
		return nil, fmt.Errorf("failed to load template %s: %w", assetMeta.Path, err)
	}

	// Render template
	rendered, err := r.renderTemplate(assetMeta.Name, templateContent, ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to render template %s: %w", assetMeta.Path, err)
	}

	// Handle empty rendering
	if len(bytes.TrimSpace(rendered)) == 0 {
		return nil, nil
	}

	// Parse rendered YAML (multi-document)
	objs, err := assets.ParseMultiYAML(rendered)
	if err != nil {
		return nil, fmt.Errorf("failed to parse rendered template %s: %w", assetMeta.Path, err)
	}

	return objs, nil
}

// RenderAssetIdentity renders an asset to recover its target identity even
// when cluster configuration is missing: configuration errors are suppressed
// so the tolerant render can still resolve the resource's kind, namespace,
// and name. It returns nil when even the tolerant render cannot produce an
// object; callers must treat that as "identity unknown", never as an
// exclusion.
func (r *Renderer) RenderAssetIdentity(assetMeta *assets.AssetMetadata, ctx *pkgcontext.RenderContext) *unstructured.Unstructured {
	ctx.Params = assetMeta.TemplateParams

	if !assets.IsTemplate(assetMeta.Path) {
		obj, err := r.loader.LoadAssetAsUnstructured(assetMeta.Path)
		if err != nil {
			return nil
		}
		return obj
	}

	templateContent, err := r.loader.LoadAssetTemplate(assetMeta.Path)
	if err != nil {
		return nil
	}

	rendered, err := r.renderTemplateTolerant(assetMeta.Name, templateContent, ctx)
	if err != nil || len(bytes.TrimSpace(rendered)) == 0 {
		return nil
	}

	obj, err := assets.ParseYAML(rendered)
	if err != nil {
		return nil
	}
	return obj
}

// renderTemplate renders a template string with the given context
func (r *Renderer) renderTemplate(name, templateContent string, ctx *pkgcontext.RenderContext) ([]byte, error) {
	return r.renderTemplateMode(name, templateContent, ctx, false)
}

// renderTemplateTolerant renders like renderTemplate but suppresses
// configuration errors: template functions that fail on missing cluster
// configuration (e.g. defaultStorageClass) yield empty values instead. Use it
// only to recover an asset's target identity, never for the applied render.
func (r *Renderer) renderTemplateTolerant(name, templateContent string, ctx *pkgcontext.RenderContext) ([]byte, error) {
	return r.renderTemplateMode(name, templateContent, ctx, true)
}

func (r *Renderer) renderTemplateMode(name, templateContent string, ctx *pkgcontext.RenderContext, tolerant bool) ([]byte, error) {
	// Create template with safe functions only (not all of Sprig)
	tmpl := template.New(name).
		Option("missingkey=error").
		Funcs(safeFuncMap()).
		Funcs(r.customFuncMap())
	if tolerant {
		// Identity-only render: configuration gaps must not fail the render.
		// text/template merges Funcs calls, so this overlay replaces only
		// defaultStorageClass and leaves every other function untouched.
		tmpl = tmpl.Funcs(template.FuncMap{
			"defaultStorageClass": suppressConfigError(r.defaultStorageClass),
		})
	}
	parsed, err := tmpl.Parse(templateContent)
	if err != nil {
		return nil, fmt.Errorf("failed to parse template: %w", err)
	}

	// Render template
	var buf bytes.Buffer
	if err := parsed.Execute(&buf, ctx); err != nil {
		return nil, fmt.Errorf("failed to execute template: %w", err)
	}

	return buf.Bytes(), nil
}

// safeFuncMap returns a allowlist of safe Sprig functions
// Explicitly excludes dangerous functions like:
// - env/expandenv (leak secrets)
// - genPrivateKey/genCertificate (CPU intensive, DoS risk)
// - now/date (non-deterministic, causes drift)
// - randAlpha/uuid (non-deterministic)
func safeFuncMap() template.FuncMap {
	// Get all Sprig functions
	allFuncs := sprig.TxtFuncMap()

	// Define safe function names to include
	safeFuncs := template.FuncMap{}

	// String functions (safe)
	safeNames := []string{
		// String manipulation
		"upper", "lower", "title", "untitle", "repeat", "substr",
		"nospace", "trim", "trimAll", "trimSuffix", "trimPrefix",
		"replace", "plural", "snakecase", "camelcase", "kebabcase",
		"contains", "hasPrefix", "hasSuffix", "quote", "squote",
		"cat", "indent", "nindent", "wrap", "wrapWith",

		// Logic and flow control
		"default", "empty", "coalesce", "ternary",
		"eq", "ne", "lt", "le", "gt", "ge",
		"not", "and", "or",

		// Type conversion
		"toString", "toStrings", "toInt", "toInt64", "toFloat64",
		"toBool", "toJson", "toPrettyJson", "toRawJson", "fromJson",

		// Lists and collections
		"list", "append", "prepend", "first", "rest", "last",
		"initial", "reverse", "uniq", "without", "has", "compact",
		"slice", "concat", "chunk", "splitList", "join",

		// Dictionaries
		"dict", "set", "unset", "hasKey", "pluck", "merge",
		"mergeOverwrite", "keys", "pick", "omit", "values",

		// Math operations
		"add", "add1", "sub", "div", "mod", "mul", "max", "min",
		"floor", "ceil", "round",

		// Encoding (safe read-only operations)
		"b64enc", "b64dec", "b32enc", "b32dec",
	}

	// Copy only allowlisted functions
	for _, name := range safeNames {
		if fn, exists := allFuncs[name]; exists {
			safeFuncs[name] = fn
		}
	}

	return safeFuncs
}

// customFuncMap provides custom template functions beyond sprig.
func (r *Renderer) customFuncMap() template.FuncMap {
	return template.FuncMap{
		// dig provides safe nested field access with default value
		// Usage: {{ dig "spec" "field" "default" .HCO }}
		"dig": dig,

		// resolvedTLSMinVersion, resolvedTLSCipherSuites and resolvedTLSGroups,
		// expose the effective
		// HCO > APIServer > Intermediate TLS policy to managed workloads.
		"resolvedTLSMinVersion": func() string {
			_, minVersion, _ := tlsprofile.TLSCfgFromProfile(nil)
			return string(minVersion)
		},
		"resolvedTLSCipherSuites": func() string {
			ciphers, _, _ := tlsprofile.TLSCfgFromProfile(nil)
			return strings.Join(ciphers, ",")
		},
		"resolvedTLSGroups": func() string {
			_, _, curveIds := tlsprofile.TLSCfgFromProfile(nil)

			b := new(strings.Builder)
			if length := len(curveIds); length > 0 {
				b.WriteString(string(curveIds[0]))
				for _, id := range curveIds[1:] {
					b.WriteByte(',')
					b.WriteString(string(id))
				}
			}

			return b.String()
		},

		// has checks if a slice contains a value
		// Usage: {{ has "value" .HCO.spec.featureGates }}
		"has": has,

		// crdEnum extracts enum values from a CRD field
		// Usage: {{ crdEnum "kubedeschedulers.operator.openshift.io" "spec.profiles" }}
		"crdEnum": r.crdEnumFunc(),

		// crdHasEnum checks if a CRD enum contains a specific value
		// Usage: {{ crdHasEnum "kubedeschedulers.operator.openshift.io" "spec.profiles" "KubeVirtRelieveAndMigrate" }}
		"crdHasEnum": r.crdHasEnumFunc(),

		// prometheusRuleHasRecordingRule checks if a PrometheusRule contains a specific recording rule
		// Usage: {{ prometheusRuleHasRecordingRule "openshift-kube-descheduler-operator" "descheduler-rules" "descheduler:node:linear_amplified_ideal_point_positive_distance:k3:avg1m" }}
		"prometheusRuleHasRecordingRule": r.prometheusRuleHasRecordingRuleFunc(),

		"readAsset": readAsset,

		// hasAnnotation checks if an unstructured object has a specific annotation value
		// Usage: {{ hasAnnotation .HCO.Object "platform.kubevirt.io/enable-audit-logging" "true" }}
		"hasAnnotation": hasAnnotation,

		"gzip": func(s string) (string, error) {
			var buf bytes.Buffer
			w := gzip.NewWriter(&buf)
			if _, err := w.Write([]byte(s)); err != nil {
				return "", err
			}
			if err := w.Close(); err != nil {
				return "", err
			}
			return buf.String(), nil
		},

		// storageProfileRWXClass returns a StorageClass that supports ReadWriteMany + Filesystem,
		// detected via CDI StorageProfiles. Returns "" if none found, or alphabetically first
		// if multiple exist. Override with platform.kubevirt.io/sbr-storage-class annotation.
		// Usage: {{ storageProfileRWXClass }}
		"storageProfileRWXClass": r.storageProfileRWXClassFunc(),

		"objectField":         r.objectField,
		"defaultStorageClass": r.defaultStorageClass,

		// fromYaml parses a YAML string into a map
		// Usage: {{ $data := fromYaml $yamlString }}
		"fromYaml": func(s string) map[string]any {
			var m map[string]any
			if err := yaml.Unmarshal([]byte(s), &m); err != nil {
				return map[string]any{}
			}
			if m == nil {
				return map[string]any{}
			}
			return m
		},

		// toYaml serializes a value to a YAML string
		// Usage: {{ toYaml $data }}
		"toYaml": func(v any) string {
			out, err := yaml.Marshal(v)
			if err != nil {
				return ""
			}
			return strings.TrimSuffix(string(out), "\n")
		},
	}
}

// hasAnnotation returns true if the object's annotations contain key with the given value
func hasAnnotation(obj any, key, value string) bool {
	m, ok := obj.(map[string]any)
	if !ok {
		return false
	}
	metadata, ok := m["metadata"].(map[string]any)
	if !ok {
		return false
	}
	annotations, ok := metadata["annotations"].(map[string]any)
	if !ok {
		return false
	}
	v, ok := annotations[key]
	if !ok {
		return false
	}
	return fmt.Sprintf("%v", v) == value
}

// dig safely accesses nested fields with a default value
// This is already provided by sprig, but we include it for clarity
func dig(keys ...any) any {
	if len(keys) < 2 {
		return nil
	}

	// Last argument is the object to traverse
	obj := keys[len(keys)-1]

	// Second to last is the default value
	defaultVal := keys[len(keys)-2]

	// Remaining are the path keys
	pathKeys := keys[:len(keys)-2]

	// Navigate through the path
	current := obj
	for _, key := range pathKeys {
		if m, ok := current.(map[string]any); ok {
			keyStr, ok := key.(string)
			if !ok {
				return defaultVal
			}
			val, exists := m[keyStr]
			if !exists {
				return defaultVal
			}
			current = val
		} else {
			return defaultVal
		}
	}

	return current
}

// has checks if a slice contains a value
func has(needle any, haystack any) bool {
	switch h := haystack.(type) {
	case []any:
		if slices.Contains(h, needle) {
			return true
		}
	case []string:
		needleStr, ok := needle.(string)
		if !ok {
			return false
		}
		if slices.Contains(h, needleStr) {
			return true
		}
	}
	return false
}

// crdEnumFunc returns a function that extracts enum values from a CRD field
func (r *Renderer) crdEnumFunc() func(string, string) []string {
	return func(crdName, fieldPath string) []string {
		if r.client == nil {
			return []string{}
		}

		// Fetch the CRD
		crd := &apiextensionsv1.CustomResourceDefinition{}
		if err := r.client.Get(context.Background(), types.NamespacedName{Name: crdName}, crd); err != nil {
			return []string{}
		}

		// Extract enum values from the field path
		enums, err := extractCRDEnum(crd, fieldPath)
		if err != nil {
			return []string{}
		}

		return enums
	}
}

// crdHasEnumFunc returns a function that checks if a CRD enum contains a value
func (r *Renderer) crdHasEnumFunc() func(string, string, string) (bool, error) {
	return func(crdName, fieldPath, value string) (bool, error) {
		if r.client == nil {
			return false, nil
		}

		// Fetch the CRD
		crd := &apiextensionsv1.CustomResourceDefinition{}
		if err := r.client.Get(context.Background(), types.NamespacedName{Name: crdName}, crd); err != nil {
			if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
				return false, nil
			}
			return false, fmt.Errorf("read CustomResourceDefinition %s: %w", crdName, err)
		}

		// Extract enum values from the field path
		enums, err := extractCRDEnum(crd, fieldPath)
		if err != nil {
			logf.Log.WithName("crdHasEnum").V(2).Info("could not extract CRD enum, treating capability as unsupported", "crd", crdName, "fieldPath", fieldPath, "cause", err)
			return false, nil
		}

		// Check if value is in enums
		return slices.Contains(enums, value), nil
	}
}

// extractCRDEnum extracts enum values from a CRD field path
// fieldPath examples: "spec.profiles", "spec.mode"
func extractCRDEnum(crd *apiextensionsv1.CustomResourceDefinition, fieldPath string) ([]string, error) {
	// Get the storage version's schema
	var schema *apiextensionsv1.CustomResourceValidation
	for _, version := range crd.Spec.Versions {
		if version.Storage {
			schema = version.Schema
			break
		}
	}

	if schema == nil || schema.OpenAPIV3Schema == nil {
		return nil, fmt.Errorf("no OpenAPI schema found in CRD")
	}

	// Navigate the field path
	current := schema.OpenAPIV3Schema
	parts := splitFieldPath(fieldPath)

	for _, part := range parts {
		if current.Type == "array" && current.Items != nil && current.Items.Schema != nil {
			current = current.Items.Schema
		}
		if current.Properties == nil {
			return nil, fmt.Errorf("no properties found at path %s", part)
		}

		next, ok := current.Properties[part]
		if !ok {
			return nil, fmt.Errorf("field %s not found in schema", part)
		}

		current = &next
	}

	// Check if this field is an array with enum items
	if current.Type == "array" && current.Items != nil && current.Items.Schema != nil {
		return extractEnumValues(current.Items.Schema), nil
	}

	// Check if this field directly has enum values
	return extractEnumValues(current), nil
}

// extractEnumValues extracts string values from JSON enum
func extractEnumValues(schema *apiextensionsv1.JSONSchemaProps) []string {
	if len(schema.Enum) == 0 {
		return []string{}
	}

	var values []string
	for _, enum := range schema.Enum {
		// enum.Raw is []byte containing JSON representation
		// For strings, it's: "value" (with quotes)
		raw := string(enum.Raw)
		// Remove surrounding quotes if present
		if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
			values = append(values, raw[1:len(raw)-1])
		} else {
			values = append(values, raw)
		}
	}

	return values
}

// splitFieldPath splits a field path like "spec.profiles" into ["spec", "profiles"]
func splitFieldPath(path string) []string {
	var parts []string
	current := ""
	for _, ch := range path {
		if ch == '.' {
			if current != "" {
				parts = append(parts, current)
				current = ""
			}
		} else {
			current += string(ch)
		}
	}
	if current != "" {
		parts = append(parts, current)
	}
	return parts
}

// prometheusRuleHasRecordingRuleFunc returns a function that checks if a PrometheusRule contains a recording rule
func (r *Renderer) prometheusRuleHasRecordingRuleFunc() func(string, string, string) bool {
	return func(namespace, name, recordName string) bool {
		if r.client == nil {
			return false
		}

		// Fetch the PrometheusRule
		obj := &unstructured.Unstructured{}
		obj.SetKind("PrometheusRule")
		obj.SetAPIVersion("monitoring.coreos.com/v1")

		err := r.client.Get(context.Background(), types.NamespacedName{
			Namespace: namespace,
			Name:      name,
		}, obj)
		if err != nil {
			return false
		}

		// Navigate to spec.groups[].rules[]
		spec, ok := obj.Object["spec"].(map[string]any)
		if !ok {
			return false
		}

		groups, ok := spec["groups"].([]any)
		if !ok {
			return false
		}

		// Search through all groups and rules
		for _, group := range groups {
			groupMap, ok := group.(map[string]any)
			if !ok {
				continue
			}

			rules, ok := groupMap["rules"].([]any)
			if !ok {
				continue
			}

			for _, rule := range rules {
				ruleMap, ok := rule.(map[string]any)
				if !ok {
					continue
				}

				// Check if this is a recording rule with the matching name
				if record, ok := ruleMap["record"].(string); ok && record == recordName {
					return true
				}
			}
		}

		return false
	}
}

// readAsset reads a raw asset file from the embedded FS by path relative to the active/ root.
// Used as a template function to embed file contents (e.g. scripts) into rendered assets.
func readAsset(path string) (string, error) {
	data, err := embeddedassets.EmbeddedFS.ReadFile("active/" + path)
	if err != nil {
		return "", fmt.Errorf("readAsset %s: %w", path, err)
	}
	return string(data), nil
}

// storageProfileRWXClassFunc discovers RWX Filesystem StorageClasses via CDI StorageProfiles.
// Returns "" when none found, or the alphabetically first when multiple exist.
// When multiple RWX classes are available, the admin should set
// platform.kubevirt.io/sbr-storage-class on HCO to pick the correct one explicitly.
func (r *Renderer) storageProfileRWXClassFunc() func() string {
	return func() string {
		if r.client == nil {
			return ""
		}

		profiles := &unstructured.UnstructuredList{}
		profiles.SetKind("StorageProfileList")
		profiles.SetAPIVersion("cdi.kubevirt.io/v1beta1")

		if err := r.client.List(context.Background(), profiles); err != nil {
			logf.Log.WithName("storageProfileRWXClass").V(2).Info("could not list StorageProfiles, skipping auto-detection", "cause", err)
			return ""
		}

		var candidates []string
		for _, profile := range profiles.Items {
			if profileSupportsRWXFilesystem(profile.Object) {
				candidates = append(candidates, profile.GetName())
			}
		}
		if len(candidates) == 0 {
			return ""
		}
		sort.Strings(candidates)
		return candidates[0]
	}
}

func profileSupportsRWXFilesystem(obj map[string]any) bool {
	sets, found, err := unstructured.NestedSlice(obj, "status", "claimPropertySets")
	if err != nil {
		logf.Log.WithName("storageProfileRWXClass").V(2).Info("could not read claimPropertySets, skipping profile", "cause", err)
	}
	if !found {
		return false
	}
	for _, set := range sets {
		s, ok := set.(map[string]any)
		if !ok {
			continue
		}
		volumeMode, _, _ := unstructured.NestedString(s, "volumeMode")
		if volumeMode != "Filesystem" {
			continue
		}
		modes, _, _ := unstructured.NestedStringSlice(s, "accessModes")
		if slices.Contains(modes, "ReadWriteMany") {
			return true
		}
	}
	return false
}

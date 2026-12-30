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

// Package rbac provides shared RBAC rule generation logic for virt-platform-autopilot.
// It derives ClusterRole rules by scanning asset files (via fs.FS) to discover the
// Kubernetes GVKs the operator manages, then combining them with static infrastructure rules.
//
// Both the rbac-gen tool (reads from the real filesystem) and the csv-generator
// (reads from the embedded asset FS) use this package to ensure generated RBAC is
// always consistent with the actual set of managed resources.
package rbac

import (
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"
)

// Resource represents a Kubernetes resource GVK discovered from an asset file.
type Resource struct {
	APIVersion  string
	Kind        string
	Name        string
	NeedsDelete bool // true if found in tombstones (requires delete verb)
}

// Rule represents a single ClusterRole policy rule.
type Rule struct {
	APIGroups     []string
	Resources     []string
	ResourceNames []string
	Verbs         []string
}

// sensitiveKinds are resource types that require resourceNames scoping to
// prevent privilege escalation via the operator's service account.
var sensitiveKinds = map[string]bool{
	"SecurityContextConstraints": true,
	"ClusterRole":                true,
	"ClusterRoleBinding":         true,
}

// InspectionConfigMaps are the two reserved objects the Console inspection
// publisher owns. Publication is name-scoped to exactly these.
var InspectionConfigMaps = []string{
	"virt-platform-autopilot-golden",
	"virt-platform-autopilot-inspection",
}

// NamespacedRules returns the rules that must be granted in the Autopilot
// namespace rather than cluster-wide. delete is the one this actually
// withholds elsewhere: ConfigMap assets already require get, list, watch,
// create, patch, and update cluster-wide, so keeping these namespaced bounds
// what publication can remove, while the provenance check bounds what it
// writes.
//
// Every install path has to deliver these. Kustomize and the local script
// apply config/rbac/role_inspection.yaml; the OLM bundle carries them as the
// CSV's namespaced permissions, from which OLM creates the Role and binding.
// Without them the service account can create the reserved ConfigMaps but not
// read them back, so publication fails on its first get and retries forever.
func NamespacedRules() []Rule {
	return []Rule{
		// Inspection ConfigMaps are owned by the HCO. Owner reference admission
		// requires delete on each dependent, so this stays name-scoped.
		{
			APIGroups:     []string{""},
			Resources:     []string{"configmaps"},
			ResourceNames: InspectionConfigMaps,
			Verbs:         []string{"delete", "get", "patch", "update"},
		},
	}
}

// StaticRules returns the fixed infrastructure RBAC rules that every release of
// virt-platform-autopilot requires, regardless of which asset templates are active.
// The order is stable; the comment formatter in cmd/rbac-gen writes each rule by index.
func StaticRules() []Rule {
	return []Rule{
		// Rule 0: Nodes (for hardware detection)
		{
			APIGroups: []string{""},
			Resources: []string{"nodes"},
			Verbs:     []string{"get", "list", "watch"},
		},
		// Rule 1: Events (for observability - legacy core/v1 API)
		{
			APIGroups: []string{""},
			Resources: []string{"events"},
			Verbs:     []string{"create", "patch"},
		},
		// Rule 2: Events (for observability - modern events.k8s.io/v1 API)
		{
			APIGroups: []string{"events.k8s.io"},
			Resources: []string{"events"},
			Verbs:     []string{"create", "patch"},
		},
		// Rule 3: Leader Election
		{
			APIGroups: []string{"coordination.k8s.io"},
			Resources: []string{"leases"},
			Verbs:     []string{"create", "delete", "get", "list", "patch", "update", "watch"},
		},
		// Rule 4: CRD Discovery (for soft dependency detection and template introspection)
		{
			APIGroups: []string{"apiextensions.k8s.io"},
			Resources: []string{"customresourcedefinitions"},
			Verbs:     []string{"get", "list", "watch"},
		},
		// Rule 5: OpenShift config CRs (for cluster topology detection: HCP, compact,
		// cloud provider via Infrastructure; schedulable masters via Scheduler; and
		// the cluster TLS security profile for the metrics endpoint via APIServer).
		// All are singletons (name="cluster") and are non-sensitive read-only.
		// Gracefully absent on non-OpenShift clusters — the operator handles NotFound.
		{
			APIGroups: []string{"config.openshift.io"},
			Resources: []string{"apiservers", "infrastructures", "schedulers"},
			Verbs:     []string{"get", "list", "watch"},
		},
		// Rule 6: Metrics client CA read (the extension-apiserver-authentication
		// ConfigMap in kube-system holds client-ca-file, the trust anchor for
		// verifying metrics scraper client certificates). get is name-scoped to that
		// single ConfigMap; it is the authoritative read used by seedTLSState and the
		// MetricsTLSReconciler.
		{
			APIGroups:     []string{""},
			Resources:     []string{"configmaps"},
			ResourceNames: []string{"extension-apiserver-authentication"},
			Verbs:         []string{"get"},
		},
		// Rule 7: Metrics client CA watch. The MetricsTLSReconciler informer LISTs
		// then WATCHes the ConfigMap to refresh the trust pool on CA rotation.
		// RBAC cannot restrict list/watch to a resource name, so these are granted
		// at cluster scope (the informer itself is narrowed to the one ConfigMap via
		// a field selector). list is required because informers snapshot via LIST
		// before watching (only skippable with the WatchListClient streaming feature,
		// which is not guaranteed on every cluster). create is also included here
		// because Kubernetes cannot restrict create by resourceName; the staging
		// ConfigMap's get/patch/update permissions remain name-scoped below.
		{
			APIGroups: []string{""},
			Resources: []string{"configmaps"},
			Verbs:     []string{"create", "list", "watch"},
		},
		// Rule 8: Namespaces (for pre-apply guard: verify the target namespace exists before
		// consuming a rate-limit token; avoids spurious throttling when an operator component
		// is not yet installed and its namespace is absent).
		{
			APIGroups: []string{""},
			Resources: []string{"namespaces"},
			Verbs:     []string{"get"},
		},
		// Rule 9: CDI StorageProfiles (for RWX StorageClass auto-detection in templates)
		{
			APIGroups: []string{"cdi.kubevirt.io"},
			Resources: []string{"storageprofiles"},
			Verbs:     []string{"list"},
		},
		// Rule 10: KubeVirt (for the kubevirt-feature-gate condition type)
		{
			APIGroups: []string{"kubevirt.io"},
			Resources: []string{"kubevirts"},
			Verbs:     []string{"get", "list", "watch"},
		},
		// Rule 11: MachineConfigPools drive staged MachineConfig update release.
		{
			APIGroups: []string{"machineconfiguration.openshift.io"},
			Resources: []string{"machineconfigpools"},
			Verbs:     []string{"get", "list", "watch"},
		},
		// Rule 12: all non-create staging ConfigMap access is name-scoped.
		{
			APIGroups:     []string{""},
			Resources:     []string{"configmaps"},
			ResourceNames: []string{"virt-platform-autopilot-mc-staging"},
			Verbs:         []string{"get", "patch", "update"},
		},
		// Inspection ConfigMap publication is intentionally NOT granted here.
		// Those permissions live in a namespaced Role (config/rbac/role_inspection.yaml)
		// bound in the Autopilot namespace so publication cannot touch a matching
		// object in any other namespace.
		// Rule 13: Loki block storage selection uses cluster StorageClasses.
		{
			APIGroups: []string{"storage.k8s.io"},
			Resources: []string{"storageclasses"},
			Verbs:     []string{"get", "list", "watch"},
		},
		// Rule 14: bind only the external collector ClusterRoles referenced by
		// assets/active/logging/collector-crb-*.yaml.
		{
			APIGroups: []string{"rbac.authorization.k8s.io"},
			Resources: []string{"clusterroles"},
			ResourceNames: []string{
				"collect-application-logs",
				"collect-audit-logs",
				"collect-infrastructure-logs",
				"logging-collector-logs-writer",
			},
			Verbs: []string{"bind"},
		},
	}
}

// policyRule mirrors the Kubernetes PolicyRule structure for YAML unmarshalling.
type policyRule struct {
	APIGroups     []string `yaml:"apiGroups"`
	Resources     []string `yaml:"resources"`
	ResourceNames []string `yaml:"resourceNames,omitempty"`
	Verbs         []string `yaml:"verbs"`
}

// TransitiveRules scans ClusterRole and Role objects in the active/ subtree of fsys
// and returns the union of their policy rules. This satisfies Kubernetes privilege
// escalation prevention: the operator must hold every permission it grants.
//
// Rules are merged per API group (resources and verbs are unioned within each group)
// and returned in deterministic order.
func TransitiveRules(fsys fs.FS) ([]Rule, error) {
	var collected []policyRule
	err := fs.WalkDir(fsys, "active", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if !strings.HasSuffix(path, ".yaml") && !strings.HasSuffix(path, ".yaml.tpl") {
			return nil
		}
		content, err := fs.ReadFile(fsys, path)
		if err != nil {
			return fmt.Errorf("failed to read %s: %w", path, err)
		}
		if strings.HasSuffix(path, ".tpl") {
			content = preprocessTemplate(content)
		}
		collectRoleRules(content, &collected)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to scan active directory for roles: %w", err)
	}
	return mergeTransitiveRules(collected), nil
}

// collectRoleRules appends policy rules from any ClusterRole or Role documents
// found in the given YAML content (supports multi-doc files).
func collectRoleRules(content []byte, rules *[]policyRule) {
	for docStr := range strings.SplitSeq(string(content), "\n---\n") {
		docStr = strings.TrimSpace(docStr)
		if docStr == "" {
			continue
		}
		var doc struct {
			Kind  string       `yaml:"kind"`
			Rules []policyRule `yaml:"rules"`
		}
		if err := yaml.Unmarshal([]byte(docStr), &doc); err != nil {
			continue
		}
		if doc.Kind != "ClusterRole" && doc.Kind != "Role" {
			continue
		}
		*rules = append(*rules, doc.Rules...)
	}
}

// mergeTransitiveRules groups policy rules by (API group, resourceNames), unions
// resources and verbs within each group, and returns a deterministically sorted
// slice of Rules. Rules with different resourceNames are kept separate.
func mergeTransitiveRules(collected []policyRule) []Rule {
	type mergeKey struct {
		apiGroup      string
		resourceNames string // sorted, comma-joined
	}
	type groupInfo struct {
		resourceNames []string
		resources     map[string]bool
		verbs         map[string]bool
	}
	groups := make(map[mergeKey]*groupInfo)

	for _, rule := range collected {
		sortedNames := make([]string, len(rule.ResourceNames))
		copy(sortedNames, rule.ResourceNames)
		sort.Strings(sortedNames)
		namesKey := strings.Join(sortedNames, ",")

		for _, apiGroup := range rule.APIGroups {
			key := mergeKey{apiGroup: apiGroup, resourceNames: namesKey}
			if groups[key] == nil {
				groups[key] = &groupInfo{
					resourceNames: sortedNames,
					resources:     make(map[string]bool),
					verbs:         make(map[string]bool),
				}
			}
			for _, r := range rule.Resources {
				groups[key].resources[r] = true
			}
			for _, v := range rule.Verbs {
				groups[key].verbs[v] = true
			}
		}
	}

	keys := make([]mergeKey, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].apiGroup != keys[j].apiGroup {
			return keys[i].apiGroup < keys[j].apiGroup
		}
		return keys[i].resourceNames < keys[j].resourceNames
	})

	var result []Rule
	for _, key := range keys {
		info := groups[key]

		resources := make([]string, 0, len(info.resources))
		for r := range info.resources {
			resources = append(resources, r)
		}
		sort.Strings(resources)

		verbs := make([]string, 0, len(info.verbs))
		for v := range info.verbs {
			verbs = append(verbs, v)
		}
		sort.Strings(verbs)

		rule := Rule{
			APIGroups: []string{key.apiGroup},
			Resources: resources,
			Verbs:     verbs,
		}
		if len(info.resourceNames) > 0 && info.resourceNames[0] != "" {
			rule.ResourceNames = info.resourceNames
		}
		result = append(result, rule)
	}
	return result
}

// AuthorizationShim describes a third-party admission policy that gates writes to
// resources this operator manages behind a second RBAC check in a "virtual" API
// group: a group with no CRDs and no stored objects, used purely as an
// authorization token. Real permission on the resource is not sufficient. The
// owning operator intercepts the write, runs a SubjectAccessReview against
// VirtualGroup in the request's namespace, and denies the write when it fails.
//
// The virtual group cannot be derived from the resource's own API group. It names
// the operator that owns the gate rather than the resource, and a single gate
// commonly protects several unrelated groups, so the mapping has to be declared.
//
// Granting the companion permission is not a bypass. The gate exists to separate a
// deliberate grant from one OLM aggregated into admin/edit without anyone deciding
// to; declaring the shim here is the deliberate act it asks for.
type AuthorizationShim struct {
	// Policy is the admission policy that enforces the check. Recorded for
	// traceability when a denial has to be matched back to its cause.
	Policy string
	// VirtualGroup is the API group the companion grant must name.
	VirtualGroup string
	// Protects maps a real API group to the resources within it that the policy
	// gates.
	Protects map[string][]string
}

// authorizationShims are the admission gates known to cover resources in this
// catalog. Keep entries narrow: list only resources the gate actually protects,
// because every entry here widens the generated ClusterRole.
//
// Adding an operator that hardens this way is a single entry. Confirm the covered
// resource list against the policy on a live cluster first, with
//
//	oc get validatingadmissionpolicy <policy> -o yaml
//
// and read matchConstraints. Do not infer it from a denial message, which names
// only the resource that happened to be written, and do not use `oc auth can-i`,
// which resolves through discovery and so always answers "no" for a virtual
// resource whether or not the permission is held.
var authorizationShims = []AuthorizationShim{
	{
		// Cluster Observability Operator 1.5.7+ (CVE-2026-111943). Autopilot
		// manages Perses dashboards and datasources in the HCO namespace and in
		// kubevirt-metrics-exporter; without this grant every apply, including the
		// dry-run apply that drift detection performs, is denied.
		//
		// The protected set is protectedResources() in pkg/operator/admission.go on
		// the operator's release-coo-1.5 branch: monitoring.rhobs (monitoringstacks,
		// servicemonitors, prometheuses, prometheusagents, alertmanagers,
		// thanosrulers), observability.openshift.io (observabilityinstallers), and
		// perses.dev (perses, persesdatasources, persesdashboards), each restricted
		// to NamespacedScope.
		//
		// Only perses.dev overlaps this catalog. UIPlugin is deliberately absent:
		// observability.openshift.io is protected only for observabilityinstallers,
		// and UIPlugin is cluster-scoped besides. Our ServiceMonitor and
		// PrometheusRule assets are monitoring.coreos.com, not the monitoring.rhobs
		// fork the policy guards.
		Policy:       "authorize-cr-writes.observability.openshift.io",
		VirtualGroup: "authorization.observability.openshift.io",
		Protects: map[string][]string{
			"perses.dev": {"persesdashboards", "persesdatasources"},
		},
	},
}

// AuthorizationShimRules returns the companion virtual-group grants that
// third-party admission policies require for the resources discovered in fsys.
//
// The rules are derived from the catalog rather than hardcoded, so the grant never
// exceeds what this operator actually writes: a shim entry for a resource no asset
// manages produces nothing. Verbs mirror the real access: create and update for a
// resource an active asset applies, since a policy of this kind evaluates patch as
// update, and delete for one a tombstone retires. A resource that is both gets all
// three; one that is only tombstoned gets delete alone. get, list, and watch are
// never granted, as a virtual group has nothing to read.
func AuthorizationShimRules(fsys fs.FS) ([]Rule, error) {
	managed, err := catalogPresence(fsys)
	if err != nil {
		return nil, err
	}

	var rules []Rule
	for _, shim := range authorizationShims {
		rules = append(rules, shimRules(shim, managed)...)
	}
	return rules, nil
}

// resourcePresence records how the catalog reaches a resource. The two facts
// grant different verbs, so they are kept apart: one that appears only in
// tombstones is deleted and never written, and granting it create and update
// would exceed what this operator does with it.
type resourcePresence struct{ active, tombstoned bool }

// catalogPresence maps "<group>/<resource>" to how the catalog reaches it.
//
// extractResources cannot answer this. For a non-sensitive kind its
// deduplication key ignores the object name, so a resource that is both applied
// and retired collapses into a single entry whose NeedsDelete is flipped in
// place, leaving it indistinguishable from a tombstone-only resource. Scanning
// the two directories under separate seen sets keeps both facts.
func catalogPresence(fsys fs.FS) (map[string]resourcePresence, error) {
	managed := make(map[string]resourcePresence)

	for _, dir := range []struct {
		path      string
		tombstone bool
	}{{"active", false}, {"tombstones", true}} {
		var found []Resource
		if err := scanDirectory(fsys, dir.path, make(map[string]bool), &found, dir.tombstone); err != nil {
			// An absent directory is not an error: a catalog may have no tombstones.
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("failed to scan %s directory: %w", dir.path, err)
		}
		for _, resource := range found {
			group, _, plural := parseGVK(resource.APIVersion, resource.Kind)
			key := group + "/" + plural
			seen := managed[key]
			if dir.tombstone {
				seen.tombstoned = true
			} else {
				seen.active = true
			}
			managed[key] = seen
		}
	}
	return managed, nil
}

// shimRules builds one gate's companion grants, emitting a rule per distinct verb
// set so a tombstoned resource does not hand delete to its untombstoned
// neighbours in the same virtual group.
func shimRules(shim AuthorizationShim, managed map[string]resourcePresence) []Rule {
	byVerbs := make(map[string][]string)
	for group, protected := range shim.Protects {
		for _, plural := range protected {
			seen, ok := managed[group+"/"+plural]
			if !ok {
				continue
			}
			byVerbs[shimVerbs(seen)] = append(byVerbs[shimVerbs(seen)], plural)
		}
	}

	verbSets := make([]string, 0, len(byVerbs))
	for verbs := range byVerbs {
		verbSets = append(verbSets, verbs)
	}
	sort.Strings(verbSets)

	rules := make([]Rule, 0, len(verbSets))
	for _, verbs := range verbSets {
		plurals := byVerbs[verbs]
		sort.Strings(plurals)
		rules = append(rules, Rule{
			APIGroups: []string{shim.VirtualGroup},
			Resources: plurals,
			Verbs:     strings.Split(verbs, ","),
		})
	}
	return rules
}

// shimVerbs returns the comma-joined verb set a presence earns, alphabetical by
// construction so it matches the order of the generated rules.
func shimVerbs(seen resourcePresence) string {
	var verbs []string
	if seen.active {
		verbs = append(verbs, "create")
	}
	if seen.tombstoned {
		verbs = append(verbs, "delete")
	}
	if seen.active {
		verbs = append(verbs, "update")
	}
	return strings.Join(verbs, ",")
}

// DynamicRules returns only the rules derived from managed resource GVKs in the assets.
func DynamicRules(fsys fs.FS) ([]Rule, error) {
	resources, err := extractResources(fsys)
	if err != nil {
		return nil, err
	}
	return generateDynamicRules(resources), nil
}

// AllRules returns the complete set of RBAC rules for the given asset FS:
// static infrastructure rules, transitive rules from managed ClusterRole/Role assets,
// dynamic rules derived from managed resource GVKs, and the companion virtual-group
// grants that third-party admission policies demand alongside them.
//
// fsys must be rooted at the assets directory: it should contain active/ and tombstones/
// as immediate subdirectories. Both os.DirFS("assets") and the embedded assets.EmbeddedFS
// satisfy this contract.
func AllRules(fsys fs.FS) ([]Rule, error) {
	transitive, err := TransitiveRules(fsys)
	if err != nil {
		return nil, err
	}
	dynamic, err := DynamicRules(fsys)
	if err != nil {
		return nil, err
	}
	shims, err := AuthorizationShimRules(fsys)
	if err != nil {
		return nil, err
	}
	rules := append(StaticRules(), transitive...)
	rules = append(rules, dynamic...)
	return append(rules, shims...), nil
}

// parseGVK extracts the API group, version, and plural resource name from an apiVersion
// string and a Kind string.
func parseGVK(apiVersion, kind string) (group, version, resource string) {
	parts := strings.SplitN(apiVersion, "/", 2)
	if len(parts) == 1 {
		// Core API group (e.g. "v1")
		return "", parts[0], pluralize(kind)
	}
	// Named API group (e.g. "hco.kubevirt.io/v1beta1")
	return parts[0], parts[1], pluralize(kind)
}

// pluralize converts a Kind to its lowercase plural resource name.
func pluralize(kind string) string {
	kind = strings.ToLower(kind)
	switch kind {
	case "nodehealthcheck":
		return "nodehealthchecks"
	case "machineconfig":
		return "machineconfigs"
	case "kubedescheduler":
		return "kubedeschedulers"
	case "securitycontextconstraints":
		return "securitycontextconstraints"
	case "networkpolicy":
		return "networkpolicies"
	case "migrationpolicy":
		return "migrationpolicies"
	default:
		if strings.HasSuffix(kind, "s") || strings.HasSuffix(kind, "x") || strings.HasSuffix(kind, "ch") {
			return kind + "es"
		}
		return kind + "s"
	}
}

// preprocessTemplate strips Go template directives and replaces template expressions
// with dummy values so the resulting bytes can be parsed as valid YAML.
func preprocessTemplate(content []byte) []byte {
	// Strip multi-line template comments ({{- /* ... */ -}}) that span multiple lines
	commentRe := regexp.MustCompile(`(?s)\{\{-?\s*/\*.*?\*/\s*-?\}\}`)
	content = commentRe.ReplaceAll(content, nil)

	// Remove lines that are purely template control-flow directives (e.g. {{- if ... }})
	lines := strings.Split(string(content), "\n")
	var filtered []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "{{") && strings.HasSuffix(trimmed, "}}") {
			continue
		}
		filtered = append(filtered, line)
	}
	content = []byte(strings.Join(filtered, "\n"))

	// Replace backtick raw strings (Prometheus template variables embedded in strings)
	backtickRe := regexp.MustCompile("\\{\\{`[^`]*`\\}\\}")
	content = backtickRe.ReplaceAll(content, []byte(`dummy-value`))

	// Replace remaining template expressions with a dummy YAML-safe value
	exprRe := regexp.MustCompile(`\{\{[^}]+\}\}`)
	return exprRe.ReplaceAll(content, []byte(`"dummy-value"`))
}

// parseAssetDoc extracts apiVersion, kind, and metadata.name from a single YAML
// document. Returns ok=false if the document is unparseable or irrelevant.
func parseAssetDoc(docStr string) (apiVersion, kind, name string, ok bool) {
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(docStr), &doc); err != nil {
		return "", "", "", false
	}

	apiVersion, ok1 := doc["apiVersion"].(string)
	kind, ok2 := doc["kind"].(string)
	if !ok1 || !ok2 || apiVersion == "" || kind == "" {
		return "", "", "", false
	}
	if kind == "List" || kind == "CustomResourceDefinition" {
		return "", "", "", false
	}

	if meta, mok := doc["metadata"].(map[string]any); mok {
		name, _ = meta["name"].(string)
	}
	if name == "dummy-value" {
		name = ""
	}
	return apiVersion, kind, name, true
}

// deduplicationKey returns the map key used to deduplicate resources.
// Sensitive kinds include the resource name so each named instance is tracked.
func deduplicationKey(apiVersion, kind, name string) string {
	if sensitiveKinds[kind] && name != "" {
		return apiVersion + "/" + kind + "/" + name
	}
	return apiVersion + "/" + kind
}

// upgradeNeedsDelete marks an already-seen resource as requiring delete permissions.
func upgradeNeedsDelete(resources *[]Resource, apiVersion, kind, name string) {
	matchByName := sensitiveKinds[kind] && name != ""
	for i := range *resources {
		r := &(*resources)[i]
		if r.APIVersion != apiVersion || r.Kind != kind {
			continue
		}
		if matchByName && r.Name != name {
			continue
		}
		r.NeedsDelete = true
		return
	}
}

// processAssetFile extracts Kubernetes GVKs from YAML content (supports multi-doc files).
// For sensitive kinds (SCCs, ClusterRoles, ClusterRoleBindings), each distinct named
// resource gets its own entry so that dynamic rules can be scoped with resourceNames.
func processAssetFile(content []byte, seen map[string]bool, resources *[]Resource, needsDelete bool) {
	for docStr := range strings.SplitSeq(string(content), "\n---\n") {
		docStr = strings.TrimSpace(docStr)
		if docStr == "" {
			continue
		}

		apiVersion, kind, name, ok := parseAssetDoc(docStr)
		if !ok {
			continue
		}

		key := deduplicationKey(apiVersion, kind, name)
		if !seen[key] {
			seen[key] = true
			*resources = append(*resources, Resource{
				APIVersion:  apiVersion,
				Kind:        kind,
				Name:        name,
				NeedsDelete: needsDelete,
			})
		} else if needsDelete {
			upgradeNeedsDelete(resources, apiVersion, kind, name)
		}
	}
}

// scanDirectory walks dir inside fsys and calls processAssetFile for every .yaml / .yaml.tpl.
func scanDirectory(fsys fs.FS, dir string, seen map[string]bool, resources *[]Resource, needsDelete bool) error {
	return fs.WalkDir(fsys, dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(path, ".yaml") && !strings.HasSuffix(path, ".yaml.tpl") {
			return nil
		}

		content, err := fs.ReadFile(fsys, path)
		if err != nil {
			return fmt.Errorf("failed to read %s: %w", path, err)
		}

		if strings.HasSuffix(path, ".tpl") {
			content = preprocessTemplate(content)
		}

		processAssetFile(content, seen, resources, needsDelete)
		return nil
	})
}

// extractResources scans active/ and tombstones/ inside fsys and returns all discovered GVKs.
func extractResources(fsys fs.FS) ([]Resource, error) {
	var resources []Resource
	seen := make(map[string]bool)

	if err := scanDirectory(fsys, "active", seen, &resources, false); err != nil {
		return nil, fmt.Errorf("failed to scan active directory: %w", err)
	}

	if err := scanDirectory(fsys, "tombstones", seen, &resources, true); err != nil {
		// Tolerate a missing tombstones directory (it may be empty or absent)
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("failed to scan tombstones directory: %w", err)
		}
	}

	return resources, nil
}

type normalGroupInfo struct {
	resources   map[string]bool
	needsDelete bool
}

type sensitiveResourceInfo struct {
	names       map[string]bool
	needsDelete bool
}

// managementVerbs returns the standard verb set, optionally including delete.
func managementVerbs(needsDelete bool) []string {
	verbs := []string{"create", "get", "list", "patch", "update", "watch"}
	if needsDelete {
		verbs = append(verbs, "delete")
		sort.Strings(verbs)
	}
	return verbs
}

// scopedSensitiveRules generates rules for a single sensitive resource type
// within an API group. When resource names are known, it produces an unscoped
// create rule plus a scoped management rule; otherwise a single unscoped rule.
func scopedSensitiveRules(group, resource string, info *sensitiveResourceInfo) []Rule {
	names := sortedKeys(info.names)
	if len(names) == 0 {
		return []Rule{{
			APIGroups: []string{group},
			Resources: []string{resource},
			Verbs:     managementVerbs(info.needsDelete),
		}}
	}

	// list and watch are collection-level verbs: Kubernetes requires a
	// metadata.name field selector when they are scoped to resourceNames,
	// but informer-based watches never set one, so these must be unscoped.
	scopedVerbs := []string{"get", "patch", "update"}
	if info.needsDelete {
		scopedVerbs = append(scopedVerbs, "delete")
		sort.Strings(scopedVerbs)
	}
	return []Rule{
		{
			APIGroups: []string{group},
			Resources: []string{resource},
			Verbs:     []string{"create", "list", "watch"},
		},
		{
			APIGroups:     []string{group},
			Resources:     []string{resource},
			ResourceNames: names,
			Verbs:         scopedVerbs,
		},
	}
}

// generateDynamicRules groups discovered resources by API group and produces
// deterministically ordered RBAC rules. Sensitive resource types (SCCs, RBAC)
// are scoped with resourceNames to prevent privilege escalation.
func generateDynamicRules(resources []Resource) []Rule {
	normalGrouped := make(map[string]*normalGroupInfo)
	sensitiveGrouped := make(map[string]map[string]*sensitiveResourceInfo)

	for _, res := range resources {
		group, _, resource := parseGVK(res.APIVersion, res.Kind)
		if sensitiveKinds[res.Kind] {
			addSensitiveResource(sensitiveGrouped, group, resource, res)
			continue
		}
		addNormalResource(normalGrouped, group, resource, res.NeedsDelete)
	}

	return buildDynamicRules(normalGrouped, sensitiveGrouped)
}

func addNormalResource(grouped map[string]*normalGroupInfo, group, resource string, needsDelete bool) {
	info := grouped[group]
	if info == nil {
		info = &normalGroupInfo{resources: make(map[string]bool)}
		grouped[group] = info
	}
	info.resources[resource] = true
	if needsDelete {
		info.needsDelete = true
	}
}

func addSensitiveResource(grouped map[string]map[string]*sensitiveResourceInfo, group, resource string, res Resource) {
	resourceMap := grouped[group]
	if resourceMap == nil {
		resourceMap = make(map[string]*sensitiveResourceInfo)
		grouped[group] = resourceMap
	}
	info := resourceMap[resource]
	if info == nil {
		info = &sensitiveResourceInfo{names: make(map[string]bool)}
		resourceMap[resource] = info
	}
	if res.Name != "" {
		info.names[res.Name] = true
	}
	if res.NeedsDelete {
		info.needsDelete = true
	}
}

func buildDynamicRules(normalGrouped map[string]*normalGroupInfo, sensitiveGrouped map[string]map[string]*sensitiveResourceInfo) []Rule {
	allGroups := make(map[string]bool)
	for g := range normalGrouped {
		allGroups[g] = true
	}
	for g := range sensitiveGrouped {
		allGroups[g] = true
	}

	var rules []Rule
	for _, group := range sortedKeys(allGroups) {
		if info, ok := normalGrouped[group]; ok {
			rules = append(rules, Rule{
				APIGroups: []string{group},
				Resources: sortedKeys(info.resources),
				Verbs:     managementVerbs(info.needsDelete),
			})
		}

		if resourceMap, ok := sensitiveGrouped[group]; ok {
			for _, resource := range sortedKeys(mapKeys(resourceMap)) {
				rules = append(rules, scopedSensitiveRules(group, resource, resourceMap[resource])...)
			}
		}
	}

	return rules
}

func mapKeys[V any](m map[string]V) map[string]bool {
	keys := make(map[string]bool, len(m))
	for k := range m {
		keys[k] = true
	}
	return keys
}

func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

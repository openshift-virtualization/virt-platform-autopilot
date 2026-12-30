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

package main

import (
	"reflect"
	"slices"
	"testing"

	embeddedassets "github.com/kubevirt/virt-platform-autopilot/assets"
	"github.com/kubevirt/virt-platform-autopilot/pkg/rbac"
)

// TestCSVCarriesNamespacedInspectionPermissions covers the OLM install path.
// Publication is deliberately not in the ClusterRole, so the bundle has to
// deliver it as namespaced permissions. Without them the service account can
// create the reserved ConfigMaps through the cluster-wide create grant but
// cannot read them back, and publication fails on its first get every round.
func TestCSVCarriesNamespacedInspectionPermissions(t *testing.T) {
	rules, err := rbac.AllRules(embeddedassets.EmbeddedFS)
	if err != nil {
		t.Fatal(err)
	}

	csv := buildCSV(configuration{
		csvVersion:      "1.0.0",
		namespace:       "openshift-cnv",
		operatorImage:   "quay.io/test/autopilot:test",
		operatorVersion: "1.0.0",
		pullPolicy:      "IfNotPresent",
	}, nil, rules)

	if len(csv.Spec.Install.Spec.Permissions) != 1 {
		t.Fatalf("CSV namespaced permissions = %#v, want exactly one service account entry", csv.Spec.Install.Spec.Permissions)
	}
	granted := csv.Spec.Install.Spec.Permissions[0]
	if granted.ServiceAccountName != "virt-platform-autopilot" {
		t.Fatalf("namespaced permissions bound to %q", granted.ServiceAccountName)
	}

	var found bool
	for _, rule := range granted.Rules {
		// ConfigMaps are a core API type: a rule naming them under any other
		// group grants nothing here, so it must not satisfy this check.
		if !slices.Equal(rule.APIGroups, []string{""}) || !slices.Contains(rule.Resources, "configmaps") {
			continue
		}
		found = true
		if !reflect.DeepEqual(rule.ResourceNames, rbac.InspectionConfigMaps) {
			t.Fatalf("inspection rule is not name-scoped to the reserved objects: %#v", rule)
		}
		for _, verb := range []string{"get", "update", "patch", "delete"} {
			if !slices.Contains(rule.Verbs, verb) {
				t.Fatalf("inspection rule is missing verb %q: %#v", verb, rule)
			}
		}
	}
	if !found {
		t.Fatalf("CSV grants no namespaced ConfigMap access: %#v", granted.Rules)
	}

	assertInspectionDeleteStaysNamespaced(t, csv)
}

// assertInspectionDeleteStaysNamespaced rejects a cluster-scoped rule that can
// delete the reserved objects. An unscoped or wildcard rule covers them just
// as a named one does, so this checks coverage rather than names.
//
// Only delete is checked. Autopilot manages ConfigMap assets, so the
// catalog-derived rules already grant get/list/watch/create/patch/update on
// ConfigMaps cluster-wide; delete is the verb the namespaced Role withholds
// from every other namespace, and the one that makes an HCO-owned inspection
// object removable.
func assertInspectionDeleteStaysNamespaced(t *testing.T, csv ClusterServiceVersion) {
	t.Helper()
	for _, permissions := range csv.Spec.Install.Spec.ClusterPermissions {
		for _, rule := range permissions.Rules {
			if !covers(rule.Resources, "configmaps") || !covers(rule.Verbs, "delete") {
				continue
			}
			// A name-scoped rule is safe as long as it names neither reserved
			// object; an unscoped one reaches both.
			for _, reserved := range rbac.InspectionConfigMaps {
				if len(rule.ResourceNames) == 0 || slices.Contains(rule.ResourceNames, reserved) {
					t.Fatalf("cluster-wide delete on %q reaches the inspection ConfigMaps; publication must stay namespaced: %#v", reserved, rule)
				}
			}
		}
	}
}

// covers reports whether an RBAC list grants item, treating "*" as every item.
func covers(list []string, item string) bool {
	return slices.Contains(list, item) || slices.Contains(list, "*")
}

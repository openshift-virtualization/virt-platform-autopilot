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
	"slices"
	"testing"

	embeddedassets "github.com/kubevirt/virt-platform-autopilot/assets"
	"github.com/kubevirt/virt-platform-autopilot/pkg/rbac"
)

// TestCSVCarriesPersesAuthorizationShimGrant guards a rule that looks like a
// mistake and is not.
//
// authorization.observability.openshift.io serves no resources: it has no CRD,
// no discovery entry, and nothing to resolve a name against. Cluster
// Observability Operator 1.5.7 and later uses it as an authorization token,
// denying every write to a Perses CR whose writer lacks permission in it. Our
// real perses.dev grant is not sufficient.
//
// So a linter that checks every apiGroup resolves, or an ordinary cleanup of
// what reads as dead RBAC, would remove this rule and be right by every local
// signal. Removing it silently breaks every Perses dashboard and datasource
// Autopilot manages, including the dry-run applies drift detection performs,
// and the operator reports Virtualization degraded until it is restored.
//
// This repository commits no bundle, so a reviewer cannot see the OLM effect of
// an RBAC change in a diff. This test is the only place that effect is pinned.
func TestCSVCarriesPersesAuthorizationShimGrant(t *testing.T) {
	rules, err := rbac.AllRules(embeddedassets.EmbeddedFS)
	if err != nil {
		t.Fatalf("failed to build rules from embedded assets: %v", err)
	}

	permissions := buildClusterPermissions(rules)
	if len(permissions) != 1 {
		t.Fatalf("expected a single cluster permission block, got %d", len(permissions))
	}

	var found bool
	for _, rule := range permissions[0].Rules {
		if !slices.Contains(rule.APIGroups, "authorization.observability.openshift.io") {
			continue
		}
		found = true
		for _, resource := range []string{"persesdashboards", "persesdatasources"} {
			if !slices.Contains(rule.Resources, resource) {
				t.Errorf("shim grant omits %s; writes to it will be denied by COO admission", resource)
			}
		}
		for _, verb := range []string{"create", "update"} {
			if !slices.Contains(rule.Verbs, verb) {
				t.Errorf("shim grant omits %q; applies will be denied by COO admission", verb)
			}
		}
	}

	if !found {
		t.Error("the CSV carries no authorization.observability.openshift.io grant. " +
			"It is not dead RBAC: COO 1.5.7+ denies every Perses write without it. " +
			"See pkg/rbac.authorizationShims and docs/external-apis.md.")
	}
}

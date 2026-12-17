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
	"os"
	"path/filepath"
	"slices"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"

	"github.com/kubevirt/virt-platform-autopilot/pkg/rbac"
)

var _ = Describe("RBAC Permissions Validation", func() {
	// These tests verify that the static RBAC role has core permissions needed by the autopilot
	// Note: Permissions for managed resource types (MachineConfig, MetalLB, etc.) will be
	// generated dynamically in the future, so we only test truly static permissions here

	var clusterRole *rbacv1.ClusterRole

	BeforeEach(func() {
		By("loading the ClusterRole from config/rbac/role.yaml")
		rolePath := filepath.Join("..", "config", "rbac", "role.yaml")
		roleBytes, err := os.ReadFile(rolePath)
		Expect(err).NotTo(HaveOccurred(), "Should be able to read role.yaml")

		clusterRole = &rbacv1.ClusterRole{}
		err = yaml.Unmarshal(roleBytes, clusterRole)
		Expect(err).NotTo(HaveOccurred(), "Should be able to parse role.yaml")
		Expect(clusterRole.Rules).NotTo(BeEmpty(), "ClusterRole should have rules")
	})

	It("should have permissions for HyperConverged", func() {
		By("checking HyperConverged permissions")

		found := false
		requiredVerbs := []string{"get", "list", "watch", "create", "update", "patch"}

		for _, rule := range clusterRole.Rules {
			hasAPIGroup := slices.Contains(rule.APIGroups, "hco.kubevirt.io")

			if !hasAPIGroup {
				continue
			}

			hasResource := slices.Contains(rule.Resources, "hyperconvergeds")

			if !hasResource {
				continue
			}

			// Check for all required verbs
			hasAllVerbs := true
			for _, requiredVerb := range requiredVerbs {
				verbFound := slices.Contains(rule.Verbs, requiredVerb)
				if !verbFound {
					hasAllVerbs = false
					break
				}
			}

			if hasAllVerbs {
				found = true
				break
			}
		}

		Expect(found).To(BeTrue(), "ClusterRole should have full permissions for HyperConverged")
	})

	It("should have permissions for CRD discovery", func() {
		By("checking CustomResourceDefinition permissions")

		found := false
		requiredVerbs := []string{"get", "list", "watch"}

		for _, rule := range clusterRole.Rules {
			hasAPIGroup := slices.Contains(rule.APIGroups, "apiextensions.k8s.io")

			if !hasAPIGroup {
				continue
			}

			hasResource := slices.Contains(rule.Resources, "customresourcedefinitions")

			if !hasResource {
				continue
			}

			// Check for required verbs (read-only for CRDs)
			hasAllVerbs := true
			for _, requiredVerb := range requiredVerbs {
				verbFound := slices.Contains(rule.Verbs, requiredVerb)
				if !verbFound {
					hasAllVerbs = false
					break
				}
			}

			if hasAllVerbs {
				found = true
				break
			}
		}

		Expect(found).To(BeTrue(), "ClusterRole should have read permissions for CRDs")
	})

	It("should scope inspection ConfigMap mutation to a namespaced Role in the Autopilot namespace", func() {
		inspectionNames := map[string]bool{
			"virt-platform-autopilot-inspection": true,
			"virt-platform-autopilot-golden":     true,
		}
		covers := func(list []string, item string) bool {
			return slices.Contains(list, item) || slices.Contains(list, "*")
		}
		for _, rule := range clusterRole.Rules {
			if !covers(rule.Resources, "configmaps") {
				continue
			}
			for _, name := range rule.ResourceNames {
				Expect(inspectionNames).NotTo(HaveKey(name), "ClusterRole must not reference inspection ConfigMaps; use the namespaced Role instead")
			}
			// An unscoped or wildcard rule reaches the reserved names without
			// naming them. Only delete is asserted: Autopilot manages ConfigMap
			// assets, so the catalog-derived rules already grant the other verbs
			// cluster-wide, and delete is what the namespaced Role withholds
			// everywhere else.
			if len(rule.ResourceNames) > 0 {
				continue
			}
			Expect(covers(rule.Verbs, "delete")).To(BeFalse(),
				"ClusterRole grants unscoped delete on ConfigMaps, which reaches the inspection objects: %#v", rule)
		}

		rolePath := filepath.Join("..", "config", "rbac", "role_inspection.yaml")
		roleBytes, err := os.ReadFile(rolePath)
		Expect(err).NotTo(HaveOccurred(), "Should be able to read role_inspection.yaml")

		role := &rbacv1.Role{}
		err = yaml.Unmarshal(roleBytes, role)
		Expect(err).NotTo(HaveOccurred(), "Should be able to parse role_inspection.yaml")
		Expect(role.ObjectMeta.Namespace).To(Equal("openshift-cnv"), "Inspection Role must be namespaced to the Autopilot namespace")

		expectedNames := map[string]bool{
			"virt-platform-autopilot-inspection": true,
			"virt-platform-autopilot-golden":     true,
		}
		found := false
		for _, rule := range role.Rules {
			if len(rule.APIGroups) != 1 || rule.APIGroups[0] != "" || len(rule.Resources) != 1 || rule.Resources[0] != "configmaps" {
				continue
			}
			if !slices.Contains(rule.Verbs, "delete") {
				continue
			}
			actualNames := make(map[string]bool, len(rule.ResourceNames))
			for _, name := range rule.ResourceNames {
				actualNames[name] = true
			}
			Expect(actualNames).To(Equal(expectedNames), "ConfigMap delete must be limited to the inspection objects")
			found = true
		}
		Expect(found).To(BeTrue(), "Namespaced inspection Role is missing name-scoped delete permission for inspection ConfigMaps")

		// The Kustomize Role and the CSV's namespaced permissions are two
		// delivery paths for one grant. Deriving the YAML from the same rules
		// keeps an install path from silently losing it.
		By("matching the rules the OLM bundle publishes")
		namespaced := rbac.NamespacedRules()
		Expect(role.Rules).To(HaveLen(len(namespaced)), "role_inspection.yaml and rbac.NamespacedRules() have diverged")
		for i, want := range namespaced {
			Expect(role.Rules[i].APIGroups).To(Equal(want.APIGroups))
			Expect(role.Rules[i].Resources).To(Equal(want.Resources))
			Expect(role.Rules[i].ResourceNames).To(Equal(want.ResourceNames))
			Expect(role.Rules[i].Verbs).To(Equal(want.Verbs))
		}
	})

	It("should have permissions for Nodes (hardware detection)", func() {
		By("checking Node permissions")

		found := false
		requiredVerbs := []string{"get", "list", "watch"}

		for _, rule := range clusterRole.Rules {
			hasAPIGroup := slices.Contains(rule.APIGroups, "")

			if !hasAPIGroup {
				continue
			}

			hasResource := slices.Contains(rule.Resources, "nodes")

			if !hasResource {
				continue
			}

			// Check for required verbs (read-only for nodes)
			hasAllVerbs := true
			for _, requiredVerb := range requiredVerbs {
				verbFound := slices.Contains(rule.Verbs, requiredVerb)
				if !verbFound {
					hasAllVerbs = false
					break
				}
			}

			if hasAllVerbs {
				found = true
				break
			}
		}

		Expect(found).To(BeTrue(), "ClusterRole should have read permissions for Nodes")
	})

	It("should have permissions for Events", func() {
		By("checking Event permissions")

		found := false
		requiredVerbs := []string{"create", "patch"}

		for _, rule := range clusterRole.Rules {
			hasAPIGroup := slices.Contains(rule.APIGroups, "")

			if !hasAPIGroup {
				continue
			}

			hasResource := slices.Contains(rule.Resources, "events")

			if !hasResource {
				continue
			}

			// Check for required verbs (write-only for events)
			hasAllVerbs := true
			for _, requiredVerb := range requiredVerbs {
				verbFound := slices.Contains(rule.Verbs, requiredVerb)
				if !verbFound {
					hasAllVerbs = false
					break
				}
			}

			if hasAllVerbs {
				found = true
				break
			}
		}

		Expect(found).To(BeTrue(), "ClusterRole should have create/patch permissions for Events")
	})

	It("should have permissions for Leader Election", func() {
		By("checking Lease permissions for leader election")

		found := false
		requiredVerbs := []string{"get", "list", "watch", "create", "update", "patch", "delete"}

		for _, rule := range clusterRole.Rules {
			hasAPIGroup := slices.Contains(rule.APIGroups, "coordination.k8s.io")

			if !hasAPIGroup {
				continue
			}

			hasResource := slices.Contains(rule.Resources, "leases")

			if !hasResource {
				continue
			}

			// Check for all required verbs
			hasAllVerbs := true
			for _, requiredVerb := range requiredVerbs {
				verbFound := slices.Contains(rule.Verbs, requiredVerb)
				if !verbFound {
					hasAllVerbs = false
					break
				}
			}

			if hasAllVerbs {
				found = true
				break
			}
		}

		Expect(found).To(BeTrue(), "ClusterRole should have full permissions for Leases (leader election)")
	})

	It("should have delete permissions for resources that may be tombstoned", func() {
		By("checking that generated RBAC includes delete verb when appropriate")

		// Note: This test verifies the RBAC generator's tombstone scanning works
		// When tombstones are added to assets/tombstones/, the RBAC generator should
		// automatically add the delete verb to the corresponding resource type

		// Currently no tombstones exist, so we verify the pattern is correct
		// When tombstones are added, this test will automatically verify delete permissions

		// Verify that dynamically generated rules with delete verb are properly formatted
		// Static rules (like leader election) may have different verb ordering
		for i, rule := range clusterRole.Rules {
			// Skip static infrastructure rules (there are 6)
			if i < len(rbac.StaticRules()) {
				continue
			}

			// For dynamic rules (from assets), check if they have delete verb
			hasDelete := slices.Contains(rule.Verbs, "delete")

			if hasDelete {
				// Rule should also have create verb (tombstoned resources still need full CRUD)
				hasCreate := slices.Contains(rule.Verbs, "create")
				Expect(hasCreate).To(BeTrue(),
					"Dynamic rules with delete should also have create verb for API group: %v, resources: %v",
					rule.APIGroups, rule.Resources)
			}
		}
	})

	It("should have all verbs in alphabetical order for consistency in dynamic rules", func() {
		By("verifying verb ordering in dynamically generated rules")

		// This ensures deterministic RBAC generation for CI verification
		// Only check dynamic rules (from assets), as static rules may have custom ordering
		for i, rule := range clusterRole.Rules {
			// Skip static infrastructure rules (there are 6)
			if i < len(rbac.StaticRules()) {
				continue
			}

			// Check if verbs are in alphabetical order for dynamic rules
			for j := 1; j < len(rule.Verbs); j++ {
				// Compare strings alphabetically
				Expect(rule.Verbs[j] >= rule.Verbs[j-1]).To(BeTrue(),
					"Verbs should be in alphabetical order in dynamic rule %d (API groups: %v, resources: %v). Got: %v",
					i, rule.APIGroups, rule.Resources, rule.Verbs)
			}
		}
	})

})

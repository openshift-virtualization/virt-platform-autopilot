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

package util

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/kubevirt/virt-platform-autopilot/pkg/observability"
)

func TestCRDChecker_IsCRDInstalled(t *testing.T) {
	tests := []struct {
		name       string
		crdName    string
		crdExists  bool
		wantExists bool
		wantErr    bool
	}{
		{
			name:       "CRD exists",
			crdName:    "foos.example.com",
			crdExists:  true,
			wantExists: true,
			wantErr:    false,
		},
		{
			name:       "CRD does not exist",
			crdName:    "bars.example.com",
			crdExists:  false,
			wantExists: false,
			wantErr:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			_ = apiextensionsv1.AddToScheme(scheme)

			var objects []client.Object
			if tt.crdExists {
				crd := &apiextensionsv1.CustomResourceDefinition{}
				crd.SetName(tt.crdName)
				objects = append(objects, crd)
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objects...).
				Build()

			checker := NewCRDChecker(fakeClient)
			ctx := context.Background()

			exists, err := checker.IsCRDInstalled(ctx, tt.crdName)

			if (err != nil) != tt.wantErr {
				t.Errorf("IsCRDInstalled() error = %v, wantErr %v", err, tt.wantErr)
				return
			}

			if exists != tt.wantExists {
				t.Errorf("IsCRDInstalled() exists = %v, want %v", exists, tt.wantExists)
			}
		})
	}
}

func TestCRDChecker_CacheFunctionality(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = apiextensionsv1.AddToScheme(scheme)

	crd := &apiextensionsv1.CustomResourceDefinition{}
	crd.SetName("foos.example.com")

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(crd).
		Build()

	checker := NewCRDChecker(fakeClient)
	ctx := context.Background()

	// First call - should query API and cache
	exists1, err := checker.IsCRDInstalled(ctx, "foos.example.com")
	if err != nil {
		t.Fatalf("First IsCRDInstalled() failed: %v", err)
	}
	if !exists1 {
		t.Fatal("Expected CRD to exist")
	}

	// Second call - should use cache
	exists2, err := checker.IsCRDInstalled(ctx, "foos.example.com")
	if err != nil {
		t.Fatalf("Second IsCRDInstalled() failed: %v", err)
	}
	if !exists2 {
		t.Fatal("Expected CRD to exist (from cache)")
	}

	// Verify cache hit
	if exists1 != exists2 {
		t.Error("Cache should return same result")
	}
}

func TestCRDChecker_CacheExpiration(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = apiextensionsv1.AddToScheme(scheme)

	crd := &apiextensionsv1.CustomResourceDefinition{}
	crd.SetName("foos.example.com")

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(crd).
		Build()

	checker := NewCRDChecker(fakeClient)
	// Set very short TTL for testing
	checker.cache.ttl = 10 * time.Millisecond

	ctx := context.Background()

	// First call - populate cache
	exists1, err := checker.IsCRDInstalled(ctx, "foos.example.com")
	if err != nil || !exists1 {
		t.Fatal("Initial check failed")
	}

	// Wait for cache to expire
	time.Sleep(20 * time.Millisecond)

	// Cache should have expired, will query API again
	exists2, err := checker.IsCRDInstalled(ctx, "foos.example.com")
	if err != nil || !exists2 {
		t.Fatal("Check after expiration failed")
	}
}

func TestCRDChecker_InvalidateCache(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = apiextensionsv1.AddToScheme(scheme)

	crd := &apiextensionsv1.CustomResourceDefinition{}
	crd.SetName("foos.example.com")

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(crd).
		Build()

	checker := NewCRDChecker(fakeClient)
	ctx := context.Background()

	// Populate cache
	_, _ = checker.IsCRDInstalled(ctx, "foos.example.com")
	_, _ = checker.IsCRDInstalled(ctx, "bars.example.com")

	// Check cache has entries
	if len(checker.cache.entries) != 2 {
		t.Fatalf("Expected 2 cache entries, got %d", len(checker.cache.entries))
	}

	// Invalidate specific entry
	checker.InvalidateCache("foos.example.com")

	if len(checker.cache.entries) != 1 {
		t.Errorf("Expected 1 cache entry after specific invalidation, got %d", len(checker.cache.entries))
	}

	// Invalidate all
	checker.InvalidateCache("")

	if len(checker.cache.entries) != 0 {
		t.Errorf("Expected 0 cache entries after full invalidation, got %d", len(checker.cache.entries))
	}
}

func TestCRDChecker_ConcurrentAccess(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = apiextensionsv1.AddToScheme(scheme)

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		Build()

	checker := NewCRDChecker(fakeClient)
	ctx := context.Background()

	// Test concurrent access to cache (should not race)
	done := make(chan bool)
	for range 10 {
		go func() {
			_, _ = checker.IsCRDInstalled(ctx, "test.example.com")
			done <- true
		}()
	}

	for range 10 {
		<-done
	}

	// If we got here without a race detector panic, test passed
}

func TestCRDChecker_IsCRDInstalled_DoesNotEmitMetrics(t *testing.T) {
	observability.MissingDependency.Reset()

	scheme := runtime.NewScheme()
	_ = apiextensionsv1.AddToScheme(scheme)

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		Build()

	checker := NewCRDChecker(fakeClient)
	ctx := context.Background()

	_, err := checker.IsCRDInstalled(ctx, "bars.example.com")
	if err != nil {
		t.Fatalf("IsCRDInstalled() failed: %v", err)
	}

	if err := testutil.CollectAndCompare(observability.MissingDependency, strings.NewReader("")); err != nil {
		t.Fatalf("IsCRDInstalled() should not emit missing_dependency metrics: %v", err)
	}
}

func TestCRDChecker_ReportDependencyMetric(t *testing.T) {
	observability.MissingDependency.Reset()
	observability.DependencyOptedIn.Reset()

	checker := NewCRDChecker(fake.NewClientBuilder().Build())

	checker.ReportDependencyMetric("metallbs.metallb.io", true, true)

	// Both series must carry the same GVK labels, otherwise the
	// VirtPlatformAutopilotDependencyMissing join never matches.
	expected := `
		# HELP kubevirt_autopilot_missing_dependency Indicates missing optional CRDs (1=missing, 0=present)
		# TYPE kubevirt_autopilot_missing_dependency gauge
		kubevirt_autopilot_missing_dependency{group="metallb.io",kind="Metallb",version="v1"} 1
	`
	if err := testutil.CollectAndCompare(observability.MissingDependency, strings.NewReader(expected)); err != nil {
		t.Fatalf("ReportDependencyMetric() unexpected metrics: %v", err)
	}

	expected = `
		# HELP kubevirt_autopilot_dependency_opted_in Indicates whether the feature requiring a managed CRD is enabled (1=enabled, 0=not enabled)
		# TYPE kubevirt_autopilot_dependency_opted_in gauge
		kubevirt_autopilot_dependency_opted_in{group="metallb.io",kind="Metallb",version="v1"} 1
	`
	if err := testutil.CollectAndCompare(observability.DependencyOptedIn, strings.NewReader(expected)); err != nil {
		t.Fatalf("ReportDependencyMetric() unexpected opt-in metrics: %v", err)
	}
}

// Test that cache methods are thread-safe
func TestCRDCache_ThreadSafety(t *testing.T) {
	cache := &crdCache{
		entries: make(map[string]*cacheEntry),
		ttl:     30 * time.Second,
	}

	done := make(chan bool)

	// Concurrent writers
	for i := range 5 {
		go func(n int) {
			cache.set(string(rune('A'+n)), true)
			done <- true
		}(i)
	}

	// Concurrent readers
	for range 5 {
		go func() {
			_, _ = cache.get("A")
			done <- true
		}()
	}

	// Wait for all goroutines
	for range 10 {
		<-done
	}

	// If no race detector panic, test passed
}

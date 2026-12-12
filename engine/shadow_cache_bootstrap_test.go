package engine

import (
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"
)

func TestShadowCacheBootstrapRuntimeDescriptorMatchesBulkCatalog(t *testing.T) {
	t.Parallel()

	// Each variant changes one field from its family's base key. Dropping any
	// of those fields from the runtime identity aliases two descriptors.
	keys := []WatchKey{
		NewB524WatchKey(0x15, 0x06, 0x04, 0x01, 0x0123), // group
		NewB509WatchKey(0x09, 0x0200),                   // target
		NewB524WatchKey(0x15, 0x06, 0x03, 0x01, 0x0123), // B524 base
		NewB524WatchKey(0x16, 0x06, 0x03, 0x01, 0x0123), // target
		NewB509WatchKey(0x08, 0x0201),                   // register address
		NewB524WatchKey(0x15, 0x07, 0x03, 0x01, 0x0123), // opcode
		NewB524WatchKey(0x15, 0x06, 0x03, 0x00, 0x0123), // instance
		NewB509WatchKey(0x08, 0x0200),                   // B509 base
		NewB524WatchKey(0x15, 0x06, 0x03, 0x01, 0x0124), // register address
	}
	descriptors := make([]WatchDescriptor, 0, len(keys))
	for i, key := range keys {
		descriptor := bootstrapTestDescriptor(key)
		descriptor.DecoderID = fmt.Sprintf("test.runtime.%d", i)
		descriptors = append(descriptors, descriptor)
	}
	wantCatalog, err := NewWatchCatalog(descriptors, donorCollaborator{})
	if err != nil {
		t.Fatal(err)
	}
	wantActivations := NewWatchActivationSet(wantCatalog)
	catalog, activations := testShadowCatalogAndActivations(t, nil, WatchActivationSourcePoller)
	cache := NewShadowCache(ShadowCacheOptions{Catalog: catalog, Activations: activations})
	for i, descriptor := range descriptors {
		sources := []WatchActivationSource{WatchActivationSourceTooling}
		if i%2 == 0 {
			sources = append(sources, WatchActivationSourcePoller, WatchActivationSourceTooling)
		}
		if err := cache.BootstrapRuntimeDescriptor(descriptor, sources...); err != nil {
			t.Fatal(err)
		}
		for _, source := range sources {
			if err := wantActivations.Activate(source, descriptor.Key); err != nil {
				t.Fatal(err)
			}
		}
	}
	if got, want := cache.catalog.Descriptors(), wantCatalog.Descriptors(); !reflect.DeepEqual(got, want) {
		t.Fatalf("runtime descriptors = %v; want bulk catalog order and contents %v", got, want)
	}
	for _, key := range keys {
		if got, want := cache.Observe(key), wantActivations.Observe(key); !reflect.DeepEqual(got, want) {
			t.Errorf("Observe(%s) = %+v; want %+v", key, got, want)
		}
	}
}

func TestShadowCacheBootstrapRuntimeDescriptorKeepsSnapshotsIndependent(t *testing.T) {
	t.Parallel()

	seed := NewB509WatchKey(0x08, 0x0200)
	incoming := NewB524WatchKey(0x15, 0x06, 0x03, 0x01, 0x0123)
	outside := NewB509WatchKey(0x08, 0x0201)
	initial, _ := testShadowCatalogAndActivations(t, []WatchKey{seed}, WatchActivationSourceTooling)
	_, supplied := testShadowCatalogAndActivations(t, []WatchKey{seed, incoming, outside}, WatchActivationSourceTooling)
	supplied.Observe(seed)

	cache := NewShadowCache(ShadowCacheOptions{Catalog: initial, Activations: supplied})
	callerKey := incoming
	ttl := 4 * time.Second
	descriptor := bootstrapTestDescriptor(&callerKey)
	descriptor.FreshnessTTL = &ttl
	if err := cache.BootstrapRuntimeDescriptor(descriptor, WatchActivationSourcePoller); err != nil {
		t.Fatal(err)
	}

	callerKey.RegisterAddress++
	ttl = time.Minute
	view, ok := cache.catalog.Descriptor(incoming)
	if !ok || view.FreshnessTTL == nil || *view.FreshnessTTL != 4*time.Second {
		t.Fatalf("runtime catalog did not retain the original key and TTL: %+v", view)
	}
	*view.FreshnessTTL = time.Second
	view, _ = cache.catalog.Descriptor(incoming)
	if *view.FreshnessTTL != 4*time.Second {
		t.Fatalf("mutating the returned descriptor changed the catalog TTL to %v", *view.FreshnessTTL)
	}
	if got := initial.Descriptors(); len(got) != 1 || got[0].Key != seed {
		t.Fatalf("registration changed supplied catalog: %v", got)
	}
	if got := cache.activations.Summary(); got != (WatchObservationSummary{}) {
		t.Fatalf("runtime activation set didn't start with fresh counters: %+v", got)
	}
	if got := supplied.Summary().ActiveTotal; got != 1 {
		t.Fatalf("supplied activation set active count = %d; want 1", got)
	}
	if got := cache.activations.ActiveSources(outside); len(got) != 0 {
		t.Fatalf("activation outside the updated catalog was carried over: %v", got)
	}
	if got := cache.activations.ActiveSources(incoming); !slices.Equal(got, []WatchActivationSource{WatchActivationSourcePoller, WatchActivationSourceTooling}) {
		t.Fatalf("incoming activation sources = %v; want poller and tooling", got)
	}
	if got := supplied.ActiveSources(incoming); !slices.Equal(got, []WatchActivationSource{WatchActivationSourceTooling}) {
		t.Fatalf("registration changed supplied activation sources: %v", got)
	}

	supplied.Deactivate(WatchActivationSourceTooling, seed)
	if got := cache.activations.ActiveSources(seed); !slices.Equal(got, []WatchActivationSource{WatchActivationSourceTooling}) {
		t.Fatalf("deactivating the supplied set changed runtime seed sources: %v", got)
	}
	seedDescriptor, _ := initial.Descriptor(seed)
	if err := cache.BootstrapRuntimeDescriptor(seedDescriptor, WatchActivationSourceOperator); err != nil {
		t.Fatal(err)
	}
	if got := supplied.ActiveSources(seed); len(got) != 0 {
		t.Fatalf("runtime source addition changed supplied seed sources: %v", got)
	}
}

func TestShadowCacheBootstrapRuntimeDescriptorKeepsStateOnInvalidDescriptor(t *testing.T) {
	t.Parallel()

	key := NewB509WatchKey(0x08, 0x0200)
	catalog, activations := testShadowCatalogAndActivations(t, nil, WatchActivationSourceTooling)
	cache := NewShadowCache(ShadowCacheOptions{Catalog: catalog, Activations: activations})
	fallback := bootstrapTestDescriptor(key)
	fallback.DecoderID = runtimeDescriptorDecoderPassiveFallback
	if err := cache.BootstrapRuntimeDescriptor(fallback, WatchActivationSourceTooling); err != nil {
		t.Fatal(err)
	}
	originalCatalog, originalActivations := cache.catalog, cache.activations
	invalidation := cache.Invalidate(ShadowInvalidation{Key: key})
	wantSummary := cache.WatchSummary()
	wantEligibility := cache.SnapshotEligibility(key)

	for _, invalidKey := range []WatchKey{key, NewB509WatchKey(0x08, 0x0201)} {
		invalid := bootstrapTestDescriptor(invalidKey)
		invalid.FreshnessProfile = WatchFreshnessProfileConfig
		_, wantErr := NewWatchCatalog([]WatchDescriptor{invalid}, donorCollaborator{})
		if err := cache.BootstrapRuntimeDescriptor(invalid, WatchActivationSourcePoller); err == nil || wantErr == nil || err.Error() != wantErr.Error() {
			t.Fatalf("bootstrap error = %v; want catalog validation error %v", err, wantErr)
		}
		if cache.catalog != originalCatalog || cache.activations != originalActivations {
			t.Fatal("invalid registration replaced catalog or activations")
		}
		if got := cache.activations.ActiveSources(key); !slices.Equal(got, []WatchActivationSource{WatchActivationSourceTooling}) {
			t.Fatalf("invalid registration changed activation sources: %v", got)
		}
		if got := cache.WatchSummary(); !reflect.DeepEqual(got, wantSummary) {
			t.Fatalf("invalid registration changed watch summary to %+v; want %+v", got, wantSummary)
		}
		if got := cache.SnapshotEligibility(key); got != wantEligibility || got.Generation != invalidation.Generation {
			t.Fatalf("invalid registration changed invalidated snapshot to %+v; want %+v", got, wantEligibility)
		}
	}
}

func BenchmarkShadowCacheBootstrapRuntimeDescriptors(b *testing.B) {
	for _, size := range []int{32, 167, 512} {
		b.Run(fmt.Sprintf("keys=%d", size), func(b *testing.B) {
			descriptors := make([]WatchDescriptor, 0, size)
			for i := size - 1; i >= 0; i-- {
				var key WatchKey = NewB524WatchKey(0x15, 0x06, 0x03, byte(i%3), uint16(0x100+i))
				if i%2 == 0 {
					key = NewB509WatchKey(0x08, uint16(0x200+i))
				}
				descriptors = append(descriptors, bootstrapTestDescriptor(key))
			}
			catalog, err := NewWatchCatalog(nil, donorCollaborator{})
			if err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				cache := NewShadowCache(ShadowCacheOptions{Catalog: catalog})
				for j, descriptor := range descriptors {
					source := WatchActivationSourcePoller
					if j%3 == 0 {
						source = WatchActivationSourceTooling
					}
					if err := cache.BootstrapRuntimeDescriptor(descriptor, source); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}

func bootstrapTestDescriptor(key WatchKey) WatchDescriptor {
	return WatchDescriptor{
		Key:               key,
		SemanticClass:     WatchSemanticClassState,
		FreshnessProfile:  WatchFreshnessProfileStateFast,
		DecoderID:         "test.runtime",
		CorrelationPolicy: WatchCorrelationPolicyRequestResponse,
		DirectApplyPolicy: WatchDirectApplyPolicyStateDefault,
	}
}

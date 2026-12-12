package engine

import (
	"fmt"
	"maps"
	"sort"
)

// BootstrapRuntimeDescriptor registers a descriptor/source pair into the runtime
// catalog+activation graph so shadow reads/writes can participate for keys that
// were discovered after cache construction.
func (cache *ShadowCache) BootstrapRuntimeDescriptor(descriptor WatchDescriptor, sources ...WatchActivationSource) error {
	if cache == nil {
		return fmt.Errorf("shadow cache unavailable")
	}

	// cache.catalog is replaced under cache.mu. Copy the collaborator before
	// normalizing so a concurrent bootstrap does not race that pointer.
	cache.mu.Lock()
	collaborator := cache.collaborator()
	cache.mu.Unlock()
	normalized, err := normalizeWatchDescriptor(collaborator, descriptor)
	if err != nil {
		return err
	}
	if normalized.Key == nil {
		return fmt.Errorf("shadow runtime bootstrap missing key")
	}

	activationSources := dedupeWatchActivationSources(sources)
	if len(activationSources) == 0 {
		activationSources = []WatchActivationSource{WatchActivationSourcePoller}
	}

	canonical := normalized.CanonicalKey()

	cache.mu.Lock()
	defer cache.mu.Unlock()

	currentCatalog := cache.catalog
	currentActivations := cache.activations
	existing, found := currentCatalog.descriptors[canonical]
	upgrade := found && shouldUpgradeRuntimeDescriptor(existing, normalized)
	if found && !upgrade {
		existingSources := currentActivations.ActiveSources(normalized.Key)
		sourceAdded := false
		for _, source := range activationSources {
			if !watchActivationSourcesContain(existingSources, source) {
				sourceAdded = true
			}
			if err := currentActivations.Activate(source, normalized.Key); err != nil {
				return err
			}
		}
		if !sourceAdded {
			return nil
		}
	} else {
		updatedCatalog := currentCatalog.withRuntimeDescriptor(canonical, normalized, found)
		cache.activations = bootstrapRuntimeActivationSet(updatedCatalog, currentActivations, canonical, activationSources)
		cache.catalog = updatedCatalog
		if entry := cache.entries[canonical]; upgrade && entry != nil {
			entry.descriptor = normalized
		}
	}

	footprint := cache.staticPinnedFootprint()
	cache.pinnedBudgetDegraded.Store(footprint > cache.staticPinnedBudget())
	cache.syncAllPinsLocked()
	cache.touchLocked(cache.now())

	return nil
}

func shouldUpgradeRuntimeDescriptor(existing, incoming WatchDescriptor) bool {
	if existing.DecoderID != runtimeDescriptorDecoderPassiveFallback {
		return false
	}
	return incoming.DecoderID != runtimeDescriptorDecoderPassiveFallback
}

func watchActivationSourcesContain(sources []WatchActivationSource, target WatchActivationSource) bool {
	for _, source := range sources {
		if source == target {
			return true
		}
	}
	return false
}

// withRuntimeDescriptor takes an already normalized descriptor. The catalog
// owns its keys and TTLs, so both versions can reuse the unchanged descriptors.
// Descriptors and DescriptorByCanonical still clone on read.
func (catalog *WatchCatalog) withRuntimeDescriptor(canonical string, descriptor WatchDescriptor, replace bool) *WatchCatalog {
	size := catalog.Len()
	if !replace {
		size++
	}
	updated := &WatchCatalog{
		descriptors:  make(map[string]WatchDescriptor, size),
		ordered:      catalog.ordered,
		collaborator: catalog.collaborator,
	}
	for key, stored := range catalog.descriptors {
		updated.descriptors[key] = stored
	}
	updated.descriptors[canonical] = descriptor
	if !replace {
		index := sort.SearchStrings(catalog.ordered, canonical)
		updated.ordered = make([]string, size)
		copy(updated.ordered[:index], catalog.ordered[:index])
		updated.ordered[index] = canonical
		copy(updated.ordered[index+1:], catalog.ordered[index:])
	}
	return updated
}

func bootstrapRuntimeActivationSet(
	updatedCatalog *WatchCatalog,
	currentActivations *WatchActivationSet,
	canonical string,
	activationSources []WatchActivationSource,
) *WatchActivationSet {
	updated := NewWatchActivationSet(updatedCatalog)
	if currentActivations != nil {
		currentActivations.mu.RLock()
		// The initial activation set can come from a different catalog. Carry
		// only the keys admitted to the updated catalog into the new set.
		updated.active = make(map[string]map[WatchActivationSource]struct{}, min(len(currentActivations.active)+1, updatedCatalog.Len()))
		for key, sources := range currentActivations.active {
			if _, ok := updatedCatalog.descriptors[key]; ok {
				updated.active[key] = maps.Clone(sources)
			}
		}
		currentActivations.mu.RUnlock()
	}

	sources := updated.active[canonical]
	if sources == nil {
		sources = make(map[WatchActivationSource]struct{}, len(activationSources))
		updated.active[canonical] = sources
	}
	for _, source := range activationSources {
		sources[source] = struct{}{}
	}
	return updated
}

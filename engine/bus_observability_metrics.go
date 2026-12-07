package engine

import (
	"bytes"
	"expvar"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

var (
	passiveWarmupStates       = []string{"unavailable", "warming_up", "available"}
	passiveUnavailableReasons = []string{
		"startup_timeout",
		"reconnect_timeout",
		"socket_loss",
		"flap_dampened",
		"unsupported_or_misconfigured",
		"capability_withdrawn",
	}
	passiveProbeOutcomes     = []string{"confirmed", "withdrawn", "timed_out"}
	passiveCompletionModes   = []string{"thresholds_met", "fallback_path", "warmup_disabled"}
	passiveWarmupBlockers    = []string{"connected_observation_window", "completed_transactions", "healthy_symbol_ingress", "post_reset_settling", "startup_outer_window"}
	dedupDegradedReasons     = []string{"fingerprint_emission_failure", "observer_panic", "epoch_reset", "critical_overflow", "explicit_discontinuity", "dedup_output_overflow"}
	dedupPendingFlushReasons = []string{"capacity", "grace_expiry", "epoch_reset", "critical_overflow"}
	passiveFanoutConsumers   = []string{"broadcast_listener", "dedup", "observability_store", "debug_summary"}
)

// MetricsHandler serves the bus metrics in Prometheus text format.
func (store *BusObservabilityStore) MetricsHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = w.Write([]byte(store.RenderPrometheus()))
	})
}

// RenderPrometheus renders the bus observation metrics in Prometheus text format.
func (store *BusObservabilityStore) RenderPrometheus() string {
	if store == nil {
		return ""
	}

	store.mu.Lock()
	now := store.now()
	snapshot := store.reconstructorSnapshotLocked()
	store.refreshPassiveStateLocked(now, snapshot.TapStatus)
	store.evictStalePeriodicityLocked(now)

	frames := cloneFramesMap(store.frames)
	errors := cloneErrorsMap(store.errors)
	echoMismatchSubclasses := cloneEchoMismatchSubclassesMap(store.echoMismatchSubclasses)
	frameBytes := cloneFrameBytesMap(store.frameBytes)
	recentLen := store.recentLen
	totalBusy := store.totalBusy
	segments := append([]busySegment(nil), store.busySegments...)
	seriesOverflow := store.seriesBudgetOverflowTotal
	periodicityOverflow := store.periodicityOverflowTotal
	passive := store.passive
	passive.probeOutcomes = cloneStringUint64Map(passive.probeOutcomes)
	passive.transitions = cloneStringUint64Map(passive.transitions)
	activeTiming := store.activeTimingQuality
	passiveTiming := store.passiveTimingQuality
	transportClass := store.transportClass
	featureFlags := store.cfg.ObserveFirstFlags
	watchEfficiency := store.watchEfficiencySnapshotLocked(now)
	store.mu.Unlock()

	var buffer bytes.Buffer
	writer := newPrometheusWriter(&buffer)

	writer.writeHelp("ebus_observability_transport_info", "Observe-first transport metadata.")
	writer.writeType("ebus_observability_transport_info", "gauge")
	writer.writeGaugeSample("ebus_observability_transport_info", 1, labelMap("scope", "active", "transport_class", transportClass, "timing_quality", activeTiming))
	writer.writeGaugeSample("ebus_observability_transport_info", 1, labelMap("scope", "passive", "transport_class", transportClass, "timing_quality", passiveTiming))

	writer.writeHelp("feature_flag_normalizations_total", "Observe-first feature-flag normalization events.")
	writer.writeType("feature_flag_normalizations_total", "counter")
	appliedNormalizations := make(map[ObserveFirstFeatureFlagNormalizationReason]struct{}, len(featureFlags.NormalizationReasons()))
	for _, reason := range featureFlags.NormalizationReasons() {
		appliedNormalizations[reason] = struct{}{}
	}
	for _, reason := range observeFirstFeatureFlagNormalizationReasons {
		value := 0.0
		if _, ok := appliedNormalizations[reason]; ok {
			value = 1
		}
		writer.writeCounterSample("feature_flag_normalizations_total", value, labelMap("reason", string(reason)))
	}

	writer.writeHelp("feature_flag_enabled", "Observe-first normalized feature-flag state.")
	writer.writeType("feature_flag_enabled", "gauge")
	for _, item := range []struct {
		name    string
		enabled bool
	}{
		{name: "observe_first_enabled", enabled: featureFlags.ObserveFirstEnabled()},
		{name: "passive_state_direct_apply", enabled: featureFlags.PassiveStateDirectApply()},
		{name: "passive_config_direct_apply", enabled: featureFlags.PassiveConfigDirectApply()},
	} {
		value := 0.0
		if item.enabled {
			value = 1
		}
		writer.writeGaugeSample("feature_flag_enabled", value, labelMap("flag", item.name))
	}

	writer.writeHelp("external_write_policy_state", "Observe-first normalized external write policy state.")
	writer.writeType("external_write_policy_state", "gauge")
	for _, policy := range observeFirstExternalWritePolicies {
		value := 0.0
		if featureFlags.ExternalWritePolicy() == policy {
			value = 1
		}
		writer.writeGaugeSample("external_write_policy_state", value, labelMap("policy", string(policy)))
	}

	writer.writeHelp("ebus_frames_observed_total", "Bounded observe-first frame counters.")
	writer.writeType("ebus_frames_observed_total", "counter")
	for _, item := range sortedFrameSeries(frames) {
		writer.writeCounterSample("ebus_frames_observed_total", float64(item.Value), labelMap(
			"scope", item.Key.Scope,
			"src", item.Key.Source,
			"dst", item.Key.Target,
			"family", item.Key.Family,
			"frame_type", item.Key.FrameType,
		))
	}

	writer.writeHelp("ebus_errors_total", "Bounded observe-first error counters.")
	writer.writeType("ebus_errors_total", "counter")
	for _, item := range sortedErrorSeries(errors) {
		writer.writeCounterSample("ebus_errors_total", float64(item.Value), labelMap(
			"scope", item.Key.Scope,
			"class", item.Key.Class,
			"phase", item.Key.Phase,
		))
	}

	// P10 — parallel echo_mismatch subclass breakdown. Separate
	// metric (not a label dimension on ebus_errors_total) so that
	// existing alerts filtering on class=echo_mismatch keep working
	// without per-series fan-out.
	writer.writeHelp("ebus_active_echo_mismatch_subclass_total", "Active-scope echo_mismatch event count broken down by inferred subclass (byte-value-based + EchoWasEscaped discriminator for 0xAA; approximate for non-0xAA bytes): pre_echo_syn_raw (read 0xAA with WasEscaped=false — REAL wire SYN intrusion; mux SYN-suppression leak class) [batch-23 round-4 2026-05-17], pre_echo_syn_escaped_data (read 0xAA with WasEscaped=true — escape-decoded 0xAA payload from a third-party frame; wire-level contention class, Attack 10) [batch-23 round-4 2026-05-17], post_grant_collision_initiator (third-party initiator's SOF on the wire), post_grant_collision_target (third-party mid-frame target/broadcast byte), post_grant_ack (stale 0x00 from previous txn buffer), post_grant_nack (stale 0xFF), post_grant_reserved (mid-escape sequence), bit_flip (fallback; EMI/wire corruption), escape_pair_verify (a gateway escape-pair echo verification failed in the adapter mux; no byte is attributed), byte_unknown (the event carries no observed byte; never labelled post_grant_ack). NOTE: the pre-batch-23 `pre_echo_syn` label is RETIRED — operators querying that legacy label after deploy see no data; sum `pre_echo_syn_raw` + `pre_echo_syn_escaped_data` to recover pre-batch-23 semantics.")
	writer.writeType("ebus_active_echo_mismatch_subclass_total", "counter")
	for _, item := range sortedEchoMismatchSubclassSeries(echoMismatchSubclasses) {
		writer.writeCounterSample("ebus_active_echo_mismatch_subclass_total", float64(item.Value), labelMap(
			"subclass", item.Key.Subclass,
		))
	}

	writer.writeHelp("ebus_frame_bytes_total", "Aggregate retained frame byte counts.")
	writer.writeType("ebus_frame_bytes_total", "counter")
	for _, item := range sortedFrameBytesSeries(frameBytes) {
		writer.writeCounterSample("ebus_frame_bytes_total", float64(item.Value), labelMap(
			"scope", item.Key.Scope,
			"family", item.Key.Family,
			"frame_type", item.Key.FrameType,
			"part", item.Key.Part,
		))
	}

	writer.writeHelp("ebus_observability_recent_messages", "Current bounded recent-message occupancy.")
	writer.writeType("ebus_observability_recent_messages", "gauge")
	writer.writeGaugeSample("ebus_observability_recent_messages", float64(recentLen), nil)

	writer.writeHelp("ebus_observability_series_budget_overflow_total", "Observe-first series-budget overflow events.")
	writer.writeType("ebus_observability_series_budget_overflow_total", "counter")
	writer.writeCounterSample("ebus_observability_series_budget_overflow_total", float64(seriesOverflow), nil)

	if passive.state == "available" && passiveTiming != "unavailable" {
		writer.writeHelp("ebus_bus_busy_seconds_total", "Cumulative passive busy time.")
		writer.writeType("ebus_bus_busy_seconds_total", "counter")
		writer.writeCounterSample("ebus_bus_busy_seconds_total", totalBusy.Seconds(), nil)

		writer.writeHelp("ebus_bus_busy_ratio", "Recent passive busy ratio by window.")
		writer.writeType("ebus_bus_busy_ratio", "gauge")
		for _, window := range busyWindows {
			duration := parseBusyWindow(window)
			writer.writeGaugeSample("ebus_bus_busy_ratio", clippedRatio(windowBusyDuration(segments, now, duration), duration), labelMap("window", window))
		}
	}

	writer.writeHelp("ebus_passive_tap_reconnect_attempts_total", "Passive tap connect attempts.")
	writer.writeType("ebus_passive_tap_reconnect_attempts_total", "counter")
	writer.writeCounterSample("ebus_passive_tap_reconnect_attempts_total", float64(snapshot.TapStatus.ConnectAttemptCount), nil)

	writer.writeHelp("ebus_passive_tap_reconnect_successes_total", "Passive tap connect successes.")
	writer.writeType("ebus_passive_tap_reconnect_successes_total", "counter")
	writer.writeCounterSample("ebus_passive_tap_reconnect_successes_total", float64(snapshot.TapStatus.ConnectCount), nil)

	writer.writeHelp("ebus_passive_tap_reconnect_failures_total", "Passive tap connect failures.")
	writer.writeType("ebus_passive_tap_reconnect_failures_total", "counter")
	writer.writeCounterSample("ebus_passive_tap_reconnect_failures_total", float64(snapshot.TapStatus.ConnectFailureCount), nil)

	writer.writeHelp("ebus_passive_tap_connected", "Passive tap connected state.")
	writer.writeType("ebus_passive_tap_connected", "gauge")
	if snapshot.TapStatus.Connected {
		writer.writeGaugeSample("ebus_passive_tap_connected", 1, nil)
	} else {
		writer.writeGaugeSample("ebus_passive_tap_connected", 0, nil)
	}

	writer.writeHelp("ebus_passive_capability_probe_attempts_total", "Passive capability probe attempts.")
	writer.writeType("ebus_passive_capability_probe_attempts_total", "counter")
	writer.writeCounterSample("ebus_passive_capability_probe_attempts_total", float64(passive.probeAttemptsTotal), nil)

	writer.writeHelp("ebus_passive_capability_probe_outcomes_total", "Passive capability probe outcomes.")
	writer.writeType("ebus_passive_capability_probe_outcomes_total", "counter")
	for _, outcome := range passiveProbeOutcomes {
		writer.writeCounterSample("ebus_passive_capability_probe_outcomes_total", float64(passive.probeOutcomes[outcome]), labelMap("outcome", outcome))
	}

	writer.writeHelp("ebus_passive_warmup_state", "Global passive warmup state.")
	writer.writeType("ebus_passive_warmup_state", "gauge")
	for _, state := range passiveWarmupStates {
		value := 0.0
		if passive.state == state {
			value = 1
		}
		writer.writeGaugeSample("ebus_passive_warmup_state", value, labelMap("state", state))
	}

	writer.writeHelp("ebus_passive_capability_unavailable_reason", "Current passive unavailability reason.")
	writer.writeType("ebus_passive_capability_unavailable_reason", "gauge")
	for _, reason := range passiveUnavailableReasons {
		value := 0.0
		if passive.state == "unavailable" && passive.unavailableReason == reason {
			value = 1
		}
		writer.writeGaugeSample("ebus_passive_capability_unavailable_reason", value, labelMap("reason", reason))
	}

	writer.writeHelp("ebus_passive_warmup_elapsed_seconds", "Current passive warmup elapsed time.")
	writer.writeType("ebus_passive_warmup_elapsed_seconds", "gauge")
	writer.writeGaugeSample("ebus_passive_warmup_elapsed_seconds", passiveElapsedSeconds(passive, now), nil)

	writer.writeHelp("ebus_passive_warmup_completed_transactions", "Current passive warmup progress.")
	writer.writeType("ebus_passive_warmup_completed_transactions", "gauge")
	writer.writeGaugeSample("ebus_passive_warmup_completed_transactions", float64(passive.completedTransactions), nil)

	writer.writeHelp("ebus_passive_completed_transactions_total", "Cumulative completed passive transactions observed by the passive reconstructor.")
	writer.writeType("ebus_passive_completed_transactions_total", "counter")
	writer.writeCounterSample("ebus_passive_completed_transactions_total", float64(passive.completedTransactionsTotal), nil)

	writer.writeHelp("ebus_passive_warmup_required_transactions", "Current passive warmup threshold.")
	writer.writeType("ebus_passive_warmup_required_transactions", "gauge")
	writer.writeGaugeSample("ebus_passive_warmup_required_transactions", float64(passive.requiredTransactions), nil)

	writer.writeHelp("ebus_passive_warmup_completion_mode", "Passive warmup completion mode.")
	writer.writeType("ebus_passive_warmup_completion_mode", "gauge")
	for _, mode := range passiveCompletionModes {
		value := 0.0
		if passive.lastCompletionMode == mode {
			value = 1
		}
		writer.writeGaugeSample("ebus_passive_warmup_completion_mode", value, labelMap("mode", mode))
	}

	writer.writeHelp("ebus_passive_warmup_blocker_reason", "Dominant passive warmup blocker.")
	writer.writeType("ebus_passive_warmup_blocker_reason", "gauge")
	blocker := passiveBlockerReason(passive, now)
	for _, reason := range passiveWarmupBlockers {
		value := 0.0
		if blocker == reason {
			value = 1
		}
		writer.writeGaugeSample("ebus_passive_warmup_blocker_reason", value, labelMap("reason", reason))
	}

	writer.writeHelp("ebus_passive_capability_transitions_total", "Passive capability transitions.")
	writer.writeType("ebus_passive_capability_transitions_total", "counter")
	for _, item := range sortedTransitionMap(passive.transitions) {
		from, to, ok := strings.Cut(item.Key, "->")
		if !ok {
			continue
		}
		writer.writeCounterSample("ebus_passive_capability_transitions_total", float64(item.Value), labelMap("from", from, "to", to))
	}

	writer.writeHelp("ebus_periodicity_tuple_budget_overflow_total", "Periodicity tuple budget evictions.")
	writer.writeType("ebus_periodicity_tuple_budget_overflow_total", "counter")
	writer.writeCounterSample("ebus_periodicity_tuple_budget_overflow_total", float64(periodicityOverflow), nil)

	writer.writeHelp("ebus_dedup_degraded_state", "Current dedup degraded state.")
	writer.writeType("ebus_dedup_degraded_state", "gauge")
	writer.writeGaugeSample("ebus_dedup_degraded_state", readDedupDegradedState(), nil)

	writer.writeHelp("ebus_dedup_degraded_total", "Dedup degraded transitions by reason.")
	writer.writeType("ebus_dedup_degraded_total", "counter")
	for _, reason := range dedupDegradedReasons {
		writer.writeCounterSample("ebus_dedup_degraded_total", float64(readExpvarMapInt(observeFirstDedupDegradedTransitionsTotal, reason)), labelMap("reason", reason))
	}

	writer.writeHelp("ebus_dedup_epoch_resets_total", "Dedup epoch resets.")
	writer.writeType("ebus_dedup_epoch_resets_total", "counter")
	writer.writeCounterSample("ebus_dedup_epoch_resets_total", float64(readExpvarInt(observeFirstDedupEpochResetTotal)), nil)

	writer.writeHelp("ebus_dedup_pending_flush_total", "Dedup pending flushes by reason.")
	writer.writeType("ebus_dedup_pending_flush_total", "counter")
	for _, reason := range dedupPendingFlushReasons {
		writer.writeCounterSample("ebus_dedup_pending_flush_total", float64(readExpvarMapInt(observeFirstDedupPendingFlushTotal, reason)), labelMap("reason", reason))
	}

	writer.writeHelp("ebus_dedup_local_participant_inbound_total", "Dedup local-participant inbound traffic.")
	writer.writeType("ebus_dedup_local_participant_inbound_total", "counter")
	writer.writeCounterSample("ebus_dedup_local_participant_inbound_total", float64(readExpvarInt(observeFirstDedupLocalParticipantInboundTotal)), nil)

	writer.writeHelp("ebus_passive_fanout_overflow_total", "Passive classified fan-out overflow counts.")
	writer.writeType("ebus_passive_fanout_overflow_total", "counter")
	for _, consumer := range passiveFanoutConsumers {
		value := snapshot.FanoutOverflowTotal[consumer]
		writer.writeCounterSample("ebus_passive_fanout_overflow_total", float64(value), labelMap("consumer", consumer, "criticality", "critical"))
		writer.writeCounterSample("ebus_passive_fanout_overflow_total", 0, labelMap("consumer", consumer, "criticality", "noncritical"))
	}

	writer.writeHelp("ebus_passive_reconstructor_recoveries_total", "Passive reconstructor recovery counts.")
	writer.writeType("ebus_passive_reconstructor_recoveries_total", "counter")
	for _, reason := range reconstructorRecoveryKeys {
		writer.writeCounterSample("ebus_passive_reconstructor_recoveries_total", float64(snapshot.RecoveryTotal[reason]), labelMap("reason", reason))
	}

	writer.writeHelp("ebus_passive_reconstructor_abandons_total", "Passive reconstructor abandon counts per reason.")
	writer.writeType("ebus_passive_reconstructor_abandons_total", "counter")
	abandonReasonsSorted := make([]string, 0, len(snapshot.AbandonsByReason))
	for reason := range snapshot.AbandonsByReason {
		abandonReasonsSorted = append(abandonReasonsSorted, reason)
	}
	sort.Strings(abandonReasonsSorted)
	for _, reason := range abandonReasonsSorted {
		writer.writeCounterSample("ebus_passive_reconstructor_abandons_total", float64(snapshot.AbandonsByReason[reason]), labelMap("reason", reason))
	}

	writer.writeHelp("ebus_passive_reconstructor_prefix_resync_skipped_total", "Passive reconstructor bytes dropped because no SymbolSyn was observed since the previous frame boundary (P6 inter-frame SYN gate).")
	writer.writeType("ebus_passive_reconstructor_prefix_resync_skipped_total", "counter")
	writer.writeCounterSample("ebus_passive_reconstructor_prefix_resync_skipped_total", float64(snapshot.PrefixResyncSkippedTotal), nil)

	writer.writeHelp("ebus_passive_reconstructor_invalid_src_class_skipped_total", "Passive reconstructor bytes rejected as non-initiator-class in source position (P6 SRC AddressClass validation; direct measure of upstream byte loss).")
	writer.writeType("ebus_passive_reconstructor_invalid_src_class_skipped_total", "counter")
	writer.writeCounterSample("ebus_passive_reconstructor_invalid_src_class_skipped_total", float64(snapshot.InvalidSrcClassSkippedTotal), nil)

	watchEfficiency.writePrometheus(writer, now)

	return buffer.String()
}

type frameSeriesItem struct {
	Key   frameSeriesKey
	Value uint64
}

type errorSeriesItem struct {
	Key   errorSeriesKey
	Value uint64
}

type frameBytesSeriesItem struct {
	Key   frameBytesSeriesKey
	Value uint64
}

type stringUint64Item struct {
	Key   string
	Value uint64
}

func cloneFramesMap(input map[frameSeriesKey]uint64) map[frameSeriesKey]uint64 {
	output := make(map[frameSeriesKey]uint64, len(input))
	for key, value := range input {
		output[key] = value
	}
	return output
}

func cloneErrorsMap(input map[errorSeriesKey]uint64) map[errorSeriesKey]uint64 {
	output := make(map[errorSeriesKey]uint64, len(input))
	for key, value := range input {
		output[key] = value
	}
	return output
}

func cloneFrameBytesMap(input map[frameBytesSeriesKey]uint64) map[frameBytesSeriesKey]uint64 {
	output := make(map[frameBytesSeriesKey]uint64, len(input))
	for key, value := range input {
		output[key] = value
	}
	return output
}

func sortedFrameSeries(input map[frameSeriesKey]uint64) []frameSeriesItem {
	items := make([]frameSeriesItem, 0, len(input))
	for key, value := range input {
		items = append(items, frameSeriesItem{Key: key, Value: value})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Key.Scope != items[j].Key.Scope {
			return items[i].Key.Scope < items[j].Key.Scope
		}
		if items[i].Key.Source != items[j].Key.Source {
			return items[i].Key.Source < items[j].Key.Source
		}
		if items[i].Key.Target != items[j].Key.Target {
			return items[i].Key.Target < items[j].Key.Target
		}
		if items[i].Key.Family != items[j].Key.Family {
			return items[i].Key.Family < items[j].Key.Family
		}
		return items[i].Key.FrameType < items[j].Key.FrameType
	})
	return items
}

func sortedErrorSeries(input map[errorSeriesKey]uint64) []errorSeriesItem {
	items := make([]errorSeriesItem, 0, len(input))
	for key, value := range input {
		items = append(items, errorSeriesItem{Key: key, Value: value})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Key.Scope != items[j].Key.Scope {
			return items[i].Key.Scope < items[j].Key.Scope
		}
		if items[i].Key.Class != items[j].Key.Class {
			return items[i].Key.Class < items[j].Key.Class
		}
		return items[i].Key.Phase < items[j].Key.Phase
	})
	return items
}

// cloneEchoMismatchSubclassesMap returns a copy of the
// echoMismatchSubclasses map (P10 — parallel echo_mismatch
// subclass counter). Used by RenderPrometheus to take a stable
// snapshot under the store mutex.
func cloneEchoMismatchSubclassesMap(input map[echoMismatchSubclassKey]uint64) map[echoMismatchSubclassKey]uint64 {
	output := make(map[echoMismatchSubclassKey]uint64, len(input))
	for key, value := range input {
		output[key] = value
	}
	return output
}

// echoMismatchSubclassSeriesItem pairs a subclass key with its
// counter value for deterministic sorted iteration.
type echoMismatchSubclassSeriesItem struct {
	Key   echoMismatchSubclassKey
	Value uint64
}

// sortedEchoMismatchSubclassSeries returns the subclass series
// items sorted by Subclass label for deterministic Prometheus
// output (operator-friendly: alphabetic order is stable across
// scrapes).
func sortedEchoMismatchSubclassSeries(input map[echoMismatchSubclassKey]uint64) []echoMismatchSubclassSeriesItem {
	items := make([]echoMismatchSubclassSeriesItem, 0, len(input))
	for key, value := range input {
		items = append(items, echoMismatchSubclassSeriesItem{Key: key, Value: value})
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].Key.Subclass < items[j].Key.Subclass
	})
	return items
}

func sortedFrameBytesSeries(input map[frameBytesSeriesKey]uint64) []frameBytesSeriesItem {
	items := make([]frameBytesSeriesItem, 0, len(input))
	for key, value := range input {
		items = append(items, frameBytesSeriesItem{Key: key, Value: value})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Key.Scope != items[j].Key.Scope {
			return items[i].Key.Scope < items[j].Key.Scope
		}
		if items[i].Key.Family != items[j].Key.Family {
			return items[i].Key.Family < items[j].Key.Family
		}
		if items[i].Key.FrameType != items[j].Key.FrameType {
			return items[i].Key.FrameType < items[j].Key.FrameType
		}
		return items[i].Key.Part < items[j].Key.Part
	})
	return items
}

func sortedTransitionMap(input map[string]uint64) []stringUint64Item {
	items := make([]stringUint64Item, 0, len(input))
	for key, value := range input {
		items = append(items, stringUint64Item{Key: key, Value: value})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Key < items[j].Key })
	return items
}

func cloneStringUint64Map(input map[string]uint64) map[string]uint64 {
	if len(input) == 0 {
		return nil
	}
	output := make(map[string]uint64, len(input))
	for key, value := range input {
		output[key] = value
	}
	return output
}

func readExpvarInt(value *expvar.Int) int64 {
	if value == nil {
		return 0
	}
	raw, err := strconv.ParseInt(value.String(), 10, 64)
	if err != nil {
		return 0
	}
	return raw
}

func readExpvarMapInt(value *expvar.Map, key string) int64 {
	if value == nil {
		return 0
	}
	var result int64
	value.Do(func(kv expvar.KeyValue) {
		if kv.Key != key {
			return
		}
		raw, err := strconv.ParseInt(kv.Value.String(), 10, 64)
		if err == nil {
			result = raw
		}
	})
	return result
}

type prometheusWriter struct {
	buffer *bytes.Buffer
	wrote  map[string]bool
}

func newPrometheusWriter(buffer *bytes.Buffer) *prometheusWriter {
	return &prometheusWriter{
		buffer: buffer,
		wrote:  make(map[string]bool),
	}
}

func (writer *prometheusWriter) writeHelp(name string, value string) {
	if writer.wrote[name+"#HELP"] {
		return
	}
	fmt.Fprintf(writer.buffer, "# HELP %s %s\n", name, value)
	writer.wrote[name+"#HELP"] = true
}

func (writer *prometheusWriter) writeType(name string, metricType string) {
	if writer.wrote[name+"#TYPE"] {
		return
	}
	fmt.Fprintf(writer.buffer, "# TYPE %s %s\n", name, metricType)
	writer.wrote[name+"#TYPE"] = true
}

func (writer *prometheusWriter) writeCounterSample(name string, value float64, labels map[string]string) {
	writer.writeSample(name, value, labels)
}

func (writer *prometheusWriter) writeGaugeSample(name string, value float64, labels map[string]string) {
	writer.writeSample(name, value, labels)
}

func (writer *prometheusWriter) writeSample(name string, value float64, labels map[string]string) {
	if len(labels) == 0 {
		fmt.Fprintf(writer.buffer, "%s %s\n", name, formatMetricValue(value))
		return
	}
	keys := make([]string, 0, len(labels))
	for key := range labels {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	writer.buffer.WriteString(name)
	writer.buffer.WriteByte('{')
	for index, key := range keys {
		if index > 0 {
			writer.buffer.WriteByte(',')
		}
		fmt.Fprintf(writer.buffer, `%s="%s"`, key, escapePrometheusLabel(labels[key]))
	}
	writer.buffer.WriteByte('}')
	writer.buffer.WriteByte(' ')
	writer.buffer.WriteString(formatMetricValue(value))
	writer.buffer.WriteByte('\n')
}

func labelMap(values ...string) map[string]string {
	if len(values) == 0 {
		return nil
	}
	labels := make(map[string]string, len(values)/2)
	for index := 0; index+1 < len(values); index += 2 {
		labels[values[index]] = values[index+1]
	}
	return labels
}

func escapePrometheusLabel(value string) string {
	replacer := strings.NewReplacer(`\`, `\\`, "\n", `\n`, `"`, `\"`)
	return replacer.Replace(value)
}

func formatMetricValue(value float64) string {
	return strconv.FormatFloat(value, 'f', -1, 64)
}

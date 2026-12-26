# Changelog

## Unreleased

- Execute the ENS and ENH local target cells PX09–PX11 in adaptermux-v2
  inventory version 4. Record the synthetic identification response time
  and require both explicit late rejection and a rising late counter.
  PX01 and PX02 wait for the test initiator's adapter handoff count to rise.

- Execute the `adaptermux-v2` cells AD05 (ebusd receives broadcasts), AD08 (each
  client sees only its own echoes) and AD12 (0xA9 and 0xAA pass as the two wire
  symbols) on the ENS and ENH rows. The category PL-03 is removed, the matrix
  inventory version is 3, and the smoke command refuses a case of another
  version.

- Run the check behind each `adaptermux-v2` matrix cell from this repository:
  `scripts/adaptermux_v2_smoke.py` judges a cell against a running gateway, and
  `scripts/adaptermux_v2_addon_*.sh` verify the add-on target. The heating
  system of the semantic record is read from the eBUS driver member
  `query.system` and compared under the GraphQL names `water_pressure` and
  `flow_temperature`. A measure whose series the gateway does not publish is
  recorded as not measured, never as zero.

- The adapter multiplexer clears its INFO cache on every adapter RESETTED, also
  when the connection stays open. A cleared field is read from the adapter on
  the next request, without a second INIT. A request that a reset overtakes ends
  at the RESETTED boundary (`ErrAdapterReset` on the active transport).
  `Mux.CachedInfo` returns an error for a cleared field until it was read again.

- Plan and run the `adaptermux-v2` adapter conformance matrix (173 cells) from
  this repository with `cmd/matrix-runner`. `scripts/transport_gate.sh` now
  reads that matrix report (`index.json`) from `TRANSPORT_MATRIX_REPORT`, names
  missing, unknown and duplicate cells, and remains a recorded level that never
  blocks.

- Count adapter interruptions and bus access in the adapter multiplexer.
  `adaptermux.ActiveTxnSnapshot` adds discontinuity boundaries per consumer
  session (`SessionDiscontinuities`), completed upstream reconnects, contended
  selections by winner, retained bids by ending, START hand-offs by initiator
  and the local responder counters. `adaptermux.Carry` keeps these totals
  across transport generations, counts the reconnect of a replaced generation
  and numbers external sessions uniquely across generations.

- Let callers decorate an engine-dialed ENH connection before INIT with
  `engine.OpenTransportWithENHConnWrapper`, while the engine handles dialing,
  TCP setup, and connection cleanup.

- Reuse validated watch descriptors and canonical keys when registering runtime
  watches in the shadow cache.

- Read cached ebusd scan results with `engine.ReadEbusdScanResults(ctx, cfg)`
  using the caller's `engine.TransportConfig`. The operation opens a separate
  TCP command connection and returns typed rows in response order, including
  complete rows received before an error. This API supports
  [ebusreg#653](https://github.com/Project-Helianthus/helianthus-ebusreg/issues/653).

- Let callers wait for an instance-owned protocol run loop to finish draining
  requests and exit with `protocol.Bus.Done()`.

- Serialize passive event delivery with subscription shutdown, including critical
  overflow teardown. Event delivery remains nonblocking.

- Let hosts feed decoded passive bytes and reset events to a standalone
  read-only stream with `adaptermux.NewPassiveStream`.

- Let hosts canonicalize transport protocol names with
  `engine.CanonicalTransportProtocol` and check responder emission from
  transport settings with `engine.ResponderEmission`.

- Let adapter-direct drivers share an `adaptermux.Carry` across transport
  generations to keep lifetime transaction diagnostics, the V8 shadow total
  and out-of-step memory across rebuilds.

- Report the first terminal adapter or proxy listener loss from
  `adaptermux.OpenAdapterDirect`. Hosts can check live proxy readiness and
  fence the generation before closing it.

- Let hosts receive the first error indicating a closed transport through
  `transport.WithFailureReport`, or the first eligible passive read error
  through `transport.WithPassiveFailureReport`.

- Validate eBUS transport settings before dialing and preserve the INIT attempt
  details on handshake failures. The engine and adapter-direct openers use the
  same endpoint normalization.

- Let hosts classify eBUS open and connection failures and report bounded,
  redacted cause text with `engine.OpenFailureClass` and `engine.OpenFailureCause`.
  `engine.RejectConfig` marks configuration errors rejected before dialing.

- Let drivers reuse the startup source-address policy with
  `engine.ResolveSourceSelectionPath`, `engine.StartupSourceSelectionConfigWithHint`
  and `engine.NewSourceSelectionBusAdapter`.

- Let hosts read the current passive observation state and subscribe to ordered
  state changes from the eBUS engine's bus observability store.

- Add eBUS engine Prometheus metrics for passive shadow hits, direct applies,
  avoided active reads, saved-time estimates, ambiguous events and reads that
  fell back to active because of transport limits.

- Add Prometheus text rendering and an HTTP handler for eBUS engine metrics.

- Add an eBUS engine store for active and passive bus observations. Hosts can
  read the bus summary, recent messages, frame periodicity, protocol specimens,
  discovery evidence and passive warm-up status.

- Add bounded discovery, identification exchange and protocol specimen stores
  to the eBUS engine, with optional collaborator decisions for strong discovery
  evidence and implemented traffic families.

- Reuse already published eBUS engine and adapter multiplexer metrics when a
  host publishes the same names and types first.

- Add `adaptermux.OpenAdapterDirect` so drivers can open an adapter-direct
  transport with its multiplexer, optional ENH proxy listener and classifier
  from an instance's settings.

- Add `engine.OpenTransport` so drivers can open and initialize an active
  eBUS transport from an instance's transport settings.

- Add `engine.PassiveTransportSupported` and
  `engine.PassiveTransportUnavailableReason` so hosts and drivers can check
  whether a transport configuration supports passive observation.

- Add `protocol.Bus.SendOnce` for a single command attempt with per-request
  evidence of no transmission, full transmission, or uncertain delivery.

- Split the blocking START arbitration of the ENH transport into steps and
  move it, the asynchronous START request and the arbitration and post-grant
  window helpers to `transport/enh_arbitration.go`. `StartArbitration` now
  runs the START request write (the write lock is still released right after
  it), the per-read message handling (RECEIVED only advances the escape
  decoder, RESETTED still reconnects in place), a pure classifier for
  STARTED, FAILED and the adapter error answers, and the completion step,
  which opens the post-grant window only on a grant. The INIT handshake,
  `Reconnect`, the state reset and the escape and post-grant counter
  accessors move unchanged to `transport/enh_lifecycle.go`, which brings
  `transport/enh_transport.go` under 1,000 lines. Each new step has its own
  test. Behavior is unchanged: lock scopes, the order of connection calls,
  constants, error texts, sentinels, queued events, counters and the public
  API stay as they were.

- Share the ENH stream observation between the steady-state read and the
  INFO exchange, and split the INFO exchange out of
  `transport/enh_transport.go`. `transport/enh_stream_observation.go` holds
  the steady-state fill with its RESETTED and parse-error handling, one
  RECEIVED, STARTED and FAILED handler each (the arrival filters, escape
  decode and post-grant window that both read paths carried as identical
  copies), and the queue and escape-feed helpers. `transport/enh_info.go`
  holds `RequestInfo`, its failure cleanup, the request write, the batch
  handling and the INFO payload collector; the failure path still cleans up
  before it releases the write lock and then the read lock. Each unit has
  its own test. Behavior is unchanged: lock scopes, the order of connection
  calls, constants, error texts, sentinels, queued events, counters and the
  public API stay as they were.

- Split the transaction and retry path of the bus out of `protocol/bus.go`.
  `protocol/bus_transaction.go` holds the byte reads, the symbol decoder and
  `sendTransaction`, which now runs the telegram build, the source-inclusion
  decision, the command phase (send until ACK, with one retransmission after
  a first NACK that includes the source) and the response phase (length,
  data and CRC reads, ACK or NACK answer) as separate functions.
  `protocol/bus_retry.go` holds `sendWithRetries`, the reconnect tier, the
  retry policy, arbitration, the collision-recovery helpers, `shouldRetry`,
  `waitForSyn` and the error wrapping; the two copies of the collision
  backoff and of the adapter-reset delay are one helper each, and the
  collision-recovery token is still fetched before the retry decision after
  a failed arbitration and after the retry event after a failed
  transaction. Each step has its own unit test. Behavior is unchanged: the
  transport-call order, constants, error texts, sentinels, observer events,
  counters and the public API stay as they were.

- Split the per-byte echo path of the bus into named steps in
  `protocol/bus_echo.go`: `sendSymbolWithEcho` and `sendRawWithEcho` move out
  of `protocol/bus.go`, and `sendRawWithEcho` now runs the echo write, the
  echo read, the three SYN-intrusion guards, the payload-0xAA AUTO-SYN
  absorption and the value-mismatch classification as separate functions,
  each with its own unit test. Behavior is unchanged: the transport-call
  order, the echo-wait phase, error texts, sentinels, observer events,
  counters and the public API stay as they were.

- Rename the work-item-coded transport capability descriptor to behavior
  names directly, with no alias and no migration step; behavior, wire output
  and build tags are unchanged:
  - files: `transport/aa22_capabilities.go` → `transport/capability_evidence.go`
    and `transport/aa22_capabilities_test.go` →
    `transport/capability_evidence_test.go`;
  - evidence: `AA22Evidence` → `CapabilityEvidence`, `AA22Unknown` →
    `EvidenceUnknown`, `AA22Hypothesis` → `EvidenceHypothesis`, `AA22Proven`
    → `EvidenceProven`;
  - backend kind: `AA22TransportKind` → `BackendKind`, `AA22KindUnknown` →
    `KindUnknown`, `AA22KindLocalRaw` → `KindLocalRaw`, `AA22KindENH` →
    `KindENH`, `AA22KindENS` → `KindENS`, `AA22KindTCP` → `KindTCP`,
    `AA22KindUDP` → `KindUDP`, `AA22KindEBUSDCommand` → `KindEBUSDCommand`;
  - stream encoding: `AA22Encoding` (type) → `StreamEncoding`,
    `AA22EncodingUnknown` → `EncodingUnknown`, `AA22EncodingRaw` →
    `EncodingRaw`, `AA22EncodingLogical` → `EncodingLogical`;
  - descriptor: `AA22Capabilities` → `Capabilities` with fields `AA22Kind` →
    `Kind`, `AA22Encoding` → `Encoding`, `AA22PhysicalArbitration` →
    `PhysicalArbitration`, `AA22AutonomousPreparedResponse` →
    `AutonomousPreparedResponse`, `AA22ObservedEcho` → `ObservedEcho`,
    `AA22CaptureTimestamps` → `CaptureTimestamps`, `AA22QualifiedTiming` →
    `QualifiedTiming`;
  - provider and queries: `AA22CapabilityProvider` → `CapabilityProvider`,
    method `AA22TransportCapabilities` → `TransportCapabilities` (also on
    `LocalGPIOBackend`), `AA22QueryCapabilities` → `QueryCapabilities`,
    method `AA22DeadlineSuitable` → `DeadlineSuitable`;
  - package comments no longer cite external planning documents.
  `scripts/rename_capability_names.py` reproduces the rename.

- Rename the externally visible work-item-coded strings of the local worker,
  the local GPIO transport and the passive-capture smoke command directly,
  with no alias, no dual acceptance and no migration step:
  - build tag: `aa29_local_gpio` → `local_gpio` (transport and smoke command;
    build with `go build -tags local_gpio ./cmd/passive-capture-smoke`);
  - local GPIO platform-profile digest domain: `aa29.profile.1` →
    `local_gpio.profile.1`. Every profile digest changes, so every
    owner-provisioned platform profile must be digested again before the next
    RAW trial;
  - smoke command name, flag-set name and message prefix: `aa29-smoke` →
    `passive-capture-smoke` (`aa29-smoke: usage`, `aa29-smoke: profile:`,
    `aa29-smoke: a passive invariant did not hold`, `aa29-smoke: profile
    document invalid`, `aa29-smoke: capture limits invalid`, `aa29-smoke:
    read-only mapping refused` and `aa29-smoke: built without linux/arm64 and
    the aa29_local_gpio tag; refusing to run` take the new prefix and tag);
  - `-profile` flag help: `owner-provisioned AA29 platform profile (JSON)` →
    `owner-provisioned local GPIO platform profile (JSON)`;
  - engine errors: `localworker: aa25 invalid config` → `localworker: engine
    invalid config`, `localworker: aa25 missing port` → `localworker: engine
    missing port`, `localworker: aa25 invalid prepared response` →
    `localworker: engine invalid prepared response`;
  - responder errors: `localworker: aa26 invalid responder configuration` →
    `localworker: responder invalid configuration`, and `localworker: aa26 …`
    → `localworker: responder …` for `worker, stream or clock domain
    mismatch`, `plan reference is not the adopted plan`, `wire authority is
    held`, `no matching initiator hold`, `wire port refused`, `clock
    regression` and `address not admitted`;
  - local GPIO transport errors: `transport: aa29 …` → `transport: local
    GPIO …` for `platform profile missing`, `platform profile not qualified`,
    `resource descriptor invalid`, `control resource missing`, `control
    resource does not match`, `lease not admitted`, `backend closed` and
    `mapping port refused the descriptor`.
- Rename the work-item-coded local worker, local GPIO transport and smoke
  command files and identifiers to behavior names. The command directory
  `cmd/aa29-smoke` becomes `cmd/passive-capture-smoke` (its internal `capture`
  package moves with it; the file names inside are unchanged) and the ignored
  built binary is `/passive-capture-smoke`. Files in `localworker` and
  `transport`: `aa23_plans.go` → `plans.go`, `aa23_plans_test.go` →
  `plans_test.go`, `aa24_ipc.go` → `ipc.go`, `aa24_ipc_test.go` →
  `ipc_test.go`, `aa25_engine.go` → `engine.go`, `aa25_engine_test.go` →
  `engine_test.go`, `aa26_responder.go` → `responder.go`,
  `aa26_responder_test.go` → `responder_test.go`,
  `aa29_local_gpio_linux_arm64.go` → `local_gpio_linux_arm64.go`,
  `aa29_local_gpio_linux_arm64_test.go` → `local_gpio_linux_arm64_test.go`.
  Identifiers drop the `AA23`, `AA24`, `AA25`, `AA26` and `AA29` codes (for
  example `AA23Registry` → `Registry`, `ErrAA24Full` → `ErrFull`,
  `AA25NewEngine` → `NewEngine`, `AA26ErrWireBusy` → `ErrWireBusy`, `aa24Lane`
  → `lane`). Package-level names of the local GPIO backend take `LocalGPIO`
  instead of the code (`AA29Backend` → `LocalGPIOBackend`,
  `AA29PlatformProfile` → `LocalGPIOPlatformProfile`, `AA29GPIODescriptor` →
  `LocalGPIODescriptor`, `AA29ErrClosed` → `ErrLocalGPIOClosed`, `AA29Open` →
  `OpenLocalGPIO`), while their fields and methods drop it (`AA29Stats()` →
  `Stats()`, `AA29Lease.AA29ProfileDigest` → `LocalGPIOLease.ProfileDigest`).
  Exported package-level names that would collide inside `localworker` take
  the area of their file (Plan, IPC, Engine, Responder): `AA23Limits` →
  `PlanLimits`, `AA24Config` → `IPCConfig`, `AA24Limits` → `IPCLimits`,
  `AA25Config` → `EngineConfig`, `AA25ErrInvalidConfig` →
  `ErrEngineInvalidConfig`, `AA25Stats` → `EngineStats`, `AA26Config` →
  `ResponderConfig`, `AA26ErrClock` → `ErrResponderClock`, `AA26ErrIdentity` →
  `ErrResponderIdentity`, `AA26ErrInvalidConfig` →
  `ErrResponderInvalidConfig`, `AA26Stats` → `ResponderStats`,
  `ErrAA23Capacity` → `ErrPlanCapacity`, `ErrAA23Expired` → `ErrPlanExpired`,
  `ErrAA23InvalidLimits` → `ErrPlanInvalidLimits`, `ErrAA23Oversize` →
  `ErrPlanOversize`, `ErrAA23Revoked` → `ErrPlanRevoked`, `ErrAA24Capacity` →
  `ErrIPCCapacity`, `ErrAA24Clock` → `ErrIPCClock`, `ErrAA24Expired` →
  `ErrIPCExpired`, `ErrAA24Identity` → `ErrIPCIdentity`,
  `ErrAA24InvalidLimits` → `ErrIPCInvalidLimits`, `ErrAA24Oversize` →
  `ErrIPCOversize`, `ErrAA24Revoked` → `ErrIPCRevoked`; the fields and methods
  that share these tokens drop the code, and unexported collisions follow the
  same rule. Import aliases that only carried the code are removed, comments
  name the area instead of the code, and test messages lose their leading code
  tag; test function names are unchanged. The `aa29_local_gpio` build tag, the
  `aa29.profile.1` digest domain, the flags, the report JSON keys and every
  usage and error text are unchanged. `scripts/rename_local_worker_names.py`
  reproduces the change and prints the full identifier map with `--print-map`.

- Add package documentation in new comment-only `doc.go` files for the root
  package `ebusgo` and the packages `determinism`, `emulation`, `errors`,
  `internal/crc` and `types`. Each file holds only the package comment and
  the package clause; no code, API or protocol behavior changes.

- Rename the passive-capture smoke command internals under `cmd/aa29-smoke`
  to behavior names. The internal package `internal/aa31capture` becomes
  `internal/capture`. Files: `aa31_smoke_linux_arm64.go` →
  `smoke_linux_arm64.go`, `aa31_smoke_linux_arm64_test.go` →
  `smoke_linux_arm64_test.go`, `aa31_smoke_unsupported.go` →
  `smoke_unsupported.go`, and in the package `aa31_capture.go` →
  `capture.go`, `aa31_capture_test.go` → `capture_test.go`,
  `aa31_mapping_unix.go` → `mapping_unix.go`, `aa31_mapping_unix_test.go` →
  `mapping_unix_test.go`. Identifiers drop the `AA31`/`aa31` prefix (for
  example `AA31DecodeProfile` → `DecodeProfile`, `AA31ErrProfile` →
  `ErrProfile`, `aa31ParseOptions` → `parseOptions`), import aliases that only
  carried the prefix are removed, and the exceptions are `aa31Capture` →
  `runCapture`, `aa31Main` → `run`, the window type `aa31Window` →
  `readOnlyWindow`, the mapper type `aa31Mapper` → `fileMapper` and
  `aa31Case` → `tc`. Test function names are unchanged; the two tests that
  required the prefix on every identifier are removed. The command directory,
  the `aa29_local_gpio` build tag, the flags, the report JSON keys and every
  usage and error text are unchanged.
  `scripts/rename_smoke_capture_names.py` reproduces the change.

- Rename `protocol/telegram_fsm` to `protocol/telegramfsm` and
  `protocol/ebus_standard` to `protocol/ebusstandard`. The `types` package is
  retained. Consumers must update imports; the old paths have no forwarding
  packages. Protocol bytes and native data are unchanged.

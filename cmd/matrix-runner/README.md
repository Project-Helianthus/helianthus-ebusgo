# matrix-runner

`matrix-runner` plans and runs `adaptermux-v2`, the two-axis transport
conformance matrix of the AdapterMux ([`adaptermux/`](../../adaptermux)): 173
cells. It writes one directory per case (`configs/`, `logs/runner.log`,
`verdict.json`) and an `index.json` under `--output-dir`. The case inventory,
the clients, the synthetic contender, the ebusd relay and the write guard are
in [`internal/matrix`](../../internal/matrix).

Without `--execute` it is a dry run: nothing is executed, and each log of an
executable cell lists the commands a real run would execute.

```sh
go run ./cmd/matrix-runner --output-dir results-plan
```

The schema is defined in
[M7-adaptermux-conformance-matrix.md](https://github.com/Project-Helianthus/helianthus-gateway/blob/main/matrix/M7-adaptermux-conformance-matrix.md).
The runner starts processes and opens sockets, so it needs a host system; a
TinyGo build only refuses to run.

## Inventory

Case IDs are `<TRANSPORT>-<INVARIANT>`. Transports in axis-1 order are `ENS`,
`ENH`, `UDP`, `TCP`, `UARTENS`, `UARTENH` and `UARTRAW`. Each transport has
AD01–AD10, AD12, PX01–PX12 and CX01. The compatibility cells come last:
`ENS-DS01`, `ENH-DS01`, `UDP-DS01`, `TCP-DS01` and `EBUSD-ES01`.
`matrix_inventory_version` is `4`. Adding, removing or renaming a cell, or
changing a cell's assertion, category or workload, bumps it.

Reserved cells are written without executing any command. When a cell matches
more than one category, the first matching row below wins:

| Category | Outcome | Reason | Cells | Count |
|---|---|---|---|---|
| BI-02 | `blocked-infra` (`infra_reason`) | `uart_direct_hardware_absent` | every `UART*` cell | 72 |
| PL-01 | `planned` (`planned_reason`) | `mux_southbound_plain_not_implemented` | every `UDP-*`, `TCP-*` grid cell | 48 |
| PL-04 | `planned` | `fifo_order_superseded_by_address_priority` | `ENS`/`ENH` × PX05–PX08 | 8 |

PL-04 holds the cells that assert FIFO registration order between external
contenders: address priority replaced FIFO order
([adapter-arbitration-decision.md](https://github.com/Project-Helianthus/helianthus-gateway/blob/main/docs/architecture/adapter-arbitration-decision.md)),
so they stay reserved until they are re-specified for address priority. The
category RS (`cell_awaiting_respecification`, not accepted by the gate) stays
defined for a future re-specification, and no cell carries it.

The expected-failure inventory is fixed: XF-01 on `TCP-CX01` only, and no
option changes it. The 45 executable cells are `ENS`/`ENH` × AD01–AD10, AD12,
PX01–PX04, PX09–PX12, CX01, plus the five compatibility cells.

## Flags

| Flag | Meaning |
|---|---|
| `--output-dir <path>` | matrix output directory (default `results`) |
| `--cases <ids>` | comma-separated case IDs (default: every selected case) |
| `--execute` | execute commands instead of planning them |
| `--transports ENS,ENH` | run only the cells of these transports, which one hardware setup serves; `EBUSD-ES01` goes with `ENH` |
| `--session-id <label>` | opaque session label, shared by every invocation of one session |
| `--candidate <label>` | opaque candidate label, shared by every invocation of one session |
| `--target local\|ha-addon` | execution target (default `local`); must be given explicitly with `--transports` |
| `--hardware-setup <label>` | opaque label of the setup that runs the selected transports |
| `--settle-delay <duration>` | delay after service startup (default 3s) |
| `--case-timeout <duration>` | per-case timeout (default 2m, 0 disables it) |
| `--start-gateway`, `--stop-gateway` | shell commands that start and stop the gateway |
| `--start-ebusd`, `--stop-ebusd` | shell commands that start and stop ebusd, for the cells that use it |
| `--smoke-command` | shell command that judges the cell |
| `--external-client ebusd\|vrc-explorer` | CX01 external client (default `ebusd`) |
| `--mux-enh-addr host:port` | mux ENH listener for the synthetic clients (PX cells, AD08, AD12) |
| `--ebusd-command-addr host:port` | ebusd command port for the ebusd workload and the guarded relay |
| `--vrc-explorer-command <path>` | VRC Explorer executable for CX01 with `--external-client vrc-explorer` |
| `--workload-initiator-addr <hex>` | initiator address of the harness clients |
| `--workload-target-addr <hex>` | target on the bus for the ordinary identification workload |
| `--local-target-addr <hex>` | unused responder-only address for the mux target in PX09–PX11 |

`--session-id`, `--candidate` and `--hardware-setup` are required with
`--transports` and with `--execute`. Labels may contain letters, digits, `.`,
`_` and `-`, up to 64 characters. An empty label is rejected at start, and so
is any label containing `:` or `/` (a host and port, or a path). Labels
are opaque: do not put addresses, serials or other source coordinates in
them.

## One session, one invocation per setup

```sh
for setup in ENS ENH UDP TCP; do
  matrix-runner --execute \
    --output-dir results-session-a \
    --transports "$setup" --hardware-setup "setup-$(echo "$setup" | tr A-Z a-z)" \
    --session-id session-a --candidate candidate-a --target ha-addon \
    --start-gateway scripts/adaptermux_v2_addon_gateway_started.sh \
    --stop-gateway scripts/adaptermux_v2_addon_stop.sh \
    --start-ebusd scripts/adaptermux_v2_addon_client_started.sh \
    --stop-ebusd scripts/adaptermux_v2_addon_stop.sh \
    --smoke-command "python3 scripts/adaptermux_v2_smoke.py" \
    --mux-enh-addr ... --ebusd-command-addr ... \
    --workload-initiator-addr f7 --workload-target-addr 15 --local-target-addr "$LOCAL_TARGET_HEX"
done
matrix-runner --output-dir results-session-a \
  --transports UARTENS,UARTENH,UARTRAW --hardware-setup setup-none \
  --session-id session-a --candidate candidate-a --target ha-addon
```

Each invocation writes only its own case directories. It then rebuilds
`index.json` from every `verdict.json` in the output directory, in inventory
order. The invocation fails before running anything, and the rebuild fails
rather than merging, when the directory holds:

- a verdict from another session, candidate or target;
- a second hardware setup for a transport;
- a directory that is not an inventory case, or a verdict whose case ID,
  suite, southbound transport or invariant disagrees with the inventory;
- an executed verdict without a setup label.

Re-running a case replaces its directory. Cells that have not run yet are
missing from the index, so the gate's exact-inventory rule rejects a partial
aggregate. UART cells record an empty `hardware_setup` because no setup for
them exists.

## Workloads and pass criteria

Each case's `configs/workload.json` records the cell's class, assertion,
workload, pass criterion and category. A run sets the usual `MATRIX_*`
variables, plus `MATRIX_SOUTHBOUND_TRANSPORT`, `MATRIX_INVARIANT`,
`MATRIX_INVARIANT_FAMILY`, `MATRIX_COMPOSITION`, `MATRIX_NORTHBOUND_CLIENT`,
`MATRIX_HARDWARE_SETUP`, `MATRIX_SESSION_ID`, `MATRIX_CANDIDATE`,
`MATRIX_CELL_CLASS`, `MATRIX_OUTPUT_DIR` and `MATRIX_AD10_PAIRED_CASES`. The
smoke command uses them to run the check for that invariant.

- AD cells and compatibility cells pass when the smoke command exits 0.
- AD05 listens only. The runner sends ebusd `grab` and `grab result all` after
  the smoke command's baseline reading and `grab result all` again when the
  smoke command has ended; both act on ebusd's record of what it received and
  send nothing to the bus. The counts of the broadcast entries
  (`QQfePBSB… = count`) must have risen. The smoke command observes its whole
  window and requires broadcast frames (target `0xfe`) from another source on
  the passive path. A quiet bus fails the cell, so set
  `MATRIX_SMOKE_WINDOW_SEC` long enough for periodic broadcasts. A broadcast
  that ebusd itself transmits inside the window is not told apart.
- AD06 also runs the ebusd workload: `state`, `scan ZZ`, and `hex ZZ070400`.
- AD08 runs two synthetic ENH clients on the mux ENH listener, one with
  `--workload-initiator-addr` and one with the replacement initiator below. In
  each of three rounds both bid at once and send one 07 04 identification
  telegram. Every SEND must be answered by the symbol that client sent. The
  smoke command requires identification frames from two external initiators,
  so neither of the two may be the gateway's own source.
- AD12 runs one synthetic ENH client that sends four B524 register reads
  (`02 00 00 00 RR RR`) to the workload target: register `0x00A9`, register
  `0x00AA`, and one register each, chosen from the two addresses, whose request
  CRC is `0xA9` or `0xAA`. Each reserved byte goes out as its two wire symbols
  (`A9 00`, `A9 01`), each symbol must be echoed, and each response must decode
  with a matching CRC. The workload target must answer B524 register reads; a
  NACK or no answer fails the cell. The smoke command requires B524 frames from
  an external initiator on the passive path and no escape-pair verification
  failure.
- AD07 runs the same ebusd workload while the gateway runs its own
  transactions, so both sessions bid at the same SYN boundaries.
- AD04 and AD09 are operator adapter actions. The runner names the case and
  asks for its ID; after the smoke command announces the action (on its
  output and on the controlling terminal, once its first reading is taken)
  the operator resets the adapter (AD04) or disconnects the adapter's host
  link and reconnects it (AD09) inside the case window. The evidence records
  `operator_cue` as `terminal` or `case_log_only`. The smoke command asks
  again, at that moment, for the case ID typed on the terminal; without it
  (skipped, or no terminal) the cell fails and says so in its reasons. Set
  `MATRIX_SMOKE_WINDOW_SEC` long enough for the action and the recovery.
- PX01–PX04 and PX12 also run the synthetic ENH contender on the mux ENH listener. It
  drives the stimulus of the cell's own invariant, then three 07 04
  identification telegrams through START/SEND, with every echoed symbol and
  the response CRC verified; the telegrams must complete after the stimulus.
  `logs/client.json` records the stimulus and what the contender observed.

  | Invariant | Stimulus | The contender requires |
  |---|---|---|
  | PX01 | one START, then, once the initiator handoff counter increases, a START for a different initiator so the first bid is replaced | a STARTED or FAILED before that proof, or buffered with it, makes the contender bid again, it does not end the stimulus; silence is not proof the bid was forwarded; the replacement is granted once; the workload bids with the replacement initiator; a STARTED or FAILED naming the replaced initiator, or one that no outstanding START explains, fails the cell from the replacement START on, including one that arrives together with the replacement grant, during the workload and until the absorb bound after the replacement |
  | PX02 | one START and an INFO request, then the session closes once the bid is shown forwarded (see below), leaving it for the absorb barrier | a STARTED or FAILED before that proof, or buffered with it, makes the contender bid again; silence is not proof the bid was forwarded; the next session bids with a different initiator and its telegrams complete; a grant handed out before the barrier absorbed the cancelled bid's result reaches that session as a STARTED or FAILED naming the cancelled initiator, or as one that no outstanding START explains, and fails the cell until the absorb bound after the close |
  | PX03 | the contender wins the bus, sends the command up to its length byte and stops before the CRC, so no command ACK can come | the bus closes the telegram with SYN; the contender bids again at once |
  | PX04 | the contender wins the bus and completes its command; a controlled target stops mid-response and SYN arrives while response bytes are still missing | the next bid is granted from that state; a target that delivers its whole response fails the cell |
  | PX12 | another session has won the bus and sent a command byte; this session sends one SYN without owning the bus | the mux answers `ERROR_HOST` during that transaction, within one client step (5 s) of the SEND even while bus symbols keep arriving |

  The absorb bound is the mux's default START deadline of 5 s: a result of
  a replaced or cancelled bid can still arrive until then, so PX01 and PX02
  watch for it that long. The runner reads
  `ebus_adaptermux_start_handoffs_total{initiator="0x…"}` before sending START.
  An increase for the same initiator proves the handoff. The runner reads the
  same `MATRIX_METRICS_URL` or `MATRIX_GATEWAY_BASE_URL/metrics` as smoke. An
  unavailable counter leaves the cell unmeasured and prevents a pass.
  Reserve the test initiator for the contender during these cases. The
  replacement initiator, also used by the PX02 workload, is the
  first of F1, F3, F7, 71, 31, 13, 17, 10, 30, 70 and FF that differs from
  `--workload-initiator-addr`; choose a setup where no device uses it.

  PX04 needs a controlled target that stops after the response length byte.
  A target that delivers the whole response fails the cell, because the
  contender would then be in the response-ACK phase. Every stimulus sends
  only symbols of an allowlisted identification telegram, or a SYN, so no
  request other than 07 04 can reach a device.
- PX09–PX11 open a separate mux target session at `--local-target-addr`.
  Choose an unused responder-only address distinct from the ordinary
  workload target. The target stages a synthetic answer only after it sees
  the echoed 07 04 header. PX09 checks the target stream and the complete
  identification answer. PX10 also records `request_to_answer_ns` from
  sending the last request symbol to receiving ACK at the contender. This
  is elapsed client time and includes transport and scheduling overhead.
  PX11 holds COMMIT until the target reports the request ended without a
  ready answer. The target must return the late error, the contender must
  see SYN without a reply, and the `late` responder event counter must rise.
  `logs/client.json` records these observations.
- CX01 runs the client chosen with `--external-client`. With `ebusd`, it is
  the ebusd workload. With `vrc-explorer`, it is a read-only scan whose only
  endpoint is the guarded ebusd command relay.
- AD10 compares against the cases in `MATRIX_AD10_PAIRED_CASES`: `S-DS01`, and
  `EBUSD-ES01` for ENH.

A client's result is written to `logs/client.json`. The cell passes only when
the smoke command and the client workload both pass.

The client starts only after the smoke command has taken its baseline
reading. The runner sets `MATRIX_SMOKE_READY_FILE` to `logs/smoke.ready` in
the case directory and starts the client once that file exists, so the
client's first frames fall inside the measured window. If the smoke command
ends without creating it (a refusal, a missing signal, a surface that does
not answer), the client is not started and the cell fails with
`client not started`.

## Smoke command

The runner judges a cell with the command given as `--smoke-command`. It gets
the cell in the `MATRIX_*` variables above and in `MATRIX_CASE_ID`,
`MATRIX_SUITE`, `MATRIX_CASE_KIND`, `MATRIX_TARGET`, `MATRIX_CASE_DIR`,
`MATRIX_CONFIG_DIR`, `MATRIX_LOG_DIR`, `MATRIX_GATEWAY_TRANSPORT`,
`MATRIX_EBUSD_TRANSPORT`, `MATRIX_USES_EBUSD` and `MATRIX_SMOKE_READY_FILE`,
and the runner hands the value of `--ebusd-command-addr` to every cell command
as `MATRIX_EBUSD_COMMAND_ADDR` (a value exported in the runner's environment
that differs from the option stops the runner at start). The runner passes its
own environment on to the command. Exit status 0 passes; every other status
fails the cell.

The smoke command of this matrix is
[`scripts/adaptermux_v2_smoke.py`](../../scripts/adaptermux_v2_smoke.py)
(Python 3, standard library only). It reads a running gateway over HTTP:
`/portal/api/v1/bus/observability`, `/metrics`, `/debug/vars`, `/graphql` and
`/mcp`. It only reads. For the cells with a semantic record (AD10, DS01,
ES01) it compares the GraphQL root `system` with the eBUS driver's member
`query.system` of the namespace `ebusreg`, which it finds with
`driver_namespaces_list` and `driver_members_list` and reads with
`driver_member_get`. It writes `smoke_evidence.json` into the case directory.

Export these before the run; the runner passes them on:

| Variable | Meaning |
|---|---|
| `MATRIX_GATEWAY_BASE_URL` | base URL of the gateway (required unless every surface has its own URL) |
| `MATRIX_BUS_OBSERVABILITY_URL`, `MATRIX_METRICS_URL`, `MATRIX_DEBUG_VARS_URL`, `MATRIX_GRAPHQL_URL`, `MATRIX_MCP_URL` | URL of one surface, instead of the base URL |
| `MATRIX_EXTERNAL_WRITE_POLICY` | write policy the gateway must report: `invalidate_only`, `record_only` or `record_and_invalidate` |
| `MATRIX_SMOKE_WINDOW_SEC`, `MATRIX_SMOKE_POLL_SEC`, `MATRIX_SMOKE_HTTP_TIMEOUT_SEC` | case window (default 60), pause between readings (3) and HTTP timeout (10) |

| Exit | Meaning |
|---|---|
| 0 | pass |
| 1 | fail |
| 2 | usage error: missing or invalid context |
| 3 | refused: a cell this command cannot judge, or a case of another matrix inventory version |
| 4 | signal missing: the gateway does not publish a series the check requires |

A measure whose series the gateway does not publish is recorded as not
measured (`null`) with its reason, never as zero. The gateway does not publish
the discontinuity, reconnect, contended-selection and retained-bid series, so
AD04, AD07 and AD09 end with status 4.

## Add-on target commands

On `--target ha-addon` the supervisor starts the gateway and the external
client, so these commands only verify them. They start and stop nothing, send
only HTTP GET requests (and the one ebusd line `state`), and read the same
gateway URL variables as the smoke command, plus `MATRIX_HEALTH_URL` for
`/portal/api/v1/health`.

| Command | Option | Effect |
|---|---|---|
| [`adaptermux_v2_addon_gateway_started.sh`](../../scripts/adaptermux_v2_addon_gateway_started.sh) | `--start-gateway` | waits for the cell's transport class, the proxy listener (mux cells) and startup phase `LIVE_READY` |
| [`adaptermux_v2_addon_client_started.sh`](../../scripts/adaptermux_v2_addon_client_started.sh) | `--start-ebusd` | waits for the external client: bus symbols reach a session of the proxy listener (mux cells) and ebusd reports an acquired signal |
| [`adaptermux_v2_addon_stop.sh`](../../scripts/adaptermux_v2_addon_stop.sh) | `--stop-gateway`, `--stop-ebusd` | records the gateway's counters in `gateway_counters_end.json` in the case directory |

`MATRIX_ADDON_WAIT_SEC` (default 60), `MATRIX_ADDON_POLL_SEC` (2) and
`MATRIX_ADDON_HTTP_TIMEOUT_SEC` (10) set their waits. Each command states its
exit statuses in its header.

Run the tests of the four commands with
`python3 scripts/adaptermux_v2_smoke_test.py` and
`python3 scripts/adaptermux_v2_addon_commands_test.py`; they need no gateway.

## Write safety

No cell writes to a field device. Every client the harness drives passes an
allowlist of identification and read requests:

- 07 04 identification;
- B509 register read (`0D`, `29`);
- B524 read (`02`/`06` with operation `00`, and `03`);
- B555 timer read (`A3`–`A5`).

These match the gateway's own request-intent classification. Broadcast
targets, initiator targets, and every other request are refused.

- The synthetic contender and the ebusd workload check every request before
  writing the first byte. A single refused request means nothing is sent.
- The ebusd workload accepts only `state`, `info`, `scan ZZ` and
  `hex [-s QQ] ZZPBSBNN…`.
- The listen-only ebusd client of AD05 accepts only `grab` and
  `grab result all`. The workload guard and the relay do not admit them.
- The VRC Explorer runs only as `scan --transport tcp --preset recommended`
  against a local relay. The relay checks each command line. A refused line is
  answered `ERR` locally and never reaches ebusd, and any refusal fails the
  cell.

No flag overrides the guard. An owner override of the transport gate never
authorizes live writes.

Class W cells are adapter-side actions: `UDP-DS01`, `TCP-DS01` and the AD04
and AD09 cells of the `ENS` and `ENH` rows today, and the plain rows once they
leave PL-01. Immediately
before such a cell's first command, the runner asks the operator to type the
case ID. Without that answer the cell fails and no command runs. An
`--execute` run with a W cell selected is rejected at start unless a
confirmation prompt is available.

## Transport check

`scripts/transport_gate.sh` reads the report named by
`TRANSPORT_MATRIX_REPORT`, the `index.json` of a session, when a change
touches the gated transport or protocol files. It names a missing, unknown or
duplicate cell and every unaccepted result, and it never blocks: the adapter
matrix is a recorded level, not a merge condition. The accepted results are
those of section 4 of the gateway's
[transport-gate-policy-v2.md](https://github.com/Project-Helianthus/helianthus-gateway/blob/main/docs/testing/transport-gate-policy-v2.md).
The inventory the script declares is rendered from `internal/matrix` by a test
there, so the two cannot drift.

```sh
TRANSPORT_MATRIX_REPORT=results-session-a/index.json ./scripts/transport_gate.sh
```

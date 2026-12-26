#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# The caller's gate settings must not reach the cases: each one sets what it needs.
unset TRANSPORT_GATE_BASE_REF TRANSPORT_GATE_OWNER_OVERRIDE TRANSPORT_GATE_OWNER_REASON TRANSPORT_MATRIX_REPORT
# Mock only Git's read-only inputs; run the complete gate without repository writes.
git() {
  case "$1" in
    rev-parse) return 0 ;;
    diff)
      # Fixtures list both sides of renames, as Git does with --no-renames.
      if [[ " $* " != *' --no-renames '* ]]; then
        echo 'FAIL: git diff must disable rename detection' >&2
        return 2
      fi
      printf '%s\n' "${TEST_CHANGED_FILES}"
      ;;
    *) return 2 ;;
  esac
}
export -f git

fixture_dir="$(mktemp -d)"
trap 'rm -rf "$fixture_dir"' EXIT

# Writes a synthetic adaptermux-v2 report built from the inventory the gate
# declares (a Go test of internal/matrix pins that declaration to the runner).
# Modes alter one field or one case, or the whole file.
write_report() {
  local path="$1" mode="$2"
  python3 -I - "$path" "$mode" "${repo_root}/scripts/transport_gate.sh" <<'PY'
import json
import sys

path, mode, gate = sys.argv[1:4]
if mode in ("not-json", "too-deep"):
    with open(path, "w", encoding="utf-8") as handle:
        handle.write("not json" if mode == "not-json" else "[" * 200000)
    raise SystemExit(0)

with open(gate, "r", encoding="utf-8") as handle:
    text = handle.read()
declared = {}
exec(text.split("# BEGIN adaptermux-v2 inventory declaration", 1)[1]
         .split("# END adaptermux-v2 inventory declaration", 1)[0], declared)

cases = []
for line in declared["CELLS"].strip().splitlines():
    case_id, row, southbound, invariant, category = line.split()
    case = {
        "case_id": case_id, "southbound_transport": southbound, "invariant": invariant,
        "session_id": "session-a", "candidate": "candidate-a", "target": "local",
        "hardware_setup": "setup-" + row.lower(), "outcome": "pass", "expected": "pass",
        "expectation": "", "infra_reason": "", "planned_reason": "",
    }
    if category != "-":
        outcome, reason = declared["CATEGORIES"][category]
        case["outcome"] = outcome
        case["infra_reason" if outcome == "blocked-infra" else "planned_reason"] = reason
        if category == "BI-02":
            case["hardware_setup"] = ""
    if case_id in declared["EXPECTED_FAILURES"]:
        case["expected"] = "fail"
        case["expectation"] = declared["EXPECTED_FAILURES"][case_id][1]
    cases.append(case)

by_id = {case["case_id"]: case for case in cases}
report = {
    "suite": "adaptermux-v2", "matrix_inventory_version": "4", "session_id": "session-a",
    "candidate": "candidate-a", "target": "local", "cases": cases,
}

executable = by_id["ENS-AD01"]
reserved_planned = by_id["ENS-PX05"]
reserved_blocked = by_id["UARTENS-AD01"]
changes = {
    "pass": lambda: None,
    "blocked-no-signal": lambda: executable.update(outcome="blocked-infra", infra_reason="adapter_no_signal"),
    "other-suite": lambda: report.update(suite="another-suite"),
    "old-version": lambda: report.update(matrix_inventory_version="1"),
    "no-session": lambda: report.pop("session_id"),
    "no-candidate": lambda: report.pop("candidate"),
    "no-target": lambda: report.pop("target"),
    "no-cases": lambda: report.pop("cases"),
    "missing-cell": lambda: cases.remove(by_id["ENH-CX01"]),
    "unknown-cell": lambda: cases.append(dict(executable, case_id="ENS-AD11")),
    "duplicate-cell": lambda: cases.append(dict(executable)),
    "other-session": lambda: executable.update(session_id="session-b"),
    "other-candidate": lambda: executable.update(candidate="candidate-b"),
    "other-target": lambda: executable.update(target="ha-addon"),
    "other-southbound": lambda: executable.update(southbound_transport="enh"),
    "other-invariant": lambda: executable.update(invariant="AD02"),
    "other-expected": lambda: executable.update(expected="fail"),
    "failed": lambda: executable.update(outcome="fail"),
    "xpass": lambda: executable.update(outcome="xpass"),
    "xfail": lambda: executable.update(outcome="xfail"),
    "planned": lambda: executable.update(outcome="planned"),
    "blocked-other": lambda: executable.update(outcome="blocked-infra", infra_reason="other"),
    "not-a-string": lambda: executable.update(outcome=["pass"]),
    "reserved-outcome": lambda: reserved_planned.update(outcome="pass"),
    "planned-reason": lambda: reserved_planned.update(planned_reason="other"),
    "infra-reason": lambda: reserved_blocked.update(infra_reason="other"),
    "no-setup": lambda: executable.update(hardware_setup=""),
    "second-setup": lambda: by_id["ENS-AD02"].update(hardware_setup="setup-other"),
}
changes[mode]()
with open(path, "w", encoding="utf-8") as handle:
    json.dump(report, handle)
PY
}

check_gate() {
  local name="$1" files="$2" expected_status="$3" expected_output="$4"
  local report="${5:-}" override="${6:-}" reason="${7:-}"
  local output status=0
  output="$(
    TEST_CHANGED_FILES="${files}" TRANSPORT_GATE_BASE_REF=synthetic-base \
      TRANSPORT_GATE_OWNER_OVERRIDE="${override}" TRANSPORT_GATE_OWNER_REASON="${reason}" \
      TRANSPORT_MATRIX_REPORT="${report}" bash "${repo_root}/scripts/transport_gate.sh" 2>&1
  )" || status=$?
  if [[ "${status}" -ne "${expected_status}" || "${output}" != "${expected_output}" ]]; then
    printf 'FAIL: %s (exit %s): %s\n' "${name}" "${status}" "${output}" >&2
    exit 1
  fi
  printf 'PASS: %s\n' "${name}"
}

not_triggered='transport gate: not triggered.'
not_run='transport gate: adapter matrix not run (no report), not a merge condition.'
check_gate 'test-only diff' $'transport/example_test.go\nprotocol/example_test.go' 0 "${not_triggered}"
check_gate 'production transport file' 'transport/example.go' 0 "${not_run}"
check_gate 'production transport test.go suffix' 'transport/latest.go' 0 "${not_run}"
check_gate 'mixed diff' $'transport/example_test.go\ntransport/example.go' 0 "${not_run}"
check_gate 'production before test' $'transport/example.go\ntransport/example_test.go' 0 "${not_run}"
check_gate 'production protocol file' 'protocol/example.go' 0 "${not_run}"
check_gate 'production protocol test.go suffix' 'protocol/contest.go' 0 "${not_run}"
check_gate 'transport production-to-test rename' $'transport/example.go\ntransport/example_test.go' 0 "${not_run}"
check_gate 'protocol production-to-test rename' $'protocol/example.go\nprotocol/example_test.go' 0 "${not_run}"
check_gate 'test-to-test rename' $'transport/old_test.go\ntransport/new_test.go' 0 "${not_triggered}"
check_gate 'unqualified fixture remains gated' 'transport/testdata/example.json' 0 "${not_run}"
check_gate 'non-test suffix remains gated' 'transport/example_test.go.txt' 0 "${not_run}"
check_gate 'unrelated file' 'scripts/example.sh' 0 "${not_triggered}"
check_gate 'vendor-neutral engine file is not triggered' 'transport/engine_cache.go' 0 "${not_triggered}"
check_gate 'vendor-neutral responder file is not triggered' 'transport/responder_timing.go' 0 "${not_triggered}"
check_gate 'vendor-neutral protocol responder file is not triggered' 'protocol/responder/frame.go' 0 "${not_triggered}"
check_gate 'engine file with gated transport file remains gated' $'transport/engine_cache.go\ntransport/latest.go' 0 "${not_run}"
check_gate 'adaptermux file is outside the matrix trigger' 'adaptermux/mux.go' 0 "${not_triggered}"
check_gate 'engine file is outside the matrix trigger' 'engine/scheduler.go' 0 "${not_triggered}"

missing_report="${fixture_dir}/absent-report.json"
check_gate 'missing report file is a recorded level' 'transport/example.go' 0 \
  "transport gate: report not found at ${missing_report}." "${missing_report}"

# Every report outcome is recorded: the exit status is 0 and the output names it.
check_report() {
  local name="$1" mode="$2" expected_output="$3"
  local report="${fixture_dir}/${mode}.json"
  write_report "${report}" "${mode}"
  check_gate "${name}" 'transport/example.go' 0 "${expected_output}" "${report}"
}

# The message of one unaccepted result, and of a report without the exact inventory.
result() {
  printf 'transport gate: adaptermux-v2 report has 1 unaccepted result(s).\ntransport gate:   %s' "$1"
}
inventory() {
  printf 'transport gate: adaptermux-v2 report does not carry the declared inventory of 173 cells exactly (1 problem(s)).\ntransport gate:   %s' "$1"
}

by_transport='ENS: pass=21, planned=4; ENH: pass=22, planned=4; UDP: pass=1, planned=24; TCP: pass=1, planned=24; UARTENS: blocked-infra=24; UARTENH: blocked-infra=24; UARTRAW: blocked-infra=24'
pass_prefix='transport gate: PASS (suite=adaptermux-v2, matrix_inventory_version=4, total=173;'
check_report 'complete matrix report passes' pass \
  "${pass_prefix} blocked-infra=72, pass=45, planned=56; by transport: ${by_transport})."
check_report 'executable cell without adapter signal is accepted' blocked-no-signal \
  "${pass_prefix} blocked-infra=73, pass=44, planned=56; by transport: ${by_transport/ENS: pass=21/ENS: blocked-infra=1, pass=20})."

check_report 'non-JSON report' not-json 'transport gate: invalid matrix report (not readable JSON: JSONDecodeError).'
check_report 'report nested too deeply' too-deep 'transport gate: invalid matrix report (not readable JSON: RecursionError).'
check_report 'report of another suite' other-suite \
  "transport gate: invalid matrix report (suite 'another-suite', want 'adaptermux-v2': the index.json written by cmd/matrix-runner)."
check_report 'report of another inventory version' old-version \
  "transport gate: adaptermux-v2 report has matrix_inventory_version '1'; the gate declares '4'."
check_report 'report without session' no-session 'transport gate: adaptermux-v2 report has no session_id.'
check_report 'report without candidate' no-candidate 'transport gate: adaptermux-v2 report has no candidate.'
check_report 'report without target' no-target 'transport gate: adaptermux-v2 report has no target.'
check_report 'report without cases list' no-cases 'transport gate: adaptermux-v2 report has no cases list.'

check_report 'missing cell is named' missing-cell "$(inventory 'missing 1 declared case(s): ENH-CX01')"
check_report 'unknown cell is named' unknown-cell "$(inventory "unknown case 'ENS-AD11'")"
check_report 'duplicate cell is named' duplicate-cell "$(inventory 'duplicate case ENS-AD01')"

check_report 'cell of another session' other-session \
  "$(result "ENS-AD01: session_id 'session-b' differs from the report's 'session-a'")"
check_report 'cell of another candidate' other-candidate \
  "$(result "ENS-AD01: candidate 'candidate-b' differs from the report's 'candidate-a'")"
check_report 'cell of another target' other-target \
  "$(result "ENS-AD01: target 'ha-addon' differs from the report's 'local'")"
check_report 'cell with another southbound transport' other-southbound \
  "$(result 'ENS-AD01: carries enh/AD01, the inventory says ens/AD01')"
check_report 'cell with another invariant' other-invariant \
  "$(result 'ENS-AD01: carries ens/AD02, the inventory says ens/AD01')"
check_report 'cell with another expected result' other-expected \
  "$(result "ENS-AD01: expected 'fail' does not match the expected-failure inventory")"
check_report 'failed cell' failed "$(result 'ENS-AD01: unexpected failure')"
check_report 'unexpected pass' xpass "$(result 'ENS-AD01: unexpected xpass')"
check_report 'expected failure outside the inventory' xfail \
  "$(result 'ENS-AD01: xfail outside the expected-failure inventory or with another expectation')"
check_report 'planned executable cell' planned \
  "$(result 'ENS-AD01: planned outside PL-01 and PL-04 (reason missing)')"
check_report 'blocked cell with another reason' blocked-other \
  "$(result 'ENS-AD01: blocked-infra with unaccepted reason other')"
check_report 'outcome that is not a string' not-a-string "$(result "ENS-AD01: unknown outcome ['pass']")"
check_report 'reserved cell with another outcome' reserved-outcome \
  "$(result 'ENS-PX05: reserved cell of PL-04 must be planned with reason fifo_order_superseded_by_address_priority, got pass (fifo_order_superseded_by_address_priority)')"
check_report 'planned cell with another reason' planned-reason \
  "$(result 'ENS-PX05: reserved cell of PL-04 must be planned with reason fifo_order_superseded_by_address_priority, got planned (other)')"
check_report 'blocked reserved cell with another reason' infra-reason \
  "$(result 'UARTENS-AD01: reserved cell of BI-02 must be blocked-infra with reason uart_direct_hardware_absent, got blocked-infra (other)')"
check_report 'executable cell without hardware setup' no-setup \
  "$(result 'ENS-AD01: executable cell without a hardware setup')"
check_report 'second hardware setup of one transport' second-setup \
  "$(result 'ENS-AD02: second hardware setup for transport ENS (ENS-AD01 already ran on another setup)')"

# A report check that dies does not block either.
failing_check_status=0
failing_check_output="$(
  python3() { return 1; }
  export -f python3
  TEST_CHANGED_FILES='transport/example.go' TRANSPORT_GATE_BASE_REF=synthetic-base \
    TRANSPORT_MATRIX_REPORT="${fixture_dir}/pass.json" bash "${repo_root}/scripts/transport_gate.sh" 2>&1
)" || failing_check_status=$?
if [[ "${failing_check_status}" -ne 0 ||
  "${failing_check_output}" != 'transport gate: the report check did not complete (recorded level).' ]]; then
  printf 'FAIL: report check that dies (exit %s): %s\n' "${failing_check_status}" "${failing_check_output}" >&2
  exit 1
fi
printf 'PASS: report check that dies is a recorded level\n'

check_gate 'owner override without reason is a recorded level' 'transport/example.go' 0 \
  'transport gate override requires TRANSPORT_GATE_OWNER_REASON.' '' OVERRIDE_TRANSPORT_GATE_BY_OWNER ''
check_gate 'owner override with reason' 'transport/example.go' 0 \
  'transport gate: owner override active (synthetic reason).' '' OVERRIDE_TRANSPORT_GATE_BY_OWNER 'synthetic reason'

# Genuine validation errors are not matrix outcomes: a failing git read still stops the gate.
git_read_failure() {
  case "$1" in
    rev-parse) return 0 ;;
    *) return 2 ;;
  esac
}
git_failure_status=0
git_failure_output="$(
  git() { git_read_failure "$@"; }
  export -f git_read_failure git
  TEST_CHANGED_FILES='' TRANSPORT_GATE_BASE_REF=synthetic-base TRANSPORT_MATRIX_REPORT='' \
    bash "${repo_root}/scripts/transport_gate.sh" 2>&1
)" || git_failure_status=$?
if [[ "${git_failure_status}" -ne 2 ]]; then
  printf 'FAIL: unrelated git read failure (exit %s, want 2): %s\n' "${git_failure_status}" "${git_failure_output}" >&2
  exit 1
fi
printf 'PASS: unrelated git read failure still fails\n'

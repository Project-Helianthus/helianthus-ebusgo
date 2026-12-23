#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$repo_root"

echo "==> terminology gate"
if git grep -nIwiE 'm[a]ster|s[l]ave' -- \
    ':!protocol/slave_encode.go' \
    ':!protocol/bus.go' \
    ':!protocol/protocol.go' \
    ':!protocol/initiator_address_test.go' \
    ':!protocol/address_class.go' \
    ':!protocol/address_class_test.go' \
    ':!protocol/validate_frame_addressing.go' \
    ':!protocol/validate_frame_addressing_test.go' \
    ':!emulation/' \
    ':!transport/ebusd_tcp.go' \
    ':!README.md'; then
  echo "Found legacy terminology."
  exit 1
fi

echo "==> public symbol gate"
./scripts/public_symbol_gate.sh

echo "==> gofmt"
unformatted="$(git ls-files '*.go' | xargs -n 50 gofmt -l || true)"
if [ -n "${unformatted}" ]; then
  echo "gofmt required for:"
  echo "${unformatted}"
  exit 1
fi

echo "==> go vet"
go vet ./...

echo "==> go build"
go build ./...

echo "==> go test (race)"
go test -race -count=1 ./...

if command -v golangci-lint >/dev/null 2>&1; then
  echo "==> golangci-lint"
  golangci-lint run ./...
else
  echo "==> golangci-lint not found; skipping"
fi

echo "==> transport gate"
bash ./scripts/transport_gate_test.sh
./scripts/transport_gate.sh

echo "==> python tests"
PYTHONDONTWRITEBYTECODE=1 python3 scripts/adaptermux_v2_smoke_test.py
PYTHONDONTWRITEBYTECODE=1 python3 scripts/adaptermux_v2_addon_commands_test.py

if command -v tinygo >/dev/null 2>&1; then
  echo "==> tinygo build (main packages)"
  toolchain="${TINYGO_GOTOOLCHAIN:-go1.25.0}"
  echo "Using GOTOOLCHAIN=${toolchain} for tinygo"
  mains="$(go list -f '{{if eq .Name "main"}}{{.ImportPath}}{{end}}' ./... | sed '/^$/d')"
  if [ -z "${mains}" ]; then
    echo "No main packages found; skipping TinyGo build."
    exit 0
  fi
  for pkg in ${mains}; do
    echo "tinygo build -target esp32-coreboard-v2 ${pkg}"
    GOTOOLCHAIN="${toolchain}" tinygo build -target esp32-coreboard-v2 "${pkg}"
  done
else
  echo "==> tinygo not found; skipping"
fi

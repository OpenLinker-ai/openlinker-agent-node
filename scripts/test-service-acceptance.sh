#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
if [[ "${CI:-}" != "true" || "${OPENLINKER_TEST_SERVICE_ACCEPTANCE:-}" != "install-real-user-service" ]]; then
  echo 'Service acceptance installs a real user service (LaunchAgent or systemd user unit) for the current user.' >&2
  echo 'It runs only on disposable CI runners: set CI=true and OPENLINKER_TEST_SERVICE_ACCEPTANCE=install-real-user-service.' >&2
  exit 1
fi
if [[ "$(id -u)" == 0 ]]; then
  echo 'Service acceptance must run as a non-root user.' >&2
  exit 1
fi
: "${OPENLINKER_TEST_NATIVE_CLAUDE_BIN:?Set OPENLINKER_TEST_NATIVE_CLAUDE_BIN to the pinned official Claude executable.}"
: "${RUNNER_TEMP:?Set RUNNER_TEMP to a directory for the installed binary and the acceptance record.}"
export OPENLINKER_TEST_SERVICE_EVIDENCE_DIR="${OPENLINKER_TEST_SERVICE_EVIDENCE_DIR:-$RUNNER_TEMP/service-acceptance-evidence}"
mkdir -p "$OPENLINKER_TEST_SERVICE_EVIDENCE_DIR"
chmod 700 "$OPENLINKER_TEST_SERVICE_EVIDENCE_DIR"
export GOWORK=off
service_test_log="$OPENLINKER_TEST_SERVICE_EVIDENCE_DIR/go-test.log"
go test -count=1 -v -timeout 30m -run '^(TestServiceNativeProviderThroughFakeManager|TestServiceAcceptance)$' ./cmd/openlinker-agent-node | tee "$service_test_log"
for name in TestServiceNativeProviderThroughFakeManager TestServiceAcceptance; do
  grep -q "^--- PASS: $name " "$service_test_log"
  if grep -q -- "--- SKIP: $name" "$service_test_log"; then
    echo "$name must not skip." >&2
    exit 1
  fi
done

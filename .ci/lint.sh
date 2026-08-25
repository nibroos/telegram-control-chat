#!/usr/bin/env sh
# Formatting and vet checks. Kept in the repository rather than the Jenkinsfile
# so the same command runs locally and in CI.
set -eu

echo "── gofmt ──────────────────────────────────────────────────────────────"
# gofmt -l lists files that are not formatted. It exits 0 either way, so the
# output has to be inspected rather than the exit code trusted.
unformatted=$(gofmt -l . | grep -v '^vendor/' || true)
if [ -n "$unformatted" ]; then
  echo "These files are not gofmt'd:"
  echo "$unformatted" | sed 's/^/  /'
  echo
  echo "Fix with: gofmt -w ."
  exit 1
fi
echo "  all files formatted"

echo "── go vet ─────────────────────────────────────────────────────────────"
go vet ./...
echo "  no findings"

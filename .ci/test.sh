#!/usr/bin/env sh
# Tests, with the two reports the pipeline consumes:
#
#   reports/junit/go-test.xml        → Jenkins test results
#   coverage/cobertura-coverage.xml  → new-code coverage gate (diff-cover)
#
# Note on -race: it is NOT used here. The race detector requires cgo, and the
# Jenkins agent is Alpine without a C toolchain, so `go test -race` fails with
# "-race requires cgo" before running a single test. Run it locally instead:
#   make race
set -eu

mkdir -p reports/junit coverage

# -covermode=atomic rather than the default `set`: it is the mode that stays
# correct for concurrent code, and much of this codebase is concurrent.
#
# go-junit-report consumes the verbose output and -set-exit-code makes a failing
# test fail this script, which a bare pipe would otherwise swallow.
go test -covermode=atomic -coverprofile=coverage/coverage.out -v ./... 2>&1 \
  | go-junit-report -set-exit-code -iocopy -out reports/junit/go-test.xml

# Cobertura is what diff-cover reads to compute coverage of the changed lines.
gocover-cobertura < coverage/coverage.out > coverage/cobertura-coverage.xml

echo "── coverage ───────────────────────────────────────────────────────────"
go tool cover -func=coverage/coverage.out | tail -1

#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
case "${1:-}" in
 A) ;;
 B) cp variants/002.sql cmd/notes/migrations/002.sql ;;
 failing-migration) cp variants/bad.sql cmd/notes/migrations/002.sql; cp variants/bad_migration_test.go.txt cmd/notes/main_test.go ;;
 failing-test) cp variants/failure.go.txt cmd/notes/failure_test.go ;;
 *) echo 'usage: variants/apply.sh A|B|failing-migration|failing-test' >&2; exit 1 ;;
esac

#!/bin/sh
# Coverage gate for the packages the CLI ships: pkg/... and cmd/....
#
# The denominator is every Go source file those packages consist of, so a test
# that merely skips a file cannot raise the ratio: this script compares the
# profile's file set with the tracked sources and fails when either a source is
# missing from the profile or the profile carries a file that is no longer a
# source (a deleted file would otherwise shrink the denominator silently).
#
# Usage: hack/coverage.sh [profile]
#   profile    where to write the Go coverage profile (default: cover.out)
#
# Exit codes: 0 the ratio is >= 80%, 1 a test failed (go test's code), 2 the
# ratio is below 80% or the source and profile sets disagree.

set -eu

cd "$(dirname "$0")/.."

profile=${1:-cover.out}
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

pkgs=$(go list ./pkg/... ./cmd/...)
coverpkg=$(printf '%s\n' "$pkgs" | paste -sd, -)

# A failing test is the build's failure, not the gate's; keep its code.
status=0
go test -p 1 -count=1 -covermode=set -coverprofile="$tmp/profile" -coverpkg="$coverpkg" $pkgs || status=$?
if [ "$status" -ne 0 ]; then
	exit "$status"
fi
cp "$tmp/profile" "$profile"

# Sources the profile must cover exactly: tracked pkg/ and cmd/ files, minus
# tests, and minus files that carry no statements (package documentation).
git ls-files 'pkg/**/*.go' 'cmd/**/*.go' \
	| grep -v -e '^pkg/install/doc.go$' -e '^pkg/maintenance/doc.go$' \
	| grep -v '_test\.go$' \
	| sort > "$tmp/sources"

# The native profile is one "path:line.col,line.col numStmt count" block per
# source line range; the same block key recurs when it is a function literal.
# Merge duplicate keys by their maximum count, then sum statements.
awk -F'[ :,]' '
	NF == 5 {
		key = $1 ":" $2 "," $3
		counts[key] = (counts[key] > $5 + 0) ? counts[key] : $5 + 0
		stmts[key] = $4 + 0
	}
	END {
		for (key in stmts) {
			total += stmts[key]
			if (counts[key] > 0) covered += stmts[key]
		}
		printf "%d %d\n", covered, total
	}
' "$profile" > "$tmp/ratio"
read -r covered total < "$tmp/ratio"

tail -n +2 "$profile" | awk -F: -v module="$(go list -m)/" '{ path = $1; sub("^" module, "", path); print path }' | sort -u > "$tmp/profiled"
if ! diff -u "$tmp/sources" "$tmp/profiled" > "$tmp/setdiff"; then
	echo "coverage: profile files and tracked sources differ" >&2
	cat "$tmp/setdiff" >&2
	exit 2
fi

if [ "$total" -eq 0 ]; then
	echo "coverage: no statements in the denominator" >&2
	exit 2
fi

ratio=$((covered * 100 / total))
echo "coverage: $covered/$total statements = $ratio% (gate 80%)"
if [ "$((covered * 100))" -lt "$((total * 80))" ]; then
	exit 2
fi

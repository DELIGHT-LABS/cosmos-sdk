#!/usr/bin/env bash
set -euo pipefail
export LC_ALL=C

base=${1:?usage: compare-govulncheck.sh <base-checkout>}
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# Keep the database fixed across scans, even if a new advisory is published mid-run.
curl -fsSL --retry 3 https://vuln.go.dev/vulndb.zip -o "$tmp/db.zip"
unzip -q "$tmp/db.zip" -d "$tmp/db"

scan() (
	cd "$1"
	# Compare standard library findings using each revision's Go version.
	go_version=$(go mod edit -json | jq -er '.Go')
	export GOTOOLCHAIN="go$go_version"

	# JSON includes imported packages and required modules too. Only a trace
	# with a function represents a reachable vulnerability in a source scan.
	govulncheck -db "file://$tmp/db" -json ./... |
		jq -rs '
			if .[0].config.scan_level != "symbol" then error("invalid govulncheck output") else . end |
			.[].finding | select(.trace[0].function | length > 0) |
			[.osv, .trace[0].module] | @tsv
		' | sort -u
)

scan "$base" > "$tmp/base"
scan . > "$tmp/current"
comm -13 "$tmp/base" "$tmp/current" > "$tmp/new"
comm -12 "$tmp/base" "$tmp/current" > "$tmp/existing"
comm -23 "$tmp/base" "$tmp/current" > "$tmp/resolved"

{
	echo '## Reachable Go vulnerabilities (advisory ID / module)'
	for group in new existing resolved; do
		echo "### $group: $(awk 'END {print NR}' "$tmp/$group")"
		if [[ -s "$tmp/$group" ]]; then
			echo '```'
			cat "$tmp/$group"
			echo '```'
		fi
	done
} | tee -a "${GITHUB_STEP_SUMMARY:-/dev/null}"

if [[ -s "$tmp/new" ]]; then
	echo "New reachable Go vulnerabilities detected" >&2
	exit 1
fi

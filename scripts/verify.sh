#!/usr/bin/env bash
# SPDX-License-Identifier: MPL-2.0
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.


# Runs the Merge Queue Gate checks that work on a contributor's machine. Every
# step runs even after one fails; a failed step prints its name and its output.
# Keep this compatible with Bash 3.2 (macOS) and Git Bash (Windows).
# Usage: scripts/verify.sh [fast|full]. See docs/development.md.
set -uo pipefail

cd "$(dirname "$0")/.." || exit 2

mode="${1:-full}"
case "$mode" in
fast | full) ;;
*)
	echo "usage: scripts/verify.sh [fast|full]" >&2
	exit 2
	;;
esac

# Compare with VERIFY_BASE, or with main on whichever remote is the project
# repository, so a fork clone does not compare with its own stale main.
base_ref="${VERIFY_BASE:-}"
if [ -z "$base_ref" ]; then
	remote="$(git remote -v | awk 'tolower($2) ~ /[\/:]carbon-mine\/carbonpanel(\.git)?\/?$/ {print $1; exit}')"
	base_ref="${remote:-origin}/main"
fi
if ! base="$(git merge-base "$base_ref" HEAD)"; then
	echo "verify: cannot compare with '$base_ref'. Fetch it, or set VERIFY_BASE to the branch the PR targets." >&2
	exit 2
fi

tmp="$(mktemp -d)" || exit 2
trap 'rm -rf "$tmp"' EXIT
trap 'exit 130' INT TERM

# Run a pinned Go tool with the toolchain go.mod selects. The build is cached.
go_tool() {
	local toolchain
	toolchain="$(go env GOVERSION)" || return
	GOTOOLCHAIN="$toolchain+auto" go run "$@"
}

# gofmt's added and removed lines for the source on stdin. Line endings are
# normalised first, so a CRLF checkout is not reported as unformatted.
gofmt_changes() {
	tr -d '\r' >"$tmp/source" || return
	# On a difference, gofmt -d exits 1 in newer Go releases and 0 in older ones.
	"$gofmt" -d <"$tmp/source" >"$tmp/gofmt"
	[ "$?" -le 1 ] || return
	grep '^[-+]' "$tmp/gofmt" | sort
	return 0
}

# Part of main is not gofmt-clean, so report only what this branch adds.
# pkg/proto is generated and is excluded here as it is in .golangci.yml.
go_format() {
	local gofmt change old file status=0
	local -x LC_ALL=C # BSD tr rejects some source bytes in a UTF-8 locale
	gofmt="$(go env GOROOT)" || return
	gofmt="$gofmt/bin/gofmt"
	# NUL-separated: a status, then the path. A rename has the old path first.
	git diff --name-status -z --find-renames --diff-filter=d "$base" -- '*.go' ':!pkg/proto' >"$tmp/changes" || return
	git ls-files -z --others --exclude-standard -- '*.go' ':!pkg/proto' >"$tmp/untracked" || return
	while IFS= read -r -d '' file; do
		printf 'A\0%s\0' "$file"
	done <"$tmp/untracked" >>"$tmp/changes"
	while IFS= read -r -d '' change; do
		IFS= read -r -d '' file || return
		old="$file"
		case "$change" in R*) IFS= read -r -d '' file || return ;; esac
		if ! gofmt_changes <"$file" >"$tmp/now"; then
			echo "$file: gofmt could not read this file"
			status=1
			continue
		fi
		[ -s "$tmp/now" ] || continue
		: >"$tmp/before"
		if git cat-file -e "$base:$old" 2>/dev/null; then
			git show "$base:$old" | gofmt_changes >"$tmp/before" || return
		fi
		if [ -n "$(comm -13 "$tmp/before" "$tmp/now")" ]; then
			echo "$file: not formatted; run gofmt -w on it"
			status=1
		fi
	done <"$tmp/changes"
	return "$status"
}

go_lint() {
	local version
	version="$(sed -n 's/^ *version: \(v2\.[0-9.]*\).*/\1/p' .github/workflows/ci.yml | sort -u)"
	go_tool "github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$version" \
		run --timeout 15m --allow-parallel-runners --new-from-rev="$base" ./...
}

proto_lint() {
	local version
	version="$(sed -n 's/.*"buf": *"\([0-9.]*\)".*/\1/p' toolchain-versions.json)"
	go_tool "github.com/bufbuild/buf/cmd/buf@v$version" lint
}

frontend() {
	(cd web/carbon-panel && bun "$@")
}

steps=0
failed=""
step() {
	local name="$1"
	shift
	steps=$((steps + 1))
	if ! "$@" >"$tmp/log" 2>&1 </dev/null; then
		failed="$failed${failed:+, }$name"
		printf '\nFAILED: %s\n' "$name"
		cat "$tmp/log"
	fi
}

echo "verify ($mode): comparing with $base_ref; only failures are shown"
step "Go format" go_format
step "Go vet" go vet ./...
step "Go lint (changed lines)" go_lint
step "Knowledge lint" go run ./cmd/knowledge-lint -root .
step "Proto lint" proto_lint
step "Frontend install" frontend install --frozen-lockfile
step "Frontend check" frontend run check
step "Frontend lint" frontend run lint
if [ "$mode" = full ]; then
	step "Go test" go test ./...
	step "Frontend test" frontend run test
fi

if [ -n "$failed" ]; then
	printf '\nverify (%s): FAILED: %s\n' "$mode" "$failed"
	exit 1
fi
echo "verify ($mode): $steps steps passed"

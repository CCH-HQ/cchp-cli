#!/usr/bin/env bash
# Sync the committed CCHP control-plane export and refresh its derived files.
#
#   scripts/sync-spec.sh <path-to-CCHP-checkout>
#   scripts/sync-spec.sh <tag>            (clones CCH-HQ/claude-code-hub-plus at that tag)
#
# CCHP commits its `go run ./cmd/openapi-export` output at the path below.
set -euo pipefail

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
upstream="${1:?usage: sync-spec.sh <path-or-tag>}"
work="$repo_root/.local-e2e/sync-spec"
mkdir -p "$work"
export GOTMPDIR="$work"

if [ -d "$upstream" ]; then
  src="$(cd "$upstream" && pwd)"
else
  src="$work/claude-code-hub-plus-$upstream"
  if [ ! -d "$src" ]; then
    git clone --quiet --depth 1 --branch "$upstream" https://github.com/CCH-HQ/claude-code-hub-plus.git "$src"
  fi
fi

commit="$(git -C "$src" rev-parse HEAD)"
tag="$(git -C "$src" tag --points-at "$commit" --list '[0-9]*.[0-9]*.[0-9]*' --list 'v*' --sort=-v:refname | head -n 1)"

git -C "$src" show "$commit:api/openapi/generated/control-plane.yaml" > "$work/control-plane.yaml"
cp "$work/control-plane.yaml" "$repo_root/spec/upstream/control-plane.yaml"
cd "$repo_root"
go run ./cmd/cchp-gen -lock -tag "$tag" -commit "$commit"
go run ./cmd/cchp-gen
echo "Synced spec from ${tag:-untagged commit} ($commit). Review spec/cli-overlay.yaml and spec/operation-policy.yaml for new operations."

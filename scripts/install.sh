#!/usr/bin/env bash
set -euo pipefail

TARGET_DIR="${1:?Usage: $0 <target_go_repo_dir>}"
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SRC_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"

if [[ ! -d "$TARGET_DIR" ]]; then
  echo "[Install] Error: Target directory does not exist: $TARGET_DIR" >&2
  exit 1
fi

TARGET_DIR="$(cd "$TARGET_DIR" && pwd)"
echo "[Install] Transplanting 5-layer test scaffold to: $TARGET_DIR"

copy_if_missing() {
  local rel="$1"
  local src="$SRC_ROOT/$rel"
  local dst="$TARGET_DIR/$rel"
  mkdir -p "$(dirname "$dst")"
  if [[ ! -f "$dst" ]]; then
    cp "$src" "$dst"
    echo "[Install] Created $rel"
  else
    echo "[Install] Keep existing $rel"
  fi
}

# 1. Makefile (only if missing; root AGENTS.md is for looper dev only, not injected)
copy_if_missing "Makefile"

# 2. Five-layer test scaffold (copy missing files only)
copy_if_missing "test/docker-compose.test.yml"
copy_if_missing "test/integration/order_repo_test.go"
copy_if_missing "test/e2e/order_flow_test.go"
copy_if_missing "test/smoke/smoke_test.go"
copy_if_missing "test/diff/cases.json"
copy_if_missing "test/diff/main.go"
copy_if_missing "test/diff/main_test.go"

# 3. Wire .gitignore idempotently
GITIGNORE="$TARGET_DIR/.gitignore"
touch "$GITIGNORE"
for entry in ".loop/state/" "coverage.out"; do
  if ! grep -qxF "$entry" "$GITIGNORE"; then
    echo "$entry" >> "$GITIGNORE"
  fi
done

echo "[Install] Done! Next inside $TARGET_DIR:"
echo "  1. Run 'looper init' (to create .loop/config.yaml & .loop/SPEC.md)"
echo "  2. Run 'make test-gate' to verify"

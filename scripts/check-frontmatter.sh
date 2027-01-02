#!/usr/bin/env bash
set -euo pipefail

base=$(git rev-parse --verify --end-of-options "${FRONTMATTER_BASE-HEAD}^{commit}")

# Treat renames as additions at the destination. With no paths kennlint
# would check the entire tree, including unrelated legacy pages.
git diff --no-renames --name-only -z --diff-filter=AM "$base" -- ':(icase)*.md' | (
  files=()
  while IFS= read -r -d '' file; do
    files+=("$file")
  done
  [[ ${#files[@]} -gt 0 ]] || exit 0

  # These files ship as literal text in the CLI and MCP server.
  if ! go run go.kenn.io/kit/cmd/kennlint@v0.71.0 frontmatter -changed "$base" \
    -exclude cmd/roborev/quickstart_guide.md \
    -exclude internal/mcpserver/guidance.md \
    -exclude 'internal/skills/mcp/*.md' -- "${files[@]}"; then
    echo 'Add type, title, description and generated, and update generated.by and generated.at for meaningful edits.' >&2
    echo 'See https://github.com/kenn-io/kit/blob/main/docs/adopting-docs.md' >&2
    exit 1
  fi
)

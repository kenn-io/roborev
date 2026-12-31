#!/usr/bin/env bash
# Check that the generated API files match the daemon routes.
# Run it with `mise run api-check`, which provides oapi-codegen.
set -euo pipefail

command -v oapi-codegen >/dev/null || { echo "oapi-codegen not found. Run: mise run api-check" >&2; exit 1; }

tmp="$(mktemp -d)"
trap 'chmod -R u+w "$tmp"; rm -rf "$tmp"' EXIT
generated=pkg/client/generated
mkdir -p "$tmp/$generated"
cp "$generated"/{config.yaml,native_uuid_overlay.yaml,raw_json_overlay.yaml,raw_responses.tmpl} "$tmp/$generated/"
go run ./internal/daemon_client/openapi_generate -format yaml -o "$tmp/pkg/client/openapi.yaml"
(cd "$tmp/$generated" && oapi-codegen -config config.yaml ../openapi.yaml)
diff -u pkg/client/openapi.yaml "$tmp/pkg/client/openapi.yaml"
diff -ru --exclude=config.yaml --exclude=generate.go --exclude=native_uuid_overlay.yaml \
	--exclude=raw_json_overlay.yaml --exclude=raw_responses.tmpl \
	"$generated" "$tmp/$generated"
cd web && bun run generate:check

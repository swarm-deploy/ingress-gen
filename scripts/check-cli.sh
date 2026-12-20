#!/usr/bin/env bash
set -euo pipefail

binary=$1
root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
fixtures="$root/examples/routes"
scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"' EXIT
cd "$scratch"

"$binary" --version | grep -q '^ingress-gen '
"$binary" nginx export --help | grep -q '/control/nginx.sock'
"$binary" nginx generate --config "$fixtures/services.yaml" > default.conf
cmp "$fixtures/nginx.generated.conf" default.conf
"$binary" nginx generate --compose "$fixtures/compose.yaml" --output compose.conf
"$binary" nginx generate --stacks "$fixtures/stacks.yaml" --output stacks.conf
cmp default.conf compose.conf
cmp default.conf stacks.conf
"$binary" nginx generate --stacks "$fixtures/stacks.yaml" --template "$root/internal/nginx/nginx.conf.tmpl" > explicit.conf
cmp default.conf explicit.conf

cp "$fixtures/custom.conf.tmpl" 'custom template.conf'
for input in 'config services.yaml' 'compose compose.yaml' 'stacks stacks.yaml'; do
    read -r flag file <<< "$input"
    "$binary" nginx generate "--$flag" "$fixtures/$file" --template 'custom template.conf' > "$flag.custom.conf"
done
cmp config.custom.conf compose.custom.conf
cmp config.custom.conf stacks.custom.conf
grep -q 'client_max_body_size 25m;' config.custom.conf

expect_error() {
    local expected=$1
    shift
    if "$binary" nginx generate "$@" --output stacks.conf > stdout.log 2> stderr.log; then
        echo "Expected generate to fail" >&2
        exit 1
    fi
    grep -qF "$expected" stderr.log
    test ! -s stdout.log
    cmp default.conf stacks.conf
}
expect_error 'exactly one'
expect_error 'exactly one' --config "$fixtures/services.yaml" --compose "$fixtures/compose.yaml"
printf '{{.Typo}}' > wrong.tmpl
expect_error 'execute template' --config "$fixtures/services.yaml" --template wrong.tmpl
printf '{{' > wrong.tmpl
expect_error 'parse template' --config "$fixtures/services.yaml" --template wrong.tmpl
: > wrong.tmpl
expect_error 'empty template' --config "$fixtures/services.yaml" --template wrong.tmpl
printf '{{if false}}a{{end}}' > wrong.tmpl
expect_error 'empty output' --config "$fixtures/services.yaml" --template wrong.tmpl
expect_error 'read template' --config "$fixtures/services.yaml" --template missing.tmpl

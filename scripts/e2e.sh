#!/usr/bin/env bash
set -euo pipefail

image=$1
nginx=$2
go=$3
test "$(docker info --format '{{.Swarm.LocalNodeState}}')" = active
docker version --format 'Docker Engine {{.Server.Version}} (API {{.Server.APIVersion}})'
if [[ ${INGRESS_E2E_PREBUILT:-} != 1 ]]; then
    docker build -t "$image" .
fi
docker image inspect "$nginx" >/dev/null 2>&1 || docker pull "$nginx"
nginx_version=$(docker run --rm --entrypoint nginx "$nginx" -V 2>&1)
grep -Fq -- '--with-control-api' <<< "$nginx_version"
sed -n '1p' <<< "$nginx_version"

# Use stdin rather than a host bind so a separate Docker Engine can run this check.
docker run -i --rm --network none "$image" nginx generate --config /dev/stdin \
    < examples/routes/services.yaml | cmp - examples/routes/nginx.generated.conf

scratch=$(mktemp -d)
backend="ingress-gen-test-backend:$(basename "$scratch" | tr '[:upper:]' '[:lower:]')"
cleanup() {
    docker image rm "$backend" >/dev/null 2>&1 || true
    rm -rf -- "$scratch"
}
trap cleanup EXIT
CGO_ENABLED=0 "$go" build -o "$scratch/backend" ./e2e/backend
printf 'FROM scratch\nCOPY backend /backend\nENTRYPOINT ["/backend"]\n' > "$scratch/Dockerfile"
docker build -t "$backend" "$scratch"
export INGRESS_E2E_IMAGE="$image" INGRESS_E2E_NGINX="$nginx" INGRESS_E2E_BACKEND="$backend"
"$go" test -tags swarm_e2e -count=1 -v -timeout=8m ./e2e

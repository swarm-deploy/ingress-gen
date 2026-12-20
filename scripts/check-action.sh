#!/usr/bin/env bash
set -euo pipefail

root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"' EXIT
export GITHUB_ACTION_PATH="$root" GITHUB_WORKSPACE="$scratch/consumer" RUNNER_TEMP="$scratch"
export GITHUB_REPOSITORY=example/consumer GITHUB_HEAD_REF='' GITHUB_REF=refs/heads/main
export INPUT_CONFIG=services.yaml INPUT_COMPOSE='' INPUT_STACKS='' INPUT_TEMPLATE=''
export INPUT_OUTPUT='nginx [1].conf' INPUT_MODE=auto-commit INPUT_VALIDATE=''

git init -q --bare "$scratch/origin"
git init -q -b main "$GITHUB_WORKSPACE"
cd "$GITHUB_WORKSPACE"
git remote add origin "$scratch/origin"
cp "$root/examples/routes/services.yaml" .
git add services.yaml
git -c user.name=test -c user.email=test@example.org commit -qm initial
export GITHUB_SHA
GITHUB_SHA=$(git rev-parse HEAD)
git push -q origin main
touch 'nginx 1.conf'
git add 'nginx 1.conf'

action() { bash "$root/scripts/action.sh"; }
expect_failure() {
    if action; then
        echo 'Expected action to fail.' >&2
        exit 1
    fi
    test "$(git rev-parse HEAD)" = "$GITHUB_SHA"
    test "$(git rev-parse origin/main)" = "$GITHUB_SHA"
}

INPUT_MODE=invalid expect_failure
INPUT_MODE=check expect_failure
test ! -e "$INPUT_OUTPUT"
INPUT_MODE=generate action
cmp -- "$INPUT_OUTPUT" "$root/examples/routes/nginx.generated.conf"
test "$(git rev-parse HEAD)" = "$GITHUB_SHA"
test "$(git diff --cached --name-only)" = 'nginx 1.conf'
printf 'exit 1\n' > reject.sh
INPUT_VALIDATE=reject.sh expect_failure
test -s "$INPUT_OUTPUT"
printf 'cmp -- "$1" "$GITHUB_ACTION_PATH/examples/routes/nginx.generated.conf"\n' > validate.sh
export INPUT_VALIDATE=validate.sh
action
test "$(git diff --name-only HEAD^ HEAD)" = "$INPUT_OUTPUT"
test "$(git diff --cached --name-only)" = 'nginx 1.conf'
git show "origin/main:$INPUT_OUTPUT" | cmp - "$INPUT_OUTPUT"

GITHUB_SHA=$(git rev-parse HEAD)
action
test "$(git rev-parse HEAD)" = "$GITHUB_SHA"
INPUT_MODE=check action
INPUT_MODE=check INPUT_VALIDATE=reject.sh expect_failure

git switch -q --detach
export GITHUB_HEAD_REF=feature/routes PR_HEAD_REPO="$GITHUB_REPOSITORY" PR_HEAD_SHA="$GITHUB_SHA"
export GITHUB_REF=refs/pull/1/merge INPUT_TEMPLATE="$root/examples/routes/custom.conf.tmpl" INPUT_VALIDATE=''
PR_HEAD_REPO=fork/consumer expect_failure
PR_HEAD_SHA=wrong expect_failure
action
test "$(git rev-parse origin/feature/routes)" = "$(git rev-parse HEAD)"
test "$(git rev-parse origin/main)" = "$GITHUB_SHA"

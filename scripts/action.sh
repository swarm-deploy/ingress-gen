#!/usr/bin/env bash
set -euo pipefail

args=(nginx generate)
sources=0
for flag in config compose stacks; do
    key="INPUT_${flag^^}"
    if [[ -n ${!key} ]]; then
        args+=("--$flag=${!key}")
        sources=$((sources + 1))
    fi
done
if [[ $sources != 1 ]]; then
    echo 'Specify exactly one of config, compose or stacks.' >&2
    exit 1
fi
if [[ -n $INPUT_TEMPLATE ]]; then
    args+=("--template=$INPUT_TEMPLATE")
fi
case "$INPUT_MODE" in
    generate|check|auto-commit) ;;
    *)
        echo 'mode must be generate, check or auto-commit.' >&2
        exit 1
        ;;
esac
if [[ -z $INPUT_OUTPUT ]]; then
    echo 'output must be a nonempty path.' >&2
    exit 1
fi
cd -- "$GITHUB_WORKSPACE"
target=$(realpath -m -- "$INPUT_OUTPUT")
if [[ $target != "$GITHUB_WORKSPACE/"* ]]; then
    echo 'output must resolve inside GITHUB_WORKSPACE.' >&2
    exit 1
fi

if [[ $INPUT_MODE == auto-commit ]]; then
    ref=$GITHUB_REF
    sha=$GITHUB_SHA
    if [[ -n ${GITHUB_HEAD_REF:-} ]]; then
        if [[ $PR_HEAD_REPO != "$GITHUB_REPOSITORY" ]]; then
            echo 'auto-commit does not support fork pull requests.' >&2
            exit 1
        fi
        ref="refs/heads/$GITHUB_HEAD_REF"
        sha=$PR_HEAD_SHA
    fi
    if [[ $ref != refs/heads/* || $(git rev-parse HEAD) != "$sha" ]]; then
        echo 'auto-commit requires checkout of the triggering branch or pull request head SHA.' >&2
        exit 1
    fi
fi

scratch=$(mktemp -d "$RUNNER_TEMP/ingress-gen.XXXXXXXX")
trap 'rm -rf -- "$scratch"' EXIT
(
    cd -- "$GITHUB_ACTION_PATH"
    go build -mod=readonly -o "$scratch/ingress-gen" ./cmd/ingress-gen
)

if [[ $INPUT_MODE != check ]]; then
    "$scratch/ingress-gen" "${args[@]}" "--output=$INPUT_OUTPUT"
else
    "$scratch/ingress-gen" "${args[@]}" "--output=$scratch/expected.conf"
    if ! cmp -s -- "$scratch/expected.conf" "$INPUT_OUTPUT"; then
        printf 'Missing or out-of-date nginx configuration %q. Regenerate it with:\n' "$INPUT_OUTPUT" >&2
        printf '  ingress-gen' >&2
        printf ' %q' "${args[@]}" "--output=$INPUT_OUTPUT" >&2
        printf '\n' >&2
        exit 1
    fi
fi
if [[ -n $INPUT_VALIDATE ]]; then
    bash -- "$INPUT_VALIDATE" "$INPUT_OUTPUT"
fi
if [[ $INPUT_MODE != auto-commit ]]; then
    exit 0
fi

export GIT_LITERAL_PATHSPECS=1
git add -- "$INPUT_OUTPUT"
if git diff --cached --quiet -- "$INPUT_OUTPUT"; then
    exit 0
fi
git -c user.name='github-actions[bot]' \
    -c user.email='41898282+github-actions[bot]@users.noreply.github.com' \
    commit --only -m 'chore: regenerate nginx routes' -- "$INPUT_OUTPUT"
git push origin "HEAD:$ref"

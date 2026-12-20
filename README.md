# ingress-gen

**GitOps-friendly nginx ingress for Docker Swarm.**

`ingress-gen` turns routes declared in Compose labels or YAML into a deterministic nginx configuration. It is built for teams that keep their Swarm desired state in Git and want to run the official nginx image without giving a long-running proxy or controller access to the Docker API.

## Why ingress-gen

- **Routes stay with the service.** Declare hostnames, paths, rewrites and redirects in `deploy.labels`, or use a small standalone YAML file.
- **Every routing change is reviewable.** Generate the nginx configuration locally or in CI, validate it, and see the exact diff before deployment.
- **No runtime service discovery.** nginx and the one-shot export job do not need the Docker socket or access to a Swarm manager.
- **nginx stays independent.** Use the official nginx image and update it as soon as a security or feature release is available.
- **Certificate rotation does not rebuild the proxy.** Update the export job's Docker Secret reference; the nginx service and generated route configuration stay unchanged.

## How it works

1. Services declare routes through `http.*` labels in their Compose files. A standalone route file is also supported.
2. `ingress-gen` reads those files and renders an nginx configuration locally or in CI.
3. Your deployment publishes the generated file as a Docker Config.
4. On Swarm, a one-shot export job stages that config and the current TLS certificates in a volume shared with nginx, asks nginx to reload through its Control API Unix socket, and exits.

The result is a conventional nginx deployment whose desired routing state is visible in Git. There is no background watcher reconciling Docker events.

`ingress-gen` currently targets a single nginx replica pinned to the same node as the export job and its local runtime volume. If you need automatic discovery of services created outside GitOps or active ingress replicas spread across nodes, a runtime controller such as Traefik is a better fit.

## Quick start

Add routes next to a service in Compose:

```yaml
services:
  api:
    image: example/api:1.0
    deploy:
      labels:
        http.port: "8080"
        http.routes.api.url: "https://example.org/api"
        http.routes.api.rewrite: "/"
```

Generate the nginx fragment in GitHub Actions:

```yaml
- uses: actions/checkout@v6
- uses: swarm-deploy/ingress-gen@v0.1.1
  with:
    compose: docker-compose.yaml
    output: infra/nginx.generated.conf
```

Commit the generated file with the rest of your infrastructure. Once it is tracked, switch the action to `mode: check` to make pull requests fail when the file is stale.

From a source checkout, the equivalent commands are:

```sh
make build
bin/ingress-gen nginx generate --compose docker-compose.yaml \
  --output infra/nginx.generated.conf
```

You can also generate from a standalone route document or from a stack index:

```sh
bin/ingress-gen nginx generate --config examples/routes/services.yaml
bin/ingress-gen nginx generate --stacks examples/routes/stacks.yaml \
  --output examples/routes/nginx.generated.conf
```

All three inputs produce the same route model. See the [route contract](docs/nginx.md#input-model) for paths, exact matches, rewrites, redirects, wildcard hosts and certificate aliases.

## Comparison with nginx-proxy and Traefik

| | ingress-gen + nginx | [nginx-proxy](https://github.com/nginx-proxy/nginx-proxy) (bundled image) | [Traefik](https://doc.traefik.io/traefik/reference/install-configuration/providers/swarm/) (Swarm provider) |
| --- | --- | --- | --- |
| Route source | YAML or `deploy.labels` in Compose files | Container environment variables such as `VIRTUAL_HOST` | Labels on deployed Swarm services |
| How routes change | Generate, review and deploy the nginx config | `docker-gen` reloads nginx on container starts and stops | Traefik polls Swarm for changes |
| Docker API access for discovery | None | `docker-gen` reads the Docker Engine API | Traefik queries a Swarm manager |
| Long-running processes | nginx | nginx and `docker-gen` | Traefik |
| Proxy security updates | Update the official nginx image | Update or rebuild the bundled image | Update the Traefik image |

nginx-proxy also supports [separate containers](https://github.com/nginx-proxy/nginx-proxy/blob/main/docs/README.md#separate-containers), which lets nginx be updated independently. Only `docker-gen` needs Docker API access in that setup.

## Run on Docker Swarm

The [complete example stack](examples/swarm/stack.yaml) includes the official nginx image, an export job, a demo backend, and a private Control API volume. Its [bootstrap config](examples/swarm/nginx.conf) allows nginx to start with an empty runtime volume and includes the active revision when one is present.

Neither nginx nor the export job has access to the Docker socket. When nginx releases a security fix, update `services.nginx.image` and redeploy; there is no custom proxy image to rebuild and no `ingress-gen` release to wait for.

Use Docker Engine 28.4 or newer and a CLI that supports `replicated-job` in stack files. The example uses a locally built job image; set `INGRESS_JOB_IMAGE=swarmdeployorg/ingress-gen:v0.1.1` to use the published image.

```sh
docker build -t ingress-gen:local .
bin/ingress-gen nginx generate --config examples/swarm/services.yaml \
  --output /tmp/ingress-demo.conf
docker config create ingress-demo-routes-a /tmp/ingress-demo.conf

cert_dir=$(mktemp -d)
bash examples/swarm/cert.sh "$cert_dir" a 101
bash examples/swarm/cert.sh "$cert_dir" b 102
docker secret create ingress-demo-cert-a "$cert_dir/a.pem"
docker secret create ingress-demo-cert-b "$cert_dir/b.pem"

export INGRESS_NODE_ID=$(docker info --format '{{.Swarm.NodeID}}')
docker stack deploy --resolve-image never -c examples/swarm/stack.yaml ingress_demo
docker service ps ingress_demo_export
```

After the export task completes, the request returns the demo nginx welcome page. On a remote node, replace `127.0.0.1` with that node's address.

```sh
curl --cacert "$cert_dir/ca.pem" --resolve example.org:443:127.0.0.1 https://example.org/
openssl s_client -connect 127.0.0.1:443 -servername example.org \
  -verify_hostname example.org -verify_return_error -CAfile "$cert_dir/ca.pem" </dev/null |
  openssl x509 -noout -serial

docker service update --secret-rm ingress-demo-cert-a \
  --secret-add source=ingress-demo-cert-b,target=default.pem,mode=0400 \
  ingress_demo_export
docker service ps ingress_demo_export

openssl s_client -connect 127.0.0.1:443 -servername example.org \
  -verify_hostname example.org -verify_return_error -CAfile "$cert_dir/ca.pem" </dev/null |
  openssl x509 -noout -serial
```

The two probes report serial `65` and `66` in hexadecimal. Update only the Docker Config reference to apply new routes while retaining the current Secret reference. Set `INGRESS_SECRET_NAME` and `INGRESS_CONFIG_NAME` to the active external names before a later stack deploy.

On a node move, place nginx and the export job on the new node and start a fresh job iteration to populate its local volume. The [runtime documentation](docs/nginx.md#job-lifecycle) covers atomic activation, deadlines, rollback and recovery.

The export job runs either of these equivalent invocations:

```sh
ingress-gen nginx export
ingress-gen nginx export --config /input/nginx.generated.conf \
  --certs /run/secrets --output /runtime --socket /control/nginx.sock
```

Set `OTEL_EXPORTER_OTLP_ENDPOINT` to opt into tracing, and use `OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf` for an HTTP collector. The example injects Swarm identity through task template values. See [telemetry](docs/nginx.md#telemetry) for the recorded spans and supported OpenTelemetry settings.

## GitHub Action

The action can generate a file, check a tracked file without modifying it, or commit an updated file on a branch push.

Verify a tracked output:

```yaml
- uses: swarm-deploy/ingress-gen@v0.1.1
  with:
    stacks: stacks.yaml
    template: infra/nginx.conf.tmpl
    output: infra/nginx.generated.conf
    mode: check
```

Generate, validate and commit changes on a branch push:

```yaml
on:
  push:
    branches: [main]

jobs:
  nginx:
    runs-on: ubuntu-latest
    permissions:
      contents: write
    steps:
      - uses: actions/checkout@v6
      - uses: swarm-deploy/ingress-gen@v0.1.1
        with:
          stacks: stacks.yaml
          output: infra/nginx.generated.conf
          mode: auto-commit
          validate: scripts/validate-nginx.sh
```

The action commits only a changed `output` as `github-actions[bot]` and pushes to the triggering branch on `origin`. For same-repository pull requests, check out `${{ github.event.pull_request.head.sha }}` so the action can push to the PR branch. Use `mode: check` for forks.

The validation script receives the output path as its first argument and runs after generation or successful comparison. A nonzero exit stops the action before it stages the file.

| Input | Meaning |
| --- | --- |
| `config` | Standalone routes file |
| `compose` | Compose source |
| `stacks` | Stack index |
| `template` | Local template path; the embedded template is used by default |
| `output` | Output path within the consumer checkout; defaults to `nginx.generated.conf` |
| `mode` | `generate` writes the file, `check` compares exact bytes without writing, and `auto-commit` generates, commits and pushes changes |
| `validate` | Optional path to a Bash validation script |

Supply one source. Paths are relative to the consumer checkout; Compose paths in a stack index are relative to that index. Check mode reports a regeneration command if the output is missing or different.

If you used `check: 'true'` in an earlier workflow, replace it with `mode: check`.

## Custom nginx template

The binary embeds [the default template](internal/nginx/nginx.conf.tmpl). Add `--template examples/routes/custom.conf.tmpl` to replace it:

```sh
bin/ingress-gen nginx generate --stacks examples/routes/stacks.yaml \
  --template examples/routes/custom.conf.tmpl \
  --output nginx.generated.conf
```

The [template contract](docs/nginx.md#template-contract) documents the model available to Go `text/template` and nginx validation expectations.

## Development and release

Run `make check`, `go test -race ./...`, and `make e2e`. Run the latter against an explicitly initialized disposable Swarm with published ports reachable from the test process. It builds the job image from the checkout.

A version tag builds Linux amd64 and arm64 binaries, publishes `swarmdeployorg/ingress-gen:<tag>` to Docker Hub, and creates a draft GitHub Release for review.

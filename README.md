# ingress-gen

Generate an nginx HTTP configuration from service routes locally or in CI. On Docker Swarm, a one-shot export job writes the configuration and TLS certificates to a volume shared with one nginx replica. It reloads nginx through the Control API over a Unix socket and exits.

To rotate a certificate, update the job’s Docker Secret reference. The nginx service and generated configuration stay unchanged.

## Update nginx independently

The [Swarm example](examples/swarm/stack.yaml) runs the official nginx image. Neither nginx nor the export job needs access to the Docker socket.

When nginx releases a security fix, set `services.nginx.image` to the patched image in your stack file and redeploy. There’s no need to rebuild a custom proxy image or wait for an `ingress-gen` release.

## Comparison with nginx-proxy and Traefik

| | ingress-gen + nginx | [nginx-proxy](https://github.com/nginx-proxy/nginx-proxy) (bundled image) | [Traefik](https://doc.traefik.io/traefik/reference/install-configuration/providers/swarm/) (Swarm provider) |
| --- | --- | --- | --- |
| Route source | YAML or `deploy.labels` in Compose files | Container environment variables such as `VIRTUAL_HOST` | Labels on deployed Swarm services |
| How routes change | Generate, review and deploy the nginx config | `docker-gen` reloads nginx on container starts and stops | Traefik polls Swarm for changes |
| Docker API access for discovery | None | `docker-gen` reads the Docker Engine API | Traefik queries a Swarm manager |
| Long-running processes | nginx | nginx and `docker-gen` | Traefik |
| Proxy security updates | Update the official nginx image | Update or rebuild the bundled image | Update the Traefik image |

nginx-proxy also supports [separate containers](https://github.com/nginx-proxy/nginx-proxy/blob/main/docs/README.md#separate-containers) so you can update nginx independently. Only `docker-gen` needs Docker API access in that setup.

## Generate a configuration

```sh
make build
bin/ingress-gen nginx generate --config examples/routes/services.yaml
bin/ingress-gen nginx generate --compose examples/routes/compose.yaml
bin/ingress-gen nginx generate --stacks examples/routes/stacks.yaml \
  --output examples/routes/nginx.generated.conf
```

All three commands render the same fragment. Commit the result in your infrastructure repository and check it in CI with repeat generation and `git diff --exit-code -- nginx.generated.conf`. The binary embeds [the default template](internal/nginx/nginx.conf.tmpl). Add `--template examples/routes/custom.conf.tmpl` to replace it. The example changes the maximum request body size to 25 MiB.

## Run on a disposable one-node Swarm

The [complete stack](examples/swarm/stack.yaml) includes official nginx, an export job, a demo backend, and a private Control API volume. Its [bootstrap](examples/swarm/nginx.conf) allows nginx to start with an empty runtime volume and includes the active revision when one is present. Use Docker Engine 28.4 or newer and a CLI that supports `replicated-job` in stack files.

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

After the export task completes, the request returns the demo nginx welcome page. On a remote node, replace `127.0.0.1` with that node’s address.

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

The two probes report serial `65` and `66` in hexadecimal. Update only the Docker Config reference to apply new routes, retaining the current Secret reference. Set `INGRESS_SECRET_NAME` and `INGRESS_CONFIG_NAME` to the active external names before a later stack deploy. On a node move, place both services on the new node and start a fresh job iteration to populate its local volume.

The export job runs either of these equivalent invocations.

```sh
ingress-gen nginx export
ingress-gen nginx export --config /input/nginx.generated.conf \
  --certs /run/secrets --output /runtime --socket /control/nginx.sock
```

Set `OTEL_EXPORTER_OTLP_ENDPOINT` before deploying to opt into tracing, and use `OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf` for an HTTP collector. The manifest injects Swarm identity through task template values. The [runtime documentation](docs/nginx.md) covers deadlines, rollback, and recovery.

## GitHub Action

The default mode is `generate`. If you used `check: 'true'` in an earlier workflow, replace it with `mode: check` when upgrading.

After checking out your infrastructure files, generate or update an output file.

```yaml
- uses: swarm-deploy/ingress-gen@main
  with:
    compose: docker-compose.yaml
    output: infra/nginx.generated.conf
```

Verify a tracked output without modifying it.

```yaml
- uses: swarm-deploy/ingress-gen@main
  with:
    stacks: stacks.yaml
    template: infra/nginx.conf.tmpl
    output: infra/nginx.generated.conf
    mode: check
```

To commit changes on a branch push, give the job write access and keep the checkout credentials.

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
      - uses: swarm-deploy/ingress-gen@main
        with:
          stacks: stacks.yaml
          output: infra/nginx.generated.conf
          mode: auto-commit
```

The action commits only a changed `output` as `github-actions[bot]` and pushes to the triggering branch on `origin`. For same-repository pull requests, check out `${{ github.event.pull_request.head.sha }}` so the action can push to the PR branch. Use `mode: check` for forks.

To run a project-specific check such as `nginx -t`, set `validate: scripts/validate-nginx.sh`. The action runs `bash scripts/validate-nginx.sh <output>` from the checkout root after generation or successful comparison. A nonzero exit stops the action before it stages the file.

| Input | Meaning |
| --- | --- |
| `config` | Standalone routes file |
| `compose` | Compose source |
| `stacks` | Stack index |
| `template` | Local template path, with the embedded template used by default |
| `output` | Output path within the consumer checkout, default `nginx.generated.conf` |
| `mode` | `generate` writes the file (default), `check` compares exact bytes without writing, and `auto-commit` generates, commits and pushes changes |
| `validate` | Optional path to a Bash validation script |

Supply one source. Paths are relative to the consumer checkout. Stack Compose paths are relative to the stack index. Check mode reports a regeneration command if the output is missing or different.

## Development and release

Run `make check`, `go test -race ./...`, and `make e2e`. Run the latter against an explicitly initialized disposable Swarm with published ports reachable from the test process. It builds the job image from the checkout. The maintainer can tag the merged commit with `v0.1.0` to build Linux amd64 and arm64 binaries and publish the versioned OCI image. The tag workflow creates a draft GitHub Release for the maintainer to review and publish.

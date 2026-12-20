# nginx configuration and export

## Input model

Standalone documents map `services.<dns-name>` to `port` and `routes.<id>`. Compose reads only `deploy.labels`, in mapping or `key=value` sequence form. `http.port` is the backend port. Stack index entries contain `name` and `composeFile` and yield upstream names of the form `<stack>_<service>`. Use explicit values for routing fields. Service discovery reads the specified files only.

| Label suffix under `http.routes.<id>.` | Contract |
| --- | --- |
| `url` | Required HTTP(S) URL with a DNS hostname, optional leading wildcard, and optional path defaulting to `/` |
| `pathType` | `prefix` by default, or `exact` |
| `rewrite` | Optional absolute replacement path, preserving query and request body |
| `redirect` | Optional fixed HTTP(S) URL for a 302, including only the query explicitly provided |
| `certName` | HTTPS PEM basename without extension, default `default` |

Proxy services require a port in 1–65535. Redirect-only services can omit the port and must omit rewrite. A prefix such as `/tg/as/` matches `/tg/as` and descendants under `/tg/as/`. It leaves `/tg/aside` unmatched. With rewrite `/`, `POST /tg/as/foo?x=1` reaches the backend as `POST /foo?x=1`. With rewrite `/v2/` the backend gets `/v2/foo?x=1`. Exact routes distinguish a trailing slash. nginx serves the longest matching prefix, or an exact location when one matches. Route collisions are rejected during generation.

HTTPS reserves the hostname on HTTP for a 301 preserving the original URI and query. Each HTTPS hostname uses one certificate alias. Multiple hosts can share a certificate. Include all relevant SANs. In particular `*.example.org` does not match `grafana.internal.example.org`; include `*.internal.example.org` for that name. Unknown hosts receive 404 on HTTP and unknown SNI is rejected. Hosts without a root prefix also return 404 on unmatched paths.

## Template contract

The template is trusted nginx source used inside `http {}`. Copy the [embedded template](../internal/nginx/nginx.conf.tmpl) to start. The [custom example](../examples/routes/custom.conf.tmpl) keeps the HTTPS layout and sets a smaller body limit.

```sh
ingress-gen nginx generate --stacks examples/routes/stacks.yaml \
  --template examples/routes/custom.conf.tmpl --output nginx.generated.conf
```

| Scope | Fields |
| --- | --- |
| Model | `.Upstreams []Upstream` and `.Servers []Server` |
| Upstream | `.Name string` is the unique nginx upstream identifier. `.Address string` is the backend DNS name and port. |
| Server | `.Hostname string`, `.TLS bool`, `.Certificate string`, `.Fallback404 bool` and `.Locations []Location`. Certificate is empty on HTTP and uses `/runtime/current/<alias>.pem` on HTTPS. |
| Location | `.Path string`, `.Exact bool`, `.Upstream string`, `.Rewrite string` and `.Redirect string`. Redirects have no upstream. Omitted rewrite preserves the request URI. |

Upstreams sort by name, servers by hostname, and locations by path. Redirect locations are ready to render with `return 302 "{{.Redirect}}";`. A proxy renders `proxy_pass http://{{.Upstream}}{{.Rewrite}};`. The model uses generated nginx identifiers, literal paths, normalized hostnames, and validated destinations. Go `text/template` uses `missingkey=error`. Template syntax, execution errors and empty results fail generation before the output changes.

The default resolver is Docker’s `127.0.0.11`. Each backend uses a shared upstream zone and dynamic DNS resolution. Outside Docker, render a custom template with the DNS resolver reachable from nginx and DNS names available in that environment. Validate the fragment with `nginx -t` in the target environment with the bootstrap and certificates installed.

## Job lifecycle

The runtime volume contains a relative `current` symlink pointing to a private revision directory. Each revision has `nginx.generated.conf` and the current set of `<alias>.pem` files. Use the certificate directory only for TLS files ending in `.pem`. Other filenames are ignored. Each PEM holds a leaf, any intermediates, and its matching private key. The job checks each pair with Go TLS. The root nginx master and root job share access to the private control volume. The configuration and key files use mode 0600. The socket is available only through the dedicated volume.

All work after tracing setup has a 30-second budget. The job uses a volume lock and probes `GET /1/nginx` over the Unix socket. It stages the complete set and atomically renames the active symlink, then issues an empty `PATCH /1/control/config`. Each HTTP attempt has a four-second limit. A 200 confirms the revision. A 422 on the first attempt restores the previous confirmed link, or removes it to return to the empty bootstrap. A sanitized reason is logged when nginx supplies a recognizable diagnostic. nginx itself writes details to its error log.

A lost response triggers one retry on the same staged revision if the deadline permits. If the result remains uncertain, the job reports failure, restores the last confirmed disk link and retains the candidate until a later run can clean it up. nginx might still serve the candidate from memory. Stopping a process between the symlink rename and confirmation can also leave a complete but unconfirmed revision on disk. On the next export, the job restores the confirmed link under the volume lock before waiting for the Control API. If no revision was confirmed, it removes the link so nginx can start with the empty bootstrap. A successful export always issues a reload, even for an identical configuration, and converges on the requested revision. Retain the desired Docker Config and Secrets and start a new export iteration after a failure. A separate restart uses whatever revision the disk link names at that point.

A lock coordinates jobs on one local volume. It does not coordinate across nodes. Keep nginx and export pinned to the same explicit node ID and retain both volumes until migration is complete. For a deliberate move, start nginx and provision a new export job execution on the destination. A previously completed job does not populate new volumes by itself.

## Certificate rotation

The [complete Swarm example](../examples/swarm/stack.yaml) starts with the external Secret `ingress-demo-cert-a` mounted as `default.pem`. To test rotation after the initial deployment, create a replacement certificate and Secret:

```sh
bash examples/swarm/cert.sh "$cert_dir" b 102
docker secret create ingress-demo-cert-b "$cert_dir/b.pem"
```

Replace the Secret reference on the completed export service. The service update starts a new job iteration:

```sh
docker service update --secret-rm ingress-demo-cert-a \
  --secret-add source=ingress-demo-cert-b,target=default.pem,mode=0400 \
  ingress_demo_export
docker service ps ingress_demo_export
```

nginx keeps serving the previous confirmed revision until the new certificate and configuration validate and the reload succeeds. A failed reload follows the rollback behavior described above. Verify the certificate served by nginx:

```sh
openssl s_client -connect 127.0.0.1:443 -servername example.org \
  -verify_hostname example.org -verify_return_error -CAfile "$cert_dir/ca.pem" </dev/null |
  openssl x509 -noout -serial
```

The example reports serial `66` in hexadecimal. In production, use a unique external Docker Secret for each certificate version and set `INGRESS_SECRET_NAME` to the active name before a later stack deploy.

## Telemetry

The export job automatically records full traces when `OTEL_EXPORTER_OTLP_ENDPOINT` or `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` is set and `OTEL_SDK_DISABLED` is false or unset. The default OTLP transport is gRPC. `OTEL_EXPORTER_OTLP_PROTOCOL` and `OTEL_EXPORTER_OTLP_TRACES_PROTOCOL` accept `grpc` or `http/protobuf`, with trace-specific settings taking precedence. Standard OpenTelemetry endpoint, header and TLS settings are read by the SDK. Configure HTTPS and credentials for the collector as needed.

The root `ingress.export` span includes child spans for input, certificate validation, Control API readiness, staging, activation, each reload attempt, and rollback. Logs correlate with trace and span IDs when enabled. The resource uses service name `ingress-gen` by default and supports `OTEL_SERVICE_NAME`, `OTEL_RESOURCE_ATTRIBUTES`, and the Swarm Downward environment variables in the example. The exporter flushes after spans end, with a three-second cleanup budget. Collector failures are reported independently of the job’s exit status.

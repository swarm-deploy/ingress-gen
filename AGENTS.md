# ingress-gen

- Run `make check`, `go test -race ./...`, and `make build`. Run `make e2e` with an isolated, disposable Docker Engine.
- Keep the reusable route model in `pkg/httproutes`. Keep source I/O, nginx rendering, volume publication and Control API I/O separate. The job has no Docker client.
- Follow Go formatting and use constructors for components with dependencies. Document exported APIs and struct fields. Prefer table-driven tests with real temporary files and Unix listeners.
- Use contextual slog and centralized OpenTelemetry attributes. Keep configs, PEM and credentials out of diagnostics.
- Use Conventional Commits. PRs include User-facing changes and Events.

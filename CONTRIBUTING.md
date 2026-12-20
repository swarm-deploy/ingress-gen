# Contributing

## Development

Run the local checks and build:

```sh
make check
go test -race ./...
make build
```

Run `make e2e` against an explicitly initialized disposable Docker Swarm with published ports reachable from the test process. The target builds the export job image from the checkout.

Use Conventional Commits. Pull requests should describe user-facing changes and any emitted events.

## Release

A version tag builds Linux amd64 and arm64 binaries, publishes `swarmdeployorg/ingress-gen:<tag>` to Docker Hub, and creates a draft GitHub Release for a maintainer to review and publish.

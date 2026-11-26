#!/bin/sh

# The repository root is mounted, not just this module, because the replace
# directive points at the parent module.
timeout 280 docker run --rm \
  -v caddy-sf-mod:/mod \
  -v "$PWD":/src \
  -w /src/gql \
  -e GOMODCACHE=/mod \
  -e GOCACHE=/mod/gocache \
  -e CGO_ENABLED=0 caddy:2.11.9-builder-alpine \
  sh -c 'gofmt -l . && go vet   ./... && go test -timeout=120s ./...'

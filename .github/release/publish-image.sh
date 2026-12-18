#!/usr/bin/env bash
# Builds, tests and pushes the image. semantic-release calls this before it tags,
# so a failure leaves no release behind and the workflow can simply be re-run.
set -euo pipefail
version=$1
image=${IMAGE,,}
docker buildx build . --push --sbom=true --provenance=mode=max \
  --platform linux/amd64,linux/arm64 \
  --build-arg "VERSION=$version" \
  --tag "$image:$version" --tag "$image:latest" \
  --label "org.opencontainers.image.source=$GITHUB_SERVER_URL/$GITHUB_REPOSITORY" \
  --label "org.opencontainers.image.revision=$GITHUB_SHA" \
  --label "org.opencontainers.image.version=$version" \
  --label "org.opencontainers.image.licenses=MIT"

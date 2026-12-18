# The tests run inside the build, so an image only exists if they pass. Building
# happens on the native platform and cross-compiles, which needs no emulation.
FROM --platform=$BUILDPLATFORM golang:1.27.5@sha256:69a66737734b5ce5a8fd0d5f4a6f2cfa052d4c5771d9617947b0603680551deb AS build
ENV GOTOOLCHAIN=local GOFLAGS=-trimpath
WORKDIR /src
COPY . .
RUN test -z "$(gofmt -l .)" && go vet ./... && go test -race ./...
ARG VERSION=dev TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -ldflags "-s -w -X main.version=${VERSION}" -o /etsy-to-bambuddy . && mkdir /state

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /etsy-to-bambuddy /etsy-to-bambuddy
# Gives a new Docker volume the right owner.
COPY --from=build --chown=65532:65532 /state /state
USER 65532:65532
ENTRYPOINT ["/etsy-to-bambuddy"]

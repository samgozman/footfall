# syntax=docker/dockerfile:1.28.0@sha256:bb22d9815c728170f72750f4e5b0d672e06176142e1d602c7e66c050100b7e5b

# The build stage runs on the builder's own platform and cross-compiles, so multi-arch images need no emulation.
FROM --platform=$BUILDPLATFORM golang:1.27.3-bookworm@sha256:d9b6a1beb9474adc2a1ce842573639b44b2a0dd49b6669f51d3821baf9ec37c9 AS build
ARG GOPROXY="https://proxy.golang.org,direct"
ARG TARGETOS TARGETARCH
ARG VERSION=dev
ENV GOPROXY=${GOPROXY} CGO_ENABLED=0
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/footfall-server ./cmd/footfall-server \
 && mkdir -p /out/tmp && chmod 1777 /out/tmp

FROM scratch
LABEL org.opencontainers.image.source="https://github.com/samgozman/footfall" \
      org.opencontainers.image.description="Self-hosted, privacy-first telemetry server for native apps" \
      org.opencontainers.image.licenses="MIT"
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /usr/share/zoneinfo /usr/share/zoneinfo
COPY --from=build /out/tmp /tmp
COPY --from=build /out/footfall-server /footfall-server
# Set by CI to footfall@<commit sha>; .git isn't in the build context, so the SDK can't find it.
ARG SENTRY_RELEASE=""
ENV SENTRY_RELEASE=${SENTRY_RELEASE}
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/footfall-server"]
CMD ["serve"]

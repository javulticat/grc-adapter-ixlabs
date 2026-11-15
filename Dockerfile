FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine@sha256:0a5f7fe796599ff487605987432e7619ae45beeb2fba4c2ce0b907879932aebf AS build
WORKDIR /src
ENV GOWORK=off
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
ARG TARGETOS
ARG TARGETARCH
RUN revision="$(go run ./cmd/buildrevision)" && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w -X github.com/javulticat/grc-adapter-ixlabs/internal/ixlabs.buildRevision=${revision}" -o /out/grc-adapter-ixlabs ./cmd/grc-adapter-ixlabs

FROM ghcr.io/javulticat/gitlab-runner-controller:v0.1.1@sha256:2ef69c0011444b753f7e73b532d9614a5b2b151e6c5424b15d33560ae9b9db1a
LABEL org.opencontainers.image.title="GitLab Runner Controller with iximiuz Labs adapter" \
      org.opencontainers.image.source="https://github.com/javulticat/grc-adapter-ixlabs" \
      org.opencontainers.image.url="https://github.com/javulticat/grc-adapter-ixlabs" \
      org.opencontainers.image.description="GitLab Runner Controller bundled with the iximiuz Labs hosting adapter" \
      org.opencontainers.image.version="v0.1.2" \
      org.opencontainers.image.revision="" \
      org.opencontainers.image.created="" \
      org.opencontainers.image.licenses="AGPL-3.0-only"
COPY --from=build --chmod=0555 /out/grc-adapter-ixlabs /opt/adapters/grc-adapter-ixlabs
COPY controller.example.json /etc/gitlab-runner-controller/controller.json
COPY LICENSE /licenses/grc-adapter-ixlabs/LICENSE
ENV IXLABS_ADAPTER_COMMAND='["/opt/adapters/grc-adapter-ixlabs"]'
USER 65532:65532

FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS build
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

FROM ghcr.io/javulticat/gitlab-runner-controller:v0.2.0@sha256:f7f9379a968792652a46f34232c812e214da8d90ab1d3ae7781376039c534213
LABEL org.opencontainers.image.title="GitLab Runner Controller with iximiuz Labs adapter" \
      org.opencontainers.image.source="https://github.com/javulticat/grc-adapter-ixlabs" \
      org.opencontainers.image.url="https://github.com/javulticat/grc-adapter-ixlabs" \
      org.opencontainers.image.description="GitLab Runner Controller bundled with the iximiuz Labs hosting adapter" \
      org.opencontainers.image.version="v0.1.3" \
      org.opencontainers.image.revision="" \
      org.opencontainers.image.created="" \
      org.opencontainers.image.licenses="AGPL-3.0-only"
COPY --from=build --chmod=0555 /out/grc-adapter-ixlabs /opt/adapters/grc-adapter-ixlabs
COPY controller.example.json /etc/gitlab-runner-controller/controller.json
COPY LICENSE /licenses/grc-adapter-ixlabs/LICENSE
ENV IXLABS_ADAPTER_COMMAND='["/opt/adapters/grc-adapter-ixlabs"]'
USER 65532:65532

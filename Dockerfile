FROM --platform=$BUILDPLATFORM golang:1.27-bookworm@sha256:4fa7c968ba93f1635670522dbb01a2c78150443e1385746924566079f36570ea AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY internal ./internal
ARG TARGETOS TARGETARCH
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/silo-cosi ./cmd/silo-cosi

FROM scratch
LABEL org.opencontainers.image.title="SILO COSI" \
      org.opencontainers.image.description="COSI bucket and access provisioning for PGSTY SILO and MinIO"
COPY --from=build --chmod=0555 /out/silo-cosi /silo-cosi
# Public CA trust works outside clusters that inject their own trust bundle, too.
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
USER 65532:65532
EXPOSE 8081
ENTRYPOINT ["/silo-cosi"]

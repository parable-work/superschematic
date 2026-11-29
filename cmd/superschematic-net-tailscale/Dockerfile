# syntax=docker/dockerfile:1
ARG GO_VERSION=1.27.3
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-bookworm AS build
ARG TARGETOS=linux
ARG TARGETARCH
ARG VERSION=0.0.0
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -buildvcs=false \
    -ldflags="-s -w -X main.version=${VERSION}" \
    -o /out/superschematic-net-tailscale .

FROM gcr.io/distroless/static-debian13:nonroot
ARG VERSION=0.0.0
LABEL org.opencontainers.image.title="superschematic-net-tailscale" \
      org.opencontainers.image.description="Zero-VM tsnet sidecar and in-container wrapper for SuperSchematic private networks" \
      org.opencontainers.image.source="https://github.com/parable-work/superschematic" \
      org.opencontainers.image.version="${VERSION}"
COPY --from=build /out/superschematic-net-tailscale /superschematic-net-tailscale
USER 65532:65532
ENTRYPOINT ["/superschematic-net-tailscale"]

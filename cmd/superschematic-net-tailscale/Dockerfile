# syntax=docker/dockerfile:1
FROM golang:1.27.3-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -buildvcs=false -ldflags="-s -w" -o /out/superschematic-net-tailscale .

FROM gcr.io/distroless/static-debian13:nonroot
COPY --from=build /out/superschematic-net-tailscale /superschematic-net-tailscale
USER 65532:65532
ENTRYPOINT ["/superschematic-net-tailscale"]

# syntax=docker/dockerfile:1
# Build from the repository root:
#   docker buildx build --platform linux/amd64,linux/arm64 --build-arg VERSION=1.2.3 \
#     -f deploy/docker/Dockerfile .

FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build

ARG TARGETOS
ARG TARGETARCH
ARG TARGETVARIANT
ARG VERSION=dev

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
# GOARM only matters for linux/arm (variant v7 gives GOARM=7); other arches leave it unset.
RUN if [ "${TARGETARCH}" = "arm" ]; then export GOARM="${TARGETVARIANT#v}"; fi \
    && CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
    go build -trimpath \
    -ldflags "-s -w -X github.com/watchools/worker/internal/version.Version=${VERSION}" \
    -o /out/watchools-worker ./cmd/watchools-worker

# cloudflared runs the worker's tunnel. The image's binary is a static
# CGO_ENABLED=0 build, so it runs on alpine. Bump the tag deliberately.
FROM cloudflare/cloudflared:2026.11.2 AS cloudflared

FROM alpine:3

RUN apk add --no-cache ffmpeg ca-certificates tzdata \
    && adduser -D -u 10001 watchools \
    && mkdir -p /var/lib/watchools-worker \
    && chown watchools:watchools /var/lib/watchools-worker

COPY --from=build /out/watchools-worker /usr/local/bin/watchools-worker
COPY --from=cloudflared /usr/local/bin/cloudflared /usr/local/bin/cloudflared

USER watchools
# The media mount point; WATCHOOLS_CLOUD stays unset so the binary's production default applies.
ENV WATCHOOLS_WORKER_ROOTS=/media
VOLUME /var/lib/watchools-worker
EXPOSE 8737

ENTRYPOINT ["/usr/local/bin/watchools-worker", "run", "--state", "/var/lib/watchools-worker"]

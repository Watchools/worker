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
# CGO_ENABLED=0 build, so it runs on debian. Bump the tag deliberately.
FROM cloudflare/cloudflared:2026.11.2 AS cloudflared

# Debian, not alpine: its ffmpeg is built against libva and the VA-API drivers
# below are glibc only, which is what makes h264_vaapi and h264_qsv usable.
FROM debian:trixie-slim

ARG TARGETARCH

# mesa-va-drivers covers AMD and older Intel GPUs. The iHD QuickSync driver is
# x86 only, so the arm64 image leaves it out; on amd64 it is the non-free
# build, since the free one lacks the encoders QSV and full VA-API encodes
# need, so the amd64 image enables Debian's non-free component.
RUN packages="ffmpeg mesa-va-drivers ca-certificates tzdata" \
    && if [ "${TARGETARCH}" = "amd64" ]; then \
        sed -i 's/^Components: main$/Components: main non-free/' /etc/apt/sources.list.d/debian.sources \
        && packages="${packages} intel-media-va-driver-non-free"; \
    fi \
    && apt-get update \
    && apt-get install -y --no-install-recommends ${packages} \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --uid 10001 --create-home watchools \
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

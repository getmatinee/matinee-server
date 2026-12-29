# Copyright (C) 2024-2026 Swissmakers GmbH
# Author: Michael André Reber
# License: AGPL-3.0-or-later
# https://github.com/getmatinee/matinee
#
# Builds the Matinee backend and layers in the patched ffmpeg from the matinee-ffmpeg image
ARG FFMPEG_IMAGE=docker.io/getmatinee/matinee-ffmpeg:9.0.3

FROM golang:1.27.1-alpine AS builder

WORKDIR /app

RUN apk update && \
    apk add --no-cache --upgrade git && \
    apk upgrade --no-cache -a && \
    rm -rf /var/cache/apk/* /tmp/* /var/tmp/*

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 GOOS=linux go build -a -installsuffix cgo \
    -o main ./cmd/server

FROM ${FFMPEG_IMAGE} AS ffmpeg

# Runtime is Debian because the NVIDIA encode and decode libraries are glibc-only
FROM debian:trixie-slim

RUN groupadd -g 1000 matinee && \
    useradd -u 1000 -g matinee -m -d /data -s /usr/sbin/nologin matinee

RUN apt-get update && \
    apt-get install -y --no-install-recommends \
        ca-certificates \
        libass9 \
        libchromaprint1 \
        libdav1d7 \
        libdrm2 \
        libfontconfig1 \
        libfreetype6 \
        libfribidi0 \
        libharfbuzz0b \
        libmp3lame0 \
        libnuma1 \
        libopus0 \
        libsvtav1enc2 \
        libva-drm2 \
        libva2 \
        mesa-va-drivers \
        vainfo \
        libvorbisenc2 \
        libvpx9 \
        libwebp7 \
        libwebpmux3 \
        libx264-164 \
        libx265-215 \
        libzimg2 \
        ocl-icd-libopencl1 && \
    rm -rf /var/lib/apt/lists/*

# The Intel VA driver and the oneVPL runtime exist for x86_64 only, so Quick Sync is installed per architecture
RUN if [ "$(dpkg --print-architecture)" = "amd64" ]; then \
        apt-get update && \
        apt-get install -y --no-install-recommends \
            intel-media-va-driver \
            i965-va-driver \
            libvpl2 \
            libmfx-gen1.2 && \
        rm -rf /var/lib/apt/lists/*; \
    fi

COPY --from=ffmpeg /opt/matinee-ffmpeg/bin/ffmpeg /opt/matinee-ffmpeg/bin/ffprobe /usr/local/bin/

ENV NVIDIA_VISIBLE_DEVICES=all \
    NVIDIA_DRIVER_CAPABILITIES=compute,video,utility \
    CUDA_CACHE_PATH=/data/cuda-cache \
    CUDA_CACHE_MAXSIZE=1073741824 \
    HOME=/data

RUN mkdir -p /app /data && \
    chmod 755 /app && \
    chown matinee:matinee /data && \
    chmod 755 /data

WORKDIR /app

COPY --from=builder /app/main .
RUN chmod +x /app/main

USER matinee
EXPOSE 8080

CMD ["./main"]

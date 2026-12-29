# SPDX-License-Identifier: Apache-2.0
# Copyright (c) Arm Limited and Contributors
# Copyright (c) Intel Corporation
#
FROM --platform=$BUILDPLATFORM golang:1.27@sha256:69a66737734b5ce5a8fd0d5f4a6f2cfa052d4c5771d9617947b0603680551deb AS builder
ARG TARGETOS
ARG TARGETARCH

WORKDIR /workspace

# Build context is the repo root. atlas is a sibling module consumed via a local
# replace (../atlas-lib), so it must sit next to the csi module. Copy only its
# manifests before go mod download: the download needs atlas-lib's go.mod/go.sum to
# build the module graph, not its source (local-path replacements are never
# downloaded). Copying the full tree here would invalidate the download layer on any
# atlas-lib source change.
COPY atlas-lib/go.mod atlas-lib/go.sum /atlas-lib/

COPY csi-driver/go.mod csi-driver/go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY atlas-lib/ /atlas-lib/
COPY csi-driver/cmd/ cmd/
COPY csi-driver/internal/ internal/
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -buildvcs=false -o spdkcsi ./cmd/ && \
    CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -buildvcs=false -o controlplane-storage ./cmd/controlplane-storage/

FROM registry.access.redhat.com/ubi10/ubi:10.2@sha256:65201965dbdf33aecf3796ba454684be29083708fadb6335507b86a56d2df06c
LABEL name="simplyblock"
LABEL vendor="Simplyblock"
LABEL version="1.0.0"
LABEL release="1"
LABEL summary="Simplyblock csi driver component"
LABEL description="Simplyblock csi driver container"
LABEL maintainer="developers@simplyblock.io"
COPY LICENSE /licenses/LICENSE

ARG TARGETPLATFORM
RUN if [ "$TARGETPLATFORM" = "linux/arm64" ]; then \
        echo "ARM64 version"; \
        dnf install -y https://yum.oracle.com/repo/OracleLinux/OL10/baseos/latest/aarch64/getPackage/oraclelinux-release-el10-1.0-17.el10.aarch64.rpm ; \
    else \
        echo "AMD64 version"; \
        dnf install -y https://yum.oracle.com/repo/OracleLinux/OL10/baseos/latest/x86_64/getPackage/oraclelinux-release-el10-1.0-17.el10.x86_64.rpm ; \
    fi

# Changes daily in CI, so the package update below is not served from cache forever.
ARG CACHE_KEY
RUN echo "cache key: ${CACHE_KEY}" && dnf update -y  --nogpgcheck

# lvm2 is what the node plugin's LVM layers shell out to: pvcreate, vgcreate,
# lvcreate and the rest run in this container rather than through nsenter, so a
# missing package is a volume that cannot be staged. It also brings
# device-mapper, and with it the dmsetup that clears the nodes a volume leaves
# behind when its backing device is gone.
#
# nfs-utils is the same arrangement for a pNFS client: mount.nfs mounts an
# export from this container. The host needs no NFS service of its own: the
# metadata server runs in a guest, and a SCSI layout's device is resolved by
# the kernel, without blkmapd.
#
# cryptsetup formats and opens the LUKS2 containers of encrypted control-plane
# volumes (/app/controlplane-storage), in this container against the host's
# /dev.
RUN dnf install -y nvme-cli nfs-utils iscsi-initiator-utils e2fsprogs xfsprogs lvm2 cryptsetup util-linux kmod wget sudo rpm --nogpgcheck && \
    dnf clean all

# vdo provides vdoformat, which lvcreate --type vdo invokes internally to
# format a new VDO pool (client-side compression/deduplication, issue #277).
# No aarch64 build exists in this repository's package set, so the feature is
# x86_64-only until that packaging gap closes; the arm64 leg of the multi-arch
# build stays green without it.
RUN if [ "$TARGETPLATFORM" != "linux/arm64" ]; then dnf install -y vdo --nogpgcheck && dnf clean all; fi

# Trimmed to reduce the CVE surface picked up by the security scan. Guarded with
# rpm -q so the build does not depend on whether the base still ships them, while a
# package that IS present and fails to uninstall still fails the build.
RUN set -eu; \
    for p in python3-urllib3 python3-requests python3-idna vim-minimal; do \
        if rpm -q "$p" >/dev/null 2>&1; then dnf remove -y --nogpgcheck "$p"; fi; \
    done; \
    dnf clean all

RUN useradd -ms /bin/bash simplyblock
RUN echo "simplyblock  ALL=(ALL) NOPASSWD:ALL" >> /etc/sudoers

USER root
WORKDIR /app

COPY --from=builder --chmod=0755 /workspace/spdkcsi spdkcsi
COPY --from=builder --chmod=0755 /workspace/controlplane-storage controlplane-storage

ENTRYPOINT ["/app/spdkcsi"]

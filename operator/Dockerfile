# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Build the manager binary
FROM --platform=$BUILDPLATFORM golang:1.27@sha256:69a66737734b5ce5a8fd0d5f4a6f2cfa052d4c5771d9617947b0603680551deb AS builder
ARG TARGETOS
ARG TARGETARCH
ARG BUILDPLATFORM
ARG BUILDARCH

WORKDIR /workspace

# CGO is needed for GOEXPERIMENT=boringcrypto. The arm64 cross-compiler is only
# installed on an amd64 builder: CI builds each architecture natively, and
# Debian ships no aarch64 cross toolchain for an arm64 host.
RUN apt-get update && apt-get install -y gcc \
    && if [ "${BUILDARCH}" = "amd64" ]; then \
         apt-get install -y gcc-aarch64-linux-gnu libc6-dev-arm64-cross; \
       fi \
    && rm -rf /var/lib/apt/lists/*

# atlas is a sibling module consumed via a local replace (../atlas-lib). The build
# context is the repo root, so it lives next to the operator module. Copy only its
# manifests first: go mod download needs atlas-lib's go.mod/go.sum to build the module
# graph, but not its source (local-path replacements are never downloaded). Copying the
# full tree here would invalidate the download layer on any atlas-lib source change.
COPY atlas-lib/go.mod atlas-lib/go.sum /atlas-lib/

# Copy the Go Modules manifests
COPY operator/go.mod operator/go.sum ./
# cache deps before building and copying source so that we don't need to re-download as much
# and so that source changes don't invalidate our downloaded layer
RUN --mount=type=cache,target=/go/pkg/mod go mod download

# Copy the full sources (operator + the atlas-lib tree resolved by the replace directive).
COPY atlas-lib/ /atlas-lib/
COPY operator/ .

# Build with BoringCrypto (FIPS 140-2 validated crypto).
# CGO_ENABLED=1 is required by GOEXPERIMENT=boringcrypto.
# CC selects the cross-compiler only when targeting arm64 from an amd64 host.
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    CC=$([ "${TARGETARCH}" = "arm64" ] && [ "${BUILDARCH}" != "arm64" ] && echo "aarch64-linux-gnu-gcc" || echo "gcc") \
    CGO_ENABLED=1 GOEXPERIMENT=boringcrypto \
    GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} \
    go build -o manager ./cmd

# The worker probe ships in this image rather than in one of its own, so that
# the Job a discovery run creates cannot be a version out of step with the
# operator that created it: the operator names its own image for the Job.
#
# CGO is off for it, unlike the manager. The probe reads sysfs and procfs and
# issues ioctls through golang.org/x/sys and does no crypto at all, so it has
# nothing to gain from BoringCrypto and nothing to link against.
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} \
    go build -o simplyblock-nodeprobe ./cmd/simplyblock-nodeprobe

# The conversion webhook ships in this image under its own entry point rather
# than an image of its own, so the conversion code and the API types it converts
# between are versioned together with the operator that reads them
# (design-api-upgrade.md §29.3). It runs as a separate Deployment all the same:
# a CRD whose conversion strategy is Webhook is unreadable while the webhook is
# down, and the resources an administrator reads to diagnose a failed operator
# are exactly those (§6.1).
#
# It serves TLS, so it takes the same BoringCrypto build the manager does.
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    CC=$([ "${TARGETARCH}" = "arm64" ] && [ "${BUILDARCH}" != "arm64" ] && echo "aarch64-linux-gnu-gcc" || echo "gcc") \
    CGO_ENABLED=1 GOEXPERIMENT=boringcrypto \
    GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} \
    go build -o conversion-webhook ./cmd/conversion-webhook

# The rebalancer ships in this image too, for the same reason as the probe: the
# migration Jobs, the latency baseline Job, and the injected sidecar run the
# image the operator names, which is its own, so the binary on a worker is
# always the operator's release. CGO is off: it shells out to nvme-cli and fio
# and does no crypto of its own.
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} \
    go build -o simplyblock-rebalancer ./cmd/simplyblock-rebalancer

# Use Red Hat UBI10 minimal as runtime base (required for Red Hat certification).
# ubi10-minimal includes glibc, which is required for CGO-linked binaries (BoringCrypto).
FROM registry.access.redhat.com/ubi10/ubi-minimal:10.2@sha256:f0c7b9ae9914fcf183e7c36fc46864903c2d2caf3af327421913ae54b3d29e94

ARG VERSION=0.1.0
ARG RELEASE=1

# Apply all available security patches from the UBI10 repositories. iputils is
# what the storage network probe runs: arping for the duplicate-address check,
# and ping for the peers. The probe pods run this image.
# Changes daily in CI, so the package updates below are not served from cache forever.
ARG CACHE_KEY
RUN echo "cache key: ${CACHE_KEY}" && microdnf update -y && microdnf install -y iputils && microdnf clean all

# fio and nvme-cli are what the rebalancer runs: nvme-cli connects and lists
# the NVMe-oF paths, and fio measures them through its libaio engine, which
# EL10 packages separately and only as a weak dependency of fio. UBI carries
# neither tool, so they come from Oracle Linux 10, a rebuild of the same RHEL 10
# sources. Each Oracle repository offers only those packages (includepkgs), so
# every dependency still resolves from UBI, and the definitions are removed
# afterward. The packages are checked against Oracle's release key, and the key
# against the checksum pinned here, so a substituted key fails the build.
ARG OL10_KEY_SHA256=9badfdf6c90098658e3154fed1b8d4d0eefd19c193982b27c68f6a73a1b21695
RUN curl -fsSL -o /etc/pki/rpm-gpg/RPM-GPG-KEY-oracle-ol10 https://yum.oracle.com/RPM-GPG-KEY-oracle-ol10 \
    && echo "${OL10_KEY_SHA256}  /etc/pki/rpm-gpg/RPM-GPG-KEY-oracle-ol10" | sha256sum -c - \
    && rpm --import /etc/pki/rpm-gpg/RPM-GPG-KEY-oracle-ol10 \
    && printf '%s\n' \
         '[ol10_baseos]' \
         'name=Oracle Linux 10 BaseOS' \
         'baseurl=https://yum.oracle.com/repo/OracleLinux/OL10/baseos/latest/$basearch/' \
         'gpgkey=file:///etc/pki/rpm-gpg/RPM-GPG-KEY-oracle-ol10' \
         'gpgcheck=1' \
         'includepkgs=nvme-cli' \
         '' \
         '[ol10_appstream]' \
         'name=Oracle Linux 10 AppStream' \
         'baseurl=https://yum.oracle.com/repo/OracleLinux/OL10/appstream/$basearch/' \
         'gpgkey=file:///etc/pki/rpm-gpg/RPM-GPG-KEY-oracle-ol10' \
         'gpgcheck=1' \
         'includepkgs=fio fio-engine-libaio' \
         > /etc/yum.repos.d/ol10.repo \
    && microdnf install -y --nodocs --setopt=install_weak_deps=0 fio fio-engine-libaio nvme-cli \
    && rm -f /etc/yum.repos.d/ol10.repo \
    && microdnf clean all

# Required labels for Red Hat certification (preflight check operator).
LABEL name="simplyblock-operator" \
      vendor="Simplyblock" \
      maintainer="developers@simplyblock.io" \
      version="${VERSION}" \
      release="${RELEASE}" \
      summary="Simplyblock Operator manages the lifecycle of Simplyblock storage clusters on Kubernetes." \
      description="The Simplyblock Operator reconciles StorageCluster, StorageNode, Pool, Device, Lvol, Task, and StorageBackup custom resources against the Simplyblock control-plane API."

WORKDIR /
COPY --from=builder /workspace/manager .
# On PATH, because the probe Job names it by name rather than by path.
COPY --from=builder /workspace/simplyblock-nodeprobe /usr/local/bin/simplyblock-nodeprobe
COPY --from=builder /workspace/conversion-webhook /usr/local/bin/conversion-webhook
# On PATH, because every pod that runs it names it by name rather than by path.
COPY --from=builder /workspace/simplyblock-rebalancer /usr/local/bin/simplyblock-rebalancer
COPY LICENSE /licenses/LICENSE

# The manager runs unprivileged as this user. The probe pod and every
# rebalancer pod override it. The rebalancer runs privileged as root because it
# connects NVMe-oF paths and opens raw block devices
# (volumemigration.PrivilegedAsRoot). The probe runs as root because a
# container's device cgroup denies opening block devices otherwise, and because
# the host's mount table is PID 1's and readable by the user PID 1 runs as. See
# internal/nodeprobe/job.go for what that buys and what bounds it.
USER 65532:65532

ENTRYPOINT ["/manager"]

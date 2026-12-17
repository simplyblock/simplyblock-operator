# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

FROM --platform=$BUILDPLATFORM golang:1.27@sha256:69a66737734b5ce5a8fd0d5f4a6f2cfa052d4c5771d9617947b0603680551deb AS builder
ARG TARGETOS
ARG TARGETARCH

WORKDIR /workspace/gateway

# gateway imports the operator's API types, and both reach their sibling
# modules through local replace directives (../operator, ../atlas-lib), so the
# build context is the repository root and the siblings sit next to gateway
# here. Their go.mod/go.sum come first: go mod download needs them to build the
# module graph, but not their source.
COPY atlas-lib/go.mod atlas-lib/go.sum /workspace/atlas-lib/
COPY operator/go.mod operator/go.sum /workspace/operator/
COPY gateway/go.mod gateway/go.sum ./
RUN go mod download
COPY atlas-lib/ /workspace/atlas-lib/
COPY operator/api/ /workspace/operator/api/
COPY gateway/cmd/ cmd/
COPY gateway/internal/ internal/
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -buildvcs=false -o gateway ./cmd/gateway

# A static binary needs nothing from a runtime image but CA certificates
# (for the Kubernetes API, and the Vault/S3/LDAP IAM backends embedgw.Config
# can select once that design lands) and the directory the posix backend
# serves from.
FROM gcr.io/distroless/static-debian12@sha256:d75cdd72874d4790092fcb1b058493ecf6bb5bf2b2b897045b00ff01d91843f2

COPY --from=builder /workspace/gateway/gateway /app/gateway

ENTRYPOINT ["/app/gateway"]

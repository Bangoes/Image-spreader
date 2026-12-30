# Copyright The image-spreader Authors.
# SPDX-License-Identifier: Apache-2.0
#
# Multi-arch build:
#   docker buildx build --platform linux/amd64,linux/arm64 \
#     --build-arg VERSION=0.1.1 -t ghcr.io/bangoes/image-spreader:0.1.1 --push .
#
# Base images are pinned by digest (Dependabot keeps them up to date).
# - Builder: official Go image. Only the Go toolchain matters here: the
#   standard library is compiled into the binary, so the Go version decides
#   which security fixes ship. The builder image itself is not shipped.
# - Runtime: distroless static, nonroot. No shell, no package manager, no libc:
#   only CA certificates, tzdata and /etc/passwd around a static binary.

FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY eventscore ./eventscore
COPY internal ./internal
ARG TARGETOS TARGETARCH VERSION=dev
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" \
    -o /out/image-spreader ./cmd/image-spreader

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /out/image-spreader /image-spreader
USER 65532:65532
ENTRYPOINT ["/image-spreader"]

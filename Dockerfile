# Copyright The image-spreader Authors.
# SPDX-License-Identifier: Apache-2.0
#
# Multi-arch build:
#   docker buildx build --platform linux/amd64,linux/arm64 \
#     --build-arg VERSION=0.1.0 -t ghcr.io/bangoes/image-spreader:0.1.0 --push .

FROM --platform=$BUILDPLATFORM golang:1.24.4-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal
ARG TARGETOS TARGETARCH VERSION=dev
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" \
    -o /out/image-spreader ./cmd/image-spreader

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/image-spreader /image-spreader
USER 65532:65532
ENTRYPOINT ["/image-spreader"]

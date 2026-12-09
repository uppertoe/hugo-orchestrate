# syntax=docker/dockerfile:1@sha256:4edf897a3ffa55b89f906fc8cc78afdb3f1834cc9c7083565e611a8a7d5fe99e

# Stage 1: static orchestrator binary (cross-compiled on the build platform).
FROM --platform=$BUILDPLATFORM golang:1.27-bookworm@sha256:d9b6a1beb9474adc2a1ce842573639b44b2a0dd49b6669f51d3821baf9ec37c9 AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/orchestrator ./cmd/orchestrator

# Stage 2: download the Hugo versions in the manifest and check each against
# the SHA-256 pinned in hugo-checksums.txt.
# Runs on the build platform but fetches TARGETARCH tarballs, so multi-arch
# builds stay fast under emulation-free cross builds.
FROM --platform=$BUILDPLATFORM golang:1.27-bookworm@sha256:d9b6a1beb9474adc2a1ce842573639b44b2a0dd49b6669f51d3821baf9ec37c9 AS hugo-installer
ARG TARGETARCH
WORKDIR /src
COPY go.mod ./
COPY deploy/install-hugo/ deploy/install-hugo/
COPY deploy/hugo-manifest.txt /etc/orchestrator/hugo-manifest.txt
COPY deploy/hugo-checksums.txt /etc/orchestrator/hugo-checksums.txt
RUN go run ./deploy/install-hugo \
    --manifest /etc/orchestrator/hugo-manifest.txt \
    --checksums /etc/orchestrator/hugo-checksums.txt \
    --dest /opt/hugo \
    --arch "$TARGETARCH"

# Stage 3: runtime. Not distroless/static: we shell out to the real git
# binary (Hugo themes are commonly git submodules), and hugo_extended is
# dynamically linked against libstdc++.
FROM debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e
# apt-get upgrade picks up Debian security fixes published after the
# bookworm-slim tag was last rebuilt.
RUN apt-get update \
    && apt-get upgrade -y --no-install-recommends \
    && apt-get install -y --no-install-recommends git ca-certificates libstdc++6 \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd -g 65532 orchestrator \
    && useradd -u 65532 -g 65532 -M -s /usr/sbin/nologin orchestrator \
    # Pre-create the static root so named volumes inherit non-root ownership;
    # host bind mounts still need a manual chown 65532:65532 (see README).
    && install -d -o 65532 -g 65532 /srv/static

COPY --from=build /out/orchestrator /usr/local/bin/orchestrator
COPY --from=hugo-installer /opt/hugo /opt/hugo
COPY deploy/hugo-manifest.txt /etc/orchestrator/hugo-manifest.txt

USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/orchestrator"]

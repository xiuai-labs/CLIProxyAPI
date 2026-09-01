# Our build of the upstream Dockerfile. xiu-router's release.sh builds with this file,
# not with the one at the repo root.
#
# Derived from upstream Dockerfile sha256:
#   4383961a3b97fe728e2226bf417686063569aa43f9d103f37871922561e40488
# release.sh refuses to build when the upstream file no longer hashes to that value:
# re-derive this file from the new one, then update the hash above.
#
# The only difference: the Go toolchain runs on the build host's native arch and
# cross-compiles to the target arch (same as new-api and sub2api do). Upstream runs
# `go` for linux/amd64 under emulation, and on an arm64 build host Go 1.26 crashes
# there ("fatal error: found pointer to free object", 2026-09-21). CGO stays on, as
# upstream has it: internal/pluginhost needs it, and a !cgo binary would silently
# be a different program. So the builder installs a cross C toolchain for the target.
FROM --platform=$BUILDPLATFORM golang:1.26-bookworm AS builder

ARG TARGETARCH

WORKDIR /app

RUN apt-get update && apt-get install -y --no-install-recommends build-essential git \
      gcc-x86-64-linux-gnu libc6-dev-amd64-cross \
      gcc-aarch64-linux-gnu libc6-dev-arm64-cross \
    && rm -rf /var/lib/apt/lists/*

COPY go.mod go.sum ./

RUN go mod download

COPY . .

ARG VERSION=dev
ARG COMMIT=none
ARG BUILD_DATE=unknown

RUN case "$TARGETARCH" in \
      amd64) export CC=x86_64-linux-gnu-gcc ;; \
      arm64) export CC=aarch64-linux-gnu-gcc ;; \
      *) echo "unsupported TARGETARCH=$TARGETARCH" >&2; exit 1 ;; \
    esac \
    && CGO_ENABLED=1 GOOS=linux GOARCH="$TARGETARCH" go build -buildvcs=false -ldflags="-s -w -X 'main.Version=${VERSION}' -X 'main.Commit=${COMMIT}' -X 'main.BuildDate=${BUILD_DATE}'" -o ./CLIProxyAPI ./cmd/server/

FROM debian:bookworm

RUN apt-get update && apt-get install -y --no-install-recommends tzdata ca-certificates && rm -rf /var/lib/apt/lists/*

RUN mkdir /CLIProxyAPI

COPY --from=builder ./app/CLIProxyAPI /CLIProxyAPI/CLIProxyAPI

COPY config.example.yaml /CLIProxyAPI/config.example.yaml

WORKDIR /CLIProxyAPI

EXPOSE 8317

ENV TZ=Asia/Shanghai

RUN cp /usr/share/zoneinfo/${TZ} /etc/localtime && echo "${TZ}" > /etc/timezone

CMD ["./CLIProxyAPI"]

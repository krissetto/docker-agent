# Linux static build follows the repository Dockerfile's builder-linux target.
ARG GO_VERSION="1.27.5"
ARG PYTHON_VERSION="3.15.3"
ARG UV_VERSION="0.13.15"
ARG ALPINE_VERSION="3.24"
ARG XX_VERSION="1.9.0"

FROM --platform=$BUILDPLATFORM tonistiigi/xx:${XX_VERSION} AS xx

FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine${ALPINE_VERSION} AS builder
COPY --from=xx / /
RUN apk add --no-cache clang zig
WORKDIR /src
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=bind,source=go.mod,target=go.mod \
    --mount=type=bind,source=go.sum,target=go.sum \
    go mod download
ENV CGO_ENABLED=1
ARG TARGETPLATFORM TARGETOS TARGETARCH
RUN --mount=type=cache,target=/var/cache/apk,id=apk-$TARGETPLATFORM,sharing=locked \
    xx-apk add musl-dev
COPY go.mod go.sum main.go ./
COPY cmd/ ./cmd/
COPY pkg/ ./pkg/
RUN --mount=type=cache,target=/root/.cache/go-build,id=go-build-$TARGETPLATFORM \
    --mount=type=cache,target=/go/pkg/mod <<EOF_BUILD
set -eux
test "$TARGETOS" = linux
export XX_GO_PREFER_C_COMPILER=zig
xx-go build -trimpath -tags no_audio -ldflags "-s -w -linkmode=external -X github.com/docker/docker-agent/pkg/version.Version=dev -X github.com/docker/docker-agent/pkg/version.Commit=local-source" -o /docker-agent .
xx-verify --static /docker-agent
EOF_BUILD

FROM --platform=$BUILDPLATFORM alpine:${ALPINE_VERSION} AS task
RUN apk add --no-cache curl
WORKDIR /task
ARG TARGETOS TARGETARCH
# SHA256 pins from go-task/task v3.53.1's task_checksums.txt.
RUN <<EOF_TASK
set -eux
test "$TARGETOS" = linux
case "$TARGETARCH" in
    amd64) checksum=a54a408f6861ff921f6e87774180db31bacd8c1e7c944ca696db9fea49a82fc7 ;;
    arm64) checksum=e3ad19101493a0112e1f22ae8ccc54bf03e533b1076a0ca1e6c782a09ad2e588 ;;
    *) echo "Unsupported Task architecture: $TARGETARCH" >&2; exit 1 ;;
esac
curl --fail --silent --show-error --location "https://github.com/go-task/task/releases/download/v3.53.1/task_linux_${TARGETARCH}.tar.gz" -o task.tar.gz
printf '%s  task.tar.gz\n' "$checksum" | sha256sum -c -
tar -xzf task.tar.gz task LICENSE
EOF_TASK

# Target-independent directory skeleton.
FROM --platform=$BUILDPLATFORM alpine:${ALPINE_VERSION} AS layout
RUN <<EOF_LAYOUT
set -eux
mkdir -p /layout/usr/local/share/licenses/task
mkdir -p /layout/home/agent/.config/cagent/hooks.d /layout/home/agent/.cagent
chmod 0755 /layout/usr/local/share/licenses /layout/usr/local/share/licenses/task
chmod 0700 /layout/home/agent/.config /layout/home/agent/.config/cagent /layout/home/agent/.config/cagent/hooks.d /layout/home/agent/.cagent
EOF_LAYOUT

# Use target-native toolchains, not the cross-compiler from the builder.
FROM golang:${GO_VERSION}-trixie AS go-tools
FROM python:${PYTHON_VERSION}-slim-trixie AS python-tools
FROM ghcr.io/astral-sh/uv:${UV_VERSION} AS uv-tools

FROM docker/sandbox-templates:shell-docker@sha256:5fc81bc7a127e59d81b244a06831ae3212a0310b2e5a0349c54e29249e45e919 AS runtime
ARG ASYNC_AGENT_KIT_VERSION="0.1.0"
# Disable legacy implicit Docker elevation so it cannot bypass a denied dockerd@1 request.
LABEL com.docker.sandboxes.start-docker="false" \
    com.docker.async-agent.kit.version=$ASYNC_AGENT_KIT_VERSION
USER root
# Keep Ubuntu's system Python intact. Install the runtime libraries for the
# official CPython build, plus the compiler and headers needed for cgo.
RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
    gcc libc6-dev make \
    libbz2-1.0 libexpat1 libffi8 libgdbm6t64 libgdbm-compat4t64 liblzma5 \
    libncursesw6 libreadline8t64 libsqlite3-0 libssl3t64 libtk8.6 libuuid1 libzstd1 zlib1g \
    && rm -rf /var/lib/apt/lists/*
COPY --from=python-tools /usr/local/ /usr/local/
COPY --from=uv-tools /uv /uvx /usr/local/bin/
COPY --from=go-tools /usr/local/go/ /usr/local/go/
ENV PATH="/usr/local/go/bin:/usr/local/bin:${PATH}"
ARG GO_VERSION PYTHON_VERSION UV_VERSION
RUN <<EOF_TOOLS
set -eu
ldconfig
test "$(go env GOVERSION)" = "go${GO_VERSION}"
test "$(python3 --version)" = "Python ${PYTHON_VERSION}"
python3 -c 'import bz2, ctypes, lzma, sqlite3, ssl, venv, zlib'
python3 -m pip --version
test "$(uv --version | cut -d' ' -f2)" = "${UV_VERSION}"
uvx --version
printf '#include <stdio.h>\nint main(void) { return 0; }\n' | gcc -x c - -o /tmp/kit-gcc-check
/tmp/kit-gcc-check
rm /tmp/kit-gcc-check
EOF_TOOLS

COPY --from=builder --chmod=0755 /docker-agent /opt/async-agent/docker-agent
COPY --from=task --chown=root:root --chmod=0755 /task/task /usr/local/bin/task
COPY --from=layout --chown=root:root --chmod=0755 /layout/usr/local/share/licenses/ /usr/local/share/licenses/
COPY --from=task --chown=root:root --chmod=0644 /task/LICENSE /usr/local/share/licenses/task/LICENSE
COPY --chmod=0755 kit/launch.sh /opt/async-agent/launch.sh
COPY --chmod=0755 kit/start.sh /opt/async-agent/start.sh
COPY --chmod=0755 kit/acp.sh /opt/async-agent/acp.sh
COPY --chmod=0755 kit/git-signing.sh /opt/async-agent/git-signing.sh
COPY kit/hackerspace.yaml /opt/async-agent/hackerspace.yaml
COPY --from=layout --chown=agent:agent --chmod=0700 /layout/home/agent/.config/ /home/agent/.config/
COPY --from=layout --chown=agent:agent --chmod=0700 /layout/home/agent/.cagent/ /home/agent/.cagent/
COPY --chown=agent:agent --chmod=0600 kit/user-config.yaml /opt/async-agent/default-user-config.yaml
COPY --chown=agent:agent --chmod=0600 kit/context-hooks.yaml /opt/async-agent/default-context-hooks.yaml
COPY --chown=agent:agent --chmod=0600 kit/user-config.yaml /home/agent/.config/cagent/config.yaml
COPY --chown=agent:agent --chmod=0600 kit/context-hooks.yaml /home/agent/.config/cagent/hooks.d/async-agent-context.yaml
ENV GOFLAGS=-trimpath
ENV DOCKER_AGENT_AUTO_UPDATE=0 \
    DOCKER_AGENT_NO_TOUR=1 \
    DOCKER_AGENT_HIDE_TELEMETRY_BANNER=1 \
    TELEMETRY_ENABLED=false
WORKDIR /workspace
ENV ASYNC_AGENT_KIT_TEAM=auto \
    ASYNC_AGENT_KIT_MODEL="" \
    ASYNC_AGENT_KIT_STATE_DIR=/home/agent/.cagent/managed-api
USER agent

FROM runtime AS runtime-v3
ENTRYPOINT ["/opt/async-agent/launch.sh"]
CMD []

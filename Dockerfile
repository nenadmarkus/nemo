# syntax=docker/dockerfile:1

FROM docker.io/library/golang:1.27 AS build

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 go build -o /nemo ./cmd/nemo


FROM docker.io/library/buildpack-deps:noble

ENV DEBIAN_FRONTEND=noninteractive \
    LANG=C.UTF-8

RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
    jq \
    ripgrep \
    fd-find \
    tree \
    less \
    vim-tiny \
    nano \
    xxd \
    unzip \
    zip \
    zstd \
    file \
    poppler-utils \
    curl \
    wget \
    git-lfs \
    openssh-client \
    procps \
    psmisc \
    lsof \
    net-tools \
    iputils-ping \
    dnsutils \
    socat \
    netcat-openbsd \
    rsync \
    patch \
    diffutils \
    make \
    cmake \
    ninja-build \
    gcc \
    g++ \
    gdb \
    strace \
    patchelf \
    sqlite3 \
    shellcheck \
    libicu74 \
    python3 \
    python3-pip \
    python3-venv \
    pipx \
    tini \
    && ln -s /usr/bin/fdfind /usr/local/bin/fd \
    && git lfs install --system --skip-repo \
    && rm -rf /var/lib/apt/lists/*

# Standalone static CLIs: uv/uvx (fast Python package/env manager) and yq (YAML/TOML processor).
COPY --from=ghcr.io/astral-sh/uv:latest /uv /uvx /usr/local/bin/
COPY --from=docker.io/mikefarah/yq:4 /usr/bin/yq /usr/local/bin/yq

# Node.js LTS from NodeSource; Ubuntu's nodejs is too old for current tooling.
# Install pnpm globally here so it lives in /usr/local under a read-only rootfs.
RUN curl -fsSL https://deb.nodesource.com/setup_26.x -o /tmp/nodesource.sh \
    && bash /tmp/nodesource.sh \
    && rm -f /tmp/nodesource.sh \
    && apt-get install -y --no-install-recommends nodejs \
    && npm install -g --prefix /usr/local pnpm \
    && rm -rf /var/lib/apt/lists/* /root/.npm \
    && node --version \
    && npm --version \
    && pnpm --version

# set up headless Chromium (Playwright): the browser bundles go to /opt, not
# $HOME, because $HOME is replaced by an empty volume at run time and would
# shadow anything built into it. For the same reason the playwright CLI and
# library are installed globally into /usr/local instead of the npm prefix
# under $HOME.
RUN npm install -g --prefix /usr/local playwright@1.64.1 \
    && PLAYWRIGHT_BROWSERS_PATH=/opt/ms-playwright /usr/local/bin/playwright install --with-deps chromium \
    && chmod -R a+rX /opt/ms-playwright \
    && rm -rf /var/lib/apt/lists/* /root/.npm

# Chromium runs here as an unprivileged user with no capabilities and no setuid
# helper, so its sandbox is unavailable and a bare launch aborts. The wrapper
# supplies the flags that make the browser usable from a shell; Playwright and
# other CDP clients launch the browser themselves and do not use it. There is
# no D-Bus or UPower in the container, so Chromium logs a dozen harmless errors
# on every run; --log-level=3 mutes them, and a later --log-level=0 on the
# command line brings them back.
RUN set -eu; \
    chrome="$(find /opt/ms-playwright -maxdepth 4 -type f -name chrome -perm -u+x | sort | tail -n 1)"; \
    test -n "$chrome" && test -x "$chrome"; \
    printf '%s\n' '#!/bin/sh' "exec \"$chrome\" --headless --no-sandbox --disable-dev-shm-usage --disable-gpu --log-level=3 \"\$@\"" > /usr/local/bin/chromium; \
    chmod 0755 /usr/local/bin/chromium

# set up golang dev: the toolchain is shared and read-only, so its tools go
# to /usr/local/bin — not $HOME, which is replaced by a writable volume at
# run time. Build state stays out of /home/nemo too, so a fresh home volume
# is empty and owned by nemo.
COPY --from=docker.io/library/golang:1.27 /usr/local/go /usr/local/go
RUN ln -s /usr/local/go/bin/go /usr/local/bin/go \
    && ln -s /usr/local/go/bin/gofmt /usr/local/bin/gofmt \
    && GOBIN=/usr/local/bin GOPATH=/root/go /usr/local/go/bin/go install golang.org/x/tools/gopls@latest \
    && GOBIN=/usr/local/bin GOPATH=/root/go /usr/local/go/bin/go install honnef.co/go/tools/cmd/staticcheck@latest \
    && rm -rf /root/go /root/.cache

# set up C# dev
COPY --from=mcr.microsoft.com/dotnet/sdk:10.0 /usr/share/dotnet /usr/share/dotnet
RUN ln -s /usr/share/dotnet/dotnet /usr/local/bin/dotnet \
    && DOTNET_CLI_HOME=/tmp/dotnet-smoke DOTNET_CLI_TELEMETRY_OPTOUT=1 DOTNET_NOLOGO=1 \
    /usr/share/dotnet/dotnet --version \
    && rm -rf /tmp/dotnet-smoke

# Headless GUI / X11 testing, software OpenGL, and visual/diagram rendering
# tools. Generating a static machine-id at build time keeps dbus-launch /
# dbus-run-session working under --read-only rootfs (the base image ships a
# 0-byte /etc/machine-id).
RUN apt-get update && apt-get install -y --no-install-recommends \
    xvfb \
    openbox \
    xdotool \
    wmctrl \
    x11-utils \
    scrot \
    imagemagick \
    graphviz \
    librsvg2-bin \
    libxcursor1 \
    libegl1 \
    libgles2 \
    libgl1-mesa-dri \
    mesa-utils \
    dbus-x11 \
    at-spi2-core \
    && mkdir -p /var/lib/dbus \
    && rm -f /etc/machine-id /var/lib/dbus/machine-id \
    && dbus-uuidgen --ensure=/var/lib/dbus/machine-id \
    && chmod 0644 /var/lib/dbus/machine-id \
    && ln -sf /var/lib/dbus/machine-id /etc/machine-id \
    && rm -rf /var/lib/apt/lists/*

# Unprivileged user whose UID/GID defaults to 1000:1000 (matching typical Linux
# host UIDs under Docker and `--userns=keep-id:uid=1000,gid=1000` under rootless
# Podman), and can be overridden via build args so bind mounts have matching
# ownership. Ubuntu 24.04 ships a default `ubuntu` user/group at 1000:1000;
# reclaim it first, and reuse any existing system group when USER_GID collides
# (e.g. macOS GID 20 matches Ubuntu's `dialout`).
ARG USER_UID=1000
ARG USER_GID=1000
RUN set -eu; \
    test "$USER_UID" -ne 0; \
    if id -u ubuntu >/dev/null 2>&1; then userdel -r ubuntu; fi; \
    if getent group ubuntu >/dev/null 2>&1; then groupdel ubuntu; fi; \
    existing_user="$(getent passwd "$USER_UID" | cut -d: -f1 || true)"; \
    if [ -n "$existing_user" ]; then \
      userdel -r "$existing_user" 2>/dev/null || userdel "$existing_user"; \
    fi; \
    if ! getent group "$USER_GID" >/dev/null 2>&1; then \
      groupadd --gid "$USER_GID" nemo; \
    fi; \
    useradd --create-home --uid "$USER_UID" --gid "$USER_GID" --shell /bin/bash nemo; \
    install -d -o "$USER_UID" -g "$USER_GID" /work

# Fail the build, not the agent's first screenshot or GUI run, if a shared
# library, machine-id, or non-root permission is missing.
RUN mkdir -p /tmp/smoke-home \
    && chown "${USER_UID}:${USER_GID}" /tmp/smoke-home \
    && printf '<p>headless ok</p>' > /tmp/smoke.html \
    && runuser -u nemo -- env HOME=/tmp/smoke-home chromium --dump-dom file:///tmp/smoke.html | grep -q 'headless ok' \
    && runuser -u nemo -- chromium --version \
    && runuser -u nemo -- env HOME=/tmp/smoke-home dbus-run-session -- xvfb-run -a -- xdpyinfo >/dev/null \
    && runuser -u nemo -- env HOME=/tmp/smoke-home fd --version \
    && runuser -u nemo -- env HOME=/tmp/smoke-home uv --version \
    && runuser -u nemo -- env HOME=/tmp/smoke-home yq --version \
    && runuser -u nemo -- env HOME=/tmp/smoke-home pnpm --version \
    && rm -rf /tmp/smoke.html /tmp/smoke-home /tmp/.X11-unix

COPY --from=build /nemo /usr/local/bin/nemo

# Toolchain state and user-level installs live under $HOME, which is the one
# writable, persistent place in the container (a named volume mounted over
# /home/nemo). That keeps the read-only rootfs while letting the agent run
# `go install`, `dotnet tool install -g`, `npm install -g`, `pnpm add -g`,
# `uv tool install`, `pipx install`. HOME is set explicitly so raw
# `docker/podman run --user <uid>:<gid>` does not fall back to `/` (read-only).
# NODE_PATH and PLAYWRIGHT_BROWSERS_PATH are the exception: they point into the
# image, at the global npm packages and the Chromium bundles baked in above.
ENV HOME="/home/nemo" \
    PATH="/usr/local/go/bin:/usr/share/dotnet:/home/nemo/.local/bin:/home/nemo/.local/share/pnpm:/home/nemo/.npm-global/bin:/home/nemo/.dotnet/tools:/home/nemo/go/bin:${PATH}" \
    GOPATH="/home/nemo/go" \
    GOCACHE="/home/nemo/.cache/go-build" \
    GOTOOLCHAIN="auto" \
    XDG_CACHE_HOME="/home/nemo/.cache" \
    DOTNET_ROOT="/usr/share/dotnet" \
    DOTNET_CLI_HOME="/home/nemo" \
    DOTNET_CLI_TELEMETRY_OPTOUT=1 \
    DOTNET_NOLOGO=1 \
    NUGET_PACKAGES="/home/nemo/.nuget/packages" \
    NPM_CONFIG_PREFIX="/home/nemo/.npm-global" \
    NPM_CONFIG_CACHE="/home/nemo/.npm" \
    PNPM_HOME="/home/nemo/.local/share/pnpm" \
    PIP_CACHE_DIR="/home/nemo/.cache/pip" \
    PIPX_HOME="/home/nemo/.local/pipx" \
    PIPX_BIN_DIR="/home/nemo/.local/bin" \
    UV_CACHE_DIR="/home/nemo/.cache/uv" \
    UV_PYTHON_INSTALL_DIR="/home/nemo/.local/share/uv/python" \
    UV_TOOL_DIR="/home/nemo/.local/share/uv/tools" \
    UV_TOOL_BIN_DIR="/home/nemo/.local/bin" \
    NODE_PATH="/usr/local/lib/node_modules" \
    PLAYWRIGHT_BROWSERS_PATH="/opt/ms-playwright"

# A named volume is the intended home (docker run -v nemo-home:/home/nemo);
# declaring it keeps `docker run` without -v working too, as an anonymous
# volume instead of a read-only home.
VOLUME ["/home/nemo"]

WORKDIR /work
USER nemo

# tini as PID 1 so nemo and any subprocesses it spawns are reaped and get SIGTERM.
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/nemo", "--config", "/config.json"]

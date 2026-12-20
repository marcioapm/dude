# The image phase Runs execute in, on lux.
#
# It holds the toolchain an agent needs and nothing else: no credentials
# baked in (lux supplies the LLM key per Run, as DUDE_LLM_KEY), no docker CLI.
#
# One constraint shapes it: lux puts the agent's home on a state volume, so
# the agent's session survives a move between hosts. That volume hides
# whatever the image had under /home/agent, so nothing the agent needs to
# *run* may live there — OpenCode and git's identity are installed system-wide.
#
#   scripts/runtime-image.sh dude-runtime:dev
#
# That script builds the dude CLI for the target architecture into bin/ first.

FROM docker.io/library/debian:bookworm-slim AS agent-user
# A lux Run maps only ids 0-65535; these ranges assume uid 1000 and must match
# SubIDs in orchestrator/internal/images/images.go. `>` replaces the file
# useradd writes (only agent's line on this base).
RUN useradd --create-home --shell /bin/bash --uid 1000 agent \
    && printf 'agent:1:999\nagent:1001:64535\n' > /etc/subuid \
    && cp /etc/subuid /etc/subgid

FROM agent-user
# Set by BuildKit (docker build, buildx) and by podman build.
ARG TARGETARCH

ENV DEBIAN_FRONTEND=noninteractive \
    LANG=C.UTF-8 \
    # Agents must never be prompted for credentials; fail fast instead.
    GIT_TERMINAL_PROMPT=0

RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates \
      curl \
      ffmpeg \
      git \
      jq \
      openssh-client \
      procps \
      python3 \
      python3-pytest \
      python3-venv \
      ripgrep \
      unzip \
      xz-utils \
    && rm -rf /var/lib/apt/lists/*

# A browser for the tester (the qa_browser role): Playwright, and the
# Chromium it drives with its system dependencies, installed system-wide
# (PLAYWRIGHT_BROWSERS_PATH), since the agent's home is a volume that would
# hide it. Recording video needs nothing else: Playwright writes webm. The
# system ffmpeg (Playwright's own only records) lets the tester edit what it
# recorded and dude publish pick a video's thumbnail from its frames.
ENV PLAYWRIGHT_BROWSERS_PATH=/opt/playwright
RUN python3 -m venv /opt/playwright-venv \
    && /opt/playwright-venv/bin/pip install --no-cache-dir playwright==1.49.0 \
    && /opt/playwright-venv/bin/playwright install --with-deps chromium \
    && ln -s /opt/playwright-venv/bin/python /usr/local/bin/playwright-python \
    && chmod -R a+rX /opt/playwright \
    && rm -rf /var/lib/apt/lists/*
# `python3 -m playwright` and `import playwright` work for the agent: the
# venv's site-packages are on the system Python's path.
RUN echo /opt/playwright-venv/lib/python3.11/site-packages > /usr/lib/python3/dist-packages/playwright-venv.pth

# The harnesses a role can run on. Installed as root into /usr/local, so
# the agent cannot rewrite its own binary and the home volume does not hide
# it. Claude Code and Codex come before OpenCode, so bumping OpenCode
# reuses this layer. Each npm platform package is a
# standalone native binary (no Node): Claude Code's is the CLI itself,
# Codex's a static musl build with the bubblewrap and ripgrep it ships.
# Neither updates itself in a Run (dude sets DISABLE_AUTOUPDATER and
# check_for_update_on_startup = false; the binaries are root's anyway).
ARG CLAUDE_CODE_VERSION=2.1.207
ARG CODEX_VERSION=0.144.1
RUN set -eu; \
    case "$TARGETARCH" in \
      arm64) claude_arch=linux-arm64; codex_arch=linux-arm64; codex_triple=aarch64-unknown-linux-musl ;; \
      amd64) claude_arch=linux-x64;   codex_arch=linux-x64;   codex_triple=x86_64-unknown-linux-musl ;; \
      *) echo "unsupported TARGETARCH $TARGETARCH" >&2; exit 1 ;; \
    esac; \
    mkdir -p /tmp/claude /tmp/codex /usr/local/lib/codex; \
    curl -fsSL "https://registry.npmjs.org/@anthropic-ai/claude-code-${claude_arch}/-/claude-code-${claude_arch}-${CLAUDE_CODE_VERSION}.tgz" \
      | tar -xz -C /tmp/claude --strip-components=1; \
    install -m 0755 /tmp/claude/claude /usr/local/bin/claude; \
    curl -fsSL "https://registry.npmjs.org/@openai/codex/-/codex-${CODEX_VERSION}-${codex_arch}.tgz" \
      | tar -xz -C /tmp/codex --strip-components=1; \
    cp -r "/tmp/codex/vendor/${codex_triple}/." /usr/local/lib/codex/; \
    chmod -R a+rX /usr/local/lib/codex; \
    ln -s /usr/local/lib/codex/bin/codex /usr/local/bin/codex; \
    ln -s /usr/local/lib/codex/codex-resources/bwrap /usr/local/bin/bwrap; \
    rm -rf /tmp/claude /tmp/codex; \
    claude --version; codex --version

# OpenCode, the default harness, pinned like the dude layer
# (images/layer/Dockerfile): the same release tarball and checksums. Not
# opencode.ai/install: it installs the newest release, and its newest is
# OpenCode 2.x, whose subagents dude does not follow yet. A bump changes
# both files together.
# https://github.com/anomalyco/opencode/releases (opencode-linux-<arch>.tar.gz)
ARG OPENCODE_VERSION=1.18.32
ARG OPENCODE_SHA256_ARM64=568461b7d4d8c19865c97e9a1102e613049c6039d01fe772154de873c1865840
ARG OPENCODE_SHA256_X64=3046e0404fdc60fb80307e7a47824ba07477364178a4d09baa8548496dd6d43b
RUN set -eu; \
    case "$TARGETARCH" in \
      arm64) oc=arm64; oc_sum="$OPENCODE_SHA256_ARM64" ;; \
      amd64) oc=x64;   oc_sum="$OPENCODE_SHA256_X64" ;; \
      *) echo "unsupported TARGETARCH $TARGETARCH" >&2; exit 1 ;; \
    esac; \
    mkdir -p /tmp/oc; \
    curl -fsSLo /tmp/oc.tar.gz \
      "https://github.com/anomalyco/opencode/releases/download/v${OPENCODE_VERSION}/opencode-linux-${oc}.tar.gz"; \
    echo "$oc_sum  /tmp/oc.tar.gz" | sha256sum -c -; \
    tar -xzf /tmp/oc.tar.gz -C /tmp/oc --no-same-owner opencode; \
    install -m 0755 /tmp/oc/opencode /usr/local/bin/opencode; \
    rm -rf /tmp/oc /tmp/oc.tar.gz; \
    test "$(opencode --version)" = "$OPENCODE_VERSION"

# The agent's providers: not secret, so they are the image's. They read the
# URL and key dude gives every Run (DUDE_LLM_URL, DUDE_LLM_KEY); a Run's
# model and effort come on top in OPENCODE_CONFIG_CONTENT, which declares
# the model under llm-anthropic (claude-*) or llm-openai (any other name), so
# a model the proxy serves needs no rebuild. The models listed in the file
# only give OpenCode their context and output limits and reasoning flag. Not in
# /etc/opencode/: OpenCode merges that directory above OPENCODE_CONFIG_CONTENT.
# See docs/operations.md, "Agent image contract".
# The directory first: BuildKit gives a directory COPY --chmod creates the
# file mode too (0644), and the agent user cannot then reach its config.
RUN install -d -m 0755 /usr/local/share/dude
COPY --chmod=0644 opencode.json /usr/local/share/dude/opencode.json
ENV OPENCODE_CONFIG=/usr/local/share/dude/opencode.json
# dude's CLI: the work the agent is part of, and dude's tools, from the shell.
# Built beside the image (bin/linux-<arch>/dude, static), system-wide like
# the agent.
COPY bin/linux-${TARGETARCH}/dude /usr/local/bin/dude

# Git identity for commits the agent makes, system-wide for the same reason.
# A GitHub App's Runs override it with the App's bot (GIT_AUTHOR_* and
# GIT_COMMITTER_* in the Run's env).
RUN git config --system user.name "dude" \
    && git config --system user.email "dude@localhost" \
    && git config --system init.defaultBranch main

# The commit hook that adds the task's people as Co-authored-by trailers,
# under each client hook's name, and git-config, which points
# core.hooksPath here. Every Run includes git-config in command scope
# (include.path in its environment), over any core.hooksPath a repository,
# worktree or the agent's global config sets; the hook then runs the hook
# that setting names, so husky, lefthook and plain .git/hooks keep working
# (see the script). git skips a missing include: an image without
# git-config runs the repository's own hooks, and commits carry no
# co-authors. The system setting is the fallback for a git started without
# the Run's environment; the hook passes over it to .git/hooks. The names
# it is linked under are link-git-hooks.sh's, shared with the dude layer
# (images/layer).
COPY --chmod=0644 git-config /usr/local/share/dude/git-config
COPY --chmod=0755 git-hooks/dude-hook /usr/local/share/dude/git-hooks/dude-hook
RUN --mount=type=bind,source=link-git-hooks.sh,target=/tmp/link-git-hooks.sh \
    sh /tmp/link-git-hooks.sh /usr/local/share/dude/git-hooks \
    && git config --system core.hooksPath /usr/local/share/dude/git-hooks

USER agent
WORKDIR /home/agent

# The desktop image of agent-display's Docker backend: the container in
# which a user's Docker sessions run their X servers, window managers
# and programs.
#
# agent-display seeds <config dir>/Dockerfile from this file on first
# use and builds the image from that copy with `docker build -`, so the
# build has no context: a COPY or ADD of a local file fails. The image
# is tagged agent-display-desktop:<the first 12 hex digits of the file's
# SHA-256>, so editing the file builds a new image. agent-display copies
# its own Linux binary into the running container as the helper, so
# nothing of agent-display itself is in the image.
#
# Node.js, pnpm and uv are pinned to a version and checked against a
# SHA-256 for both arm64 and amd64; Playwright is pinned to a version
# and fetches the browser builds made for it; Google's apt key is
# checked against its fingerprint.
#
# The base image is pinned by digest (the multi-architecture index of
# debian:trixie), the same as docker/Dockerfile's.
FROM debian:trixie@sha256:3cda3ca472ce45507a5109c6a3907093e24d9ae67d55954c9a07a45665dafba2

# What agent-display needs of the image. The helper starts Xtigervnc,
# openbox and dbus-daemon, runs xdotool, wmctrl, xprop and xclip, and
# starts Chromium for `agent-display browser`. When that list changes,
# agent-display requires a higher version here and refuses older images
# with a message that says how to update.
LABEL io.github.richard-cutler.agent-display.image-version="1"

ARG DEBIAN_FRONTEND=noninteractive

# The packages come in several layers, so that a change to one part
# (or a line added at the end) rebuilds only from there.

# The X stack (the runtime set of docker/packages.txt), xterm, tzdata
# (so TZ from the host works), Python, and the tools programs commonly
# expect.
RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      tigervnc-standalone-server openbox xdotool wmctrl x11-utils xclip dbus-bin dbus-x11 \
      xterm locales tzdata python3 python3-venv \
      ca-certificates curl git openssh-client procps psmisc less xz-utils unzip xdg-utils \
 && rm -rf /var/lib/apt/lists/*

# Debian's Chromium (an X11 build): the managed browser, and where
# links open.
RUN apt-get update \
 && apt-get install -y --no-install-recommends chromium \
 && rm -rf /var/lib/apt/lists/*

# Firefox ESR.
RUN apt-get update \
 && apt-get install -y --no-install-recommends firefox-esr \
 && rm -rf /var/lib/apt/lists/*

# Fonts, with CJK and color emoji, so pages render as on a desktop.
RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      fonts-noto fonts-noto-cjk fonts-noto-color-emoji fonts-dejavu-core \
 && rm -rf /var/lib/apt/lists/*

# Locales. Programs run with the host's LANG, and a user's uid can't
# generate a missing locale in the container, so the common UTF-8
# locales are generated here. A LANG outside this list falls back to C
# with a warning from programs that call setlocale; add it to the list
# to fix that.
RUN printf '%s.UTF-8 UTF-8\n' \
      en_US en_GB en_AU en_CA en_IE en_IN en_NZ en_ZA \
      de_DE de_AT de_CH fr_FR fr_BE fr_CA fr_CH it_IT es_ES es_MX es_AR \
      pt_BR pt_PT nl_NL nl_BE sv_SE da_DK nb_NO fi_FI is_IS pl_PL cs_CZ \
      sk_SK hu_HU ro_RO bg_BG hr_HR sl_SI et_EE lv_LV lt_LT el_GR tr_TR \
      ru_RU uk_UA he_IL ar_AE ar_SA hi_IN th_TH vi_VN id_ID ms_MY \
      ja_JP ko_KR zh_CN zh_TW zh_HK \
      > /etc/locale.gen \
 && locale-gen

# Node.js LTS from the official tarball. Node 25 and later ship without
# corepack, so pnpm comes from its standalone release below.
ARG NODE_VERSION=26.14.0
ARG NODE_SHA256_amd64=9d71dc178e15eb59247e7acfc863b1ad501d0c8feffbec81ff775d43cfb0e8f1
ARG NODE_SHA256_arm64=99064162db575e6a4cf77a6c34ea278b41d535808078766ec6ebd833915e872b
RUN set -eu; arch=$(dpkg --print-architecture); \
    case $arch in amd64) n=x64; sum=$NODE_SHA256_amd64 ;; arm64) n=arm64; sum=$NODE_SHA256_arm64 ;; \
      *) echo "no Node.js build for $arch" >&2; exit 1 ;; esac; \
    f=node-v$NODE_VERSION-linux-$n.tar.xz; \
    curl -fsSL -o /tmp/$f https://nodejs.org/dist/v$NODE_VERSION/$f; \
    echo "$sum  /tmp/$f" | sha256sum -c -; \
    tar -xJf /tmp/$f -C /usr/local --strip-components=1 --no-same-owner \
      --exclude='*/CHANGELOG.md' --exclude='*/README.md' --exclude='*/LICENSE' --exclude='*/doc' --exclude='*/include'; \
    rm /tmp/$f; node --version

# pnpm's standalone release (a single executable with its own Node).
ARG PNPM_VERSION=12.26.0
ARG PNPM_SHA256_amd64=1b27412c9d86763b5722a6e563c34f894e9ddcfa8f613d8778a476633b4e4402
ARG PNPM_SHA256_arm64=321767eb7939c3d09577fed77d1c0c1b0802b690000f301382ea0b9297e01c2e
RUN set -eu; arch=$(dpkg --print-architecture); \
    case $arch in amd64) p=x64; sum=$PNPM_SHA256_amd64 ;; arm64) p=arm64; sum=$PNPM_SHA256_arm64 ;; \
      *) echo "no pnpm build for $arch" >&2; exit 1 ;; esac; \
    f=pnpm-linux-$p.tar.gz; \
    curl -fsSL -o /tmp/$f https://github.com/pnpm/pnpm/releases/download/v$PNPM_VERSION/$f; \
    echo "$sum  /tmp/$f" | sha256sum -c -; \
    mkdir -p /opt/pnpm; tar -xzf /tmp/$f -C /opt/pnpm --no-same-owner; rm /tmp/$f; \
    ln -s /opt/pnpm/pnpm /usr/local/bin/pnpm; pnpm --version

# uv's release binaries (uv and uvx) for Python projects.
ARG UV_VERSION=0.13.12
ARG UV_SHA256_amd64=0bc2e0afabc7791518b20545e54bc5dec8c401b4063ce4b5060133a73210f8ee
ARG UV_SHA256_arm64=33566e9a9736a658745e843cae59e9d749c46b370ec1a96394a1bbae4cfc64bc
RUN set -eu; arch=$(dpkg --print-architecture); \
    case $arch in amd64) u=x86_64; sum=$UV_SHA256_amd64 ;; arm64) u=aarch64; sum=$UV_SHA256_arm64 ;; \
      *) echo "no uv build for $arch" >&2; exit 1 ;; esac; \
    f=uv-$u-unknown-linux-gnu.tar.gz; \
    curl -fsSL -o /tmp/$f https://github.com/astral-sh/uv/releases/download/$UV_VERSION/$f; \
    echo "$sum  /tmp/$f" | sha256sum -c -; \
    tar -xzf /tmp/$f -C /usr/local/bin --strip-components=1 --no-same-owner; rm /tmp/$f; uv --version

# Playwright's browsers and the system libraries they need, in a shared
# directory that every user's Playwright finds through
# PLAYWRIGHT_BROWSERS_PATH. A project on this Playwright version uses
# them as they are; another version downloads its own builds into the
# same directory on `playwright install`, which is why the directory
# (and its .links) is writable by all with the sticky bit, like /tmp.
# The system libraries come first, in a layer of their own, then the
# browsers in two layers to keep each download to a few hundred MB.
ARG PLAYWRIGHT_VERSION=1.65.1
ENV PLAYWRIGHT_BROWSERS_PATH=/opt/playwright
RUN set -eu; export HOME=/tmp/pw-home; \
    apt-get update; \
    pnpm dlx playwright@$PLAYWRIGHT_VERSION install-deps; \
    mkdir -p /opt/playwright/.links; chmod 1777 /opt/playwright /opt/playwright/.links; \
    rm -rf /tmp/pw-home /var/lib/apt/lists/*
RUN set -eu; export HOME=/tmp/pw-home; \
    pnpm dlx playwright@$PLAYWRIGHT_VERSION install chromium chromium-headless-shell; \
    rm -rf /tmp/pw-home
RUN set -eu; export HOME=/tmp/pw-home; \
    pnpm dlx playwright@$PLAYWRIGHT_VERSION install firefox webkit ffmpeg; \
    rm -rf /tmp/pw-home

# Google Chrome, for pages that need Chrome rather than Chromium. Google
# publishes no Linux arm64 build, so arm64 images go without. The signing
# key is checked against its fingerprint before apt trusts it.
ARG GOOGLE_SIGNER_FINGERPRINT=EB4C1BFD4F042F6DDDCCEC917721F63BD38B4796
RUN set -eu; [ "$(dpkg --print-architecture)" = amd64 ] || exit 0; \
    apt-get update; apt-get install -y --no-install-recommends gnupg; \
    curl -fsSL -o /tmp/google.pub https://dl.google.com/linux/linux_signing_key.pub; \
    fpr=$(gpg --show-keys --with-colons /tmp/google.pub | awk -F: '$1 == "fpr" { print $10; exit }'); \
    [ "$fpr" = "$GOOGLE_SIGNER_FINGERPRINT" ] || { echo "Google's signing key has fingerprint $fpr" >&2; exit 1; }; \
    gpg --dearmor < /tmp/google.pub > /usr/share/keyrings/google-chrome.gpg; rm /tmp/google.pub; \
    echo 'deb [arch=amd64 signed-by=/usr/share/keyrings/google-chrome.gpg] https://dl.google.com/linux/chrome/deb/ stable main' \
      > /etc/apt/sources.list.d/google-chrome.list; \
    apt-get update; apt-get install -y --no-install-recommends google-chrome-stable; \
    apt-get purge -y --auto-remove gnupg; \
    rm -rf /var/lib/apt/lists/* /root/.gnupg

# Xtigervnc expects /tmp/.X11-unix root-owned with the sticky bit.
# Every process runs as the host user's uid (docker run --user), so the
# directory must exist before the first X server starts. The helper
# binaries go to /opt/agent-display, which docker cp writes as root.
RUN mkdir -p /tmp/.X11-unix && chmod 1777 /tmp/.X11-unix \
 && mkdir -p /opt/agent-display && chmod 0755 /opt/agent-display

# The host's LANG and TZ, forwarded to every program, take precedence.
ENV LANG=C.UTF-8

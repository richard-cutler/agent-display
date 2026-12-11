# Test image for agent-display's tagged integration tests.
#
# It has the Debian packages listed in docker/packages.txt (the programs
# agent-display needs at run time, a few X clients to put windows on a
# desktop, and the tools the tests call) and the Go release named in
# docker/go-toolchain, installed from the official tarball (Debian's
# golang-go is older than go.mod's toolchain line). The repository and
# the host's Go module cache are mounted at run time by scripts/itest.sh,
# so the image needs no network after it is built.
#
# The base image is pinned by digest (the multi-architecture index of
# debian:trixie); Dependabot's docker updates move it.
FROM debian:trixie@sha256:3cda3ca472ce45507a5109c6a3907093e24d9ae67d55954c9a07a45665dafba2

# The build fails if packages.txt yields no package names.
ARG DEBIAN_FRONTEND=noninteractive
COPY packages.txt /usr/local/share/agent-display-packages.txt
RUN pkgs=$(sed 's/#.*//' /usr/local/share/agent-display-packages.txt | xargs) \
 && test -n "$pkgs" \
 && apt-get update \
 && apt-get install -y --no-install-recommends $pkgs \
 && rm -rf /var/lib/apt/lists/*

# Xtigervnc expects /tmp/.X11-unix root-owned with the sticky bit, as on a
# normal host. Tests run as an unprivileged user (scripts/itest.sh passes
# --user), so the directory must exist before they start.
RUN mkdir -p /tmp/.X11-unix && chmod 1777 /tmp/.X11-unix

# A fake activatable service in the standard session service directory
# (docker/fake-hostsvc): it touches /tmp/agent-display-fake-hostsvc.started
# when started. The session's private bus must never activate it, and
# internal/session's host-service test checks that the marker stays
# absent. scripts/ci.sh setup installs the same two files.
COPY fake-hostsvc/io.github.richard_cutler.AgentDisplayFakeHostService.service /usr/share/dbus-1/services/
COPY --chmod=0755 fake-hostsvc/agent-display-fake-hostsvc /usr/local/bin/

COPY go-toolchain install-go.sh /usr/local/share/agent-display-go/
RUN /usr/local/share/agent-display-go/install-go.sh /usr/local

# -mod=readonly: the repository is mounted read-write, and a test run
# must not rewrite go.mod or go.sum in it.
ENV GOTOOLCHAIN=local \
    GOFLAGS=-mod=readonly \
    GOPROXY=off \
    CGO_ENABLED=0
WORKDIR /src

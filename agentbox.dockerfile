# agentbox development base image.
#
# agentbox's own test surface is the one thing agentbox cannot test from
# inside an ordinary box: half of it only runs when there is a container
# engine, a Kata runtime, a mount namespace you may write to, and a /dev/fuse
# to serve. This image is the base that carries them, so a box built on it can
# create *nested* boxes at both tiers and exercise the real code paths rather
# than their unit-test stand-ins.
#
# This is the whole image. agentbox composes nothing on top of what it runs, so
# everything a box needs is here: the engine and Kata for the nested tiers, the
# Go toolchain and the agent this repository's own work needs, and the box image
# contract near the bottom (internal/image/image.go: BoxImageContract).
#
# It is named by [image].ref rather than [image].dockerfile, and that is not a
# style choice: an [image].dockerfile is built with itself as the entire build
# context, and this file needs a real one to COPY .agentbox/rootfs/ in. So
# `make dev-image` builds it from the repository root and agentbox uses the tag
# verbatim -- which is also why `agentbox rm` will never delete it.
#
# Nothing here belongs in a production box.
#
# The repository's own agentbox.toml selects it, so `make dev-image` is a
# prerequisite for `agentbox up` in this tree -- nothing publishes the tag.
# .agentbox/README.md describes what the rig can and cannot reach.

ARG BASE_IMAGE=ubuntu:26.04
FROM ${BASE_IMAGE}

# Kata comes from the upstream static release rather than a distro package:
# no distro ships one, and the tarball carries the matched set the vm tier
# needs (shim, qemu, virtiofsd, guest kernel, guest rootfs).
#
# The digests are GitHub's published sha256 for those two release assets.
# Fetching an archive and immediately trusting it is not verification, so the
# build fails on mismatch, and fails outright on an architecture nobody
# pinned. Bump them together: `make dev-image-digests KATA_VERSION=x.y.z`
# prints the pair to paste back here.
ARG KATA_VERSION=4.1.0
ARG KATA_SHA256_AMD64=3dc6b69c4acb787b967b04b64599a20d02a8beb1a8eaab3084110df9d0b08c96
ARG KATA_SHA256_ARM64=cf036de3d184dc080fe84dfbdbf06cd6811386224ff8c6aaee3b5d732722e58f

ENV DEBIAN_FRONTEND=noninteractive

# docker.io, not Docker CE: the distro package needs no third-party apt repo
# and no new trust anchor. The rest is either something dockerd needs in order
# to run nested (iptables, kmod, e2fsprogs for the loop-backed image store,
# fuse3, dumb-init as the pid-namespace reaper, util-linux for unshare) or
# something this repository's own `make` targets need. gnupg is here for the
# one trust anchor this image does add: the agent's apt key, below, whose
# fingerprint is asserted before anything is installed from it.
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates \
      curl \
      docker.io \
      dumb-init \
      e2fsprogs \
      fuse3 \
      git \
      gnupg \
      iproute2 \
      iptables \
      jq \
      kmod \
      make \
      mandoc \
      procps \
      util-linux \
      zstd \
    && rm -rf /var/lib/apt/lists/*

# Kata Containers, static release. Since the 4.x series the Go runtime is gone:
# the shim ships under runtime-rs/bin, and there is no kata-runtime binary in
# the tarball at all. Both paths are asserted below rather than assumed, because
# the previous spelling failed as a bare `test -x` -- exit 1, no output, at the
# end of a two-minute layer.
#
# The prune drops the hypervisors the vm tier will never select (it asks the
# engine for the "kata" runtime, whose default configuration is the qemu one)
# and the confidential-computing artifacts, which need host firmware this box
# does not have.
RUN set -eu; \
    arch="$(dpkg --print-architecture)"; \
    case "$arch" in \
      amd64) want="$KATA_SHA256_AMD64";; \
      arm64) want="$KATA_SHA256_ARM64";; \
      *) echo "agentbox dev image: no pinned kata digest for architecture $arch" >&2; exit 1;; \
    esac; \
    [ -n "$want" ] || { echo "agentbox dev image: empty kata digest for $arch; refusing to install an unverified archive" >&2; exit 1; }; \
    url="https://github.com/kata-containers/kata-containers/releases/download/${KATA_VERSION}/kata-static-${KATA_VERSION}-${arch}.tar.zst"; \
    curl -fsSL "$url" -o /tmp/kata.tar.zst; \
    echo "$want  /tmp/kata.tar.zst" | sha256sum -c -; \
    zstd -dc /tmp/kata.tar.zst | tar -C / -x; \
    rm -f /tmp/kata.tar.zst; \
    shim=/opt/kata/runtime-rs/bin/containerd-shim-kata-v2; \
    [ -x "$shim" ] || { echo "agentbox dev image: kata $KATA_VERSION ships no shim at $shim; upstream moved it -- list the tarball and update this stage" >&2; exit 1; }; \
    ln -sf "$shim" /usr/local/bin/containerd-shim-kata-v2; \
    rm -rf /opt/kata/bin/cloud-hypervisor* \
           /opt/kata/bin/firecracker* \
           /opt/kata/bin/jailer \
           /opt/kata/bin/openvmm* \
           /opt/kata/bin/*-tdx-experimental \
           /opt/kata/bin/*-snp-experimental \
           /opt/kata/share/kata-containers/*confidential* \
           /opt/kata/share/kata-containers/*-tdx* \
           /opt/kata/share/kata-containers/*-snp* \
           /opt/kata/share/kata-containers/*-sev*; \
    qemu="/opt/kata/bin/qemu-system-$(uname -m)"; \
    [ -x "$qemu" ] || { echo "agentbox dev image: the prune left no usable hypervisor at $qemu" >&2; exit 1; }

# The shim reads /etc/kata-containers/configuration.toml ahead of the shipped
# defaults, so the box's copy is the one to edit.
#
# Which shipped default to copy is not obvious in 4.x. The tarball still has
# .../kata-containers/configuration.toml, but it is a *dangling* symlink to a
# configuration-qemu.toml the Go runtime used to install; the file that exists
# is .../kata-containers/runtime-rs/configuration.toml. readlink -f resolves a
# dangling link happily, so the candidates are probed for an actual file and
# the build fails by name if neither is one.
#
# enable_annotations is what makes [security.vm].memory_backing = "prealloc"
# reachable: agentbox asks for it with a hypervisor annotation, and kata
# rejects annotations the configuration has not opted into. A kata release
# that no longer has the key leaves a marker for the doctor to report rather
# than failing the image build -- one inert knob is not worth refusing to
# build the rig over, and a silent no-op is exactly what the marker prevents.
RUN set -eu; \
    src=""; \
    for cand in /opt/kata/share/defaults/kata-containers/runtime-rs/configuration.toml \
                /opt/kata/share/defaults/kata-containers/configuration.toml; do \
      r="$(readlink -f "$cand" 2>/dev/null || true)"; \
      if [ -n "$r" ] && [ -f "$r" ]; then src="$r"; break; fi; \
    done; \
    [ -n "$src" ] || { echo "agentbox dev image: kata $KATA_VERSION ships no resolvable default configuration.toml under /opt/kata/share/defaults" >&2; exit 1; }; \
    install -D -m 0644 "$src" /etc/kata-containers/configuration.toml; \
    if grep -Eq '^[#[:space:]]*enable_annotations[[:space:]]*=' /etc/kata-containers/configuration.toml; then \
      sed -i -E 's|^[#[:space:]]*enable_annotations[[:space:]]*=.*|enable_annotations = ["enable_iommu", "enable_mem_prealloc", "default_memory", "default_vcpus"]|' \
        /etc/kata-containers/configuration.toml; \
      grep -q '^enable_annotations = \[.*enable_mem_prealloc' /etc/kata-containers/configuration.toml; \
    else \
      echo "kata $KATA_VERSION ships no enable_annotations key; [security.vm].memory_backing = \"prealloc\" will be rejected by the shim" \
        > /etc/kata-containers/AGENTBOX-ANNOTATIONS-UNAVAILABLE; \
    fi

# The Go toolchain: this repository is one Go binary, and `make all` is the
# documented pre-PR gate, so a box that cannot build it cannot test anything.
#
# The digests are dl.google.com's published sha256 for the two archives, pinned
# here rather than fetched next to the tarball -- a checksum served from the
# same host as the file it covers proves the transfer, not the artifact. Bump
# the version and both digests together; go.mod is what decides which version
# has to be here.
ARG GO_VERSION=1.26.5
ARG GO_SHA256_AMD64=5c2c3b16caefa1d968a94c1daca04a7ca301a496d9b086e17ad77bb81393f053
ARG GO_SHA256_ARM64=fe4789e92b1f33358680864bbe8704289e7bb5fc207d80623c308935bd696d49
RUN set -eu; \
    arch="$(dpkg --print-architecture)"; \
    case "$arch" in \
      amd64) want="$GO_SHA256_AMD64";; \
      arm64) want="$GO_SHA256_ARM64";; \
      *) echo "agentbox dev image: no pinned go digest for architecture $arch" >&2; exit 1;; \
    esac; \
    curl -fsSL "https://dl.google.com/go/go${GO_VERSION}.linux-${arch}.tar.gz" -o /tmp/go.tgz; \
    echo "$want  /tmp/go.tgz" | sha256sum -c -; \
    tar -C /usr/local -xzf /tmp/go.tgz; \
    rm -f /tmp/go.tgz; \
    /usr/local/go/bin/go version
ENV PATH=/usr/local/go/bin:$PATH GOTOOLCHAIN=local

# The agent. agentbox installs no agent into any box -- the box's image is the
# project's to compose -- so the rig's own agent is installed here, the same
# way a team would install theirs.
#
# The apt key's fingerprint is asserted before the repo is trusted: fetching a
# key over TLS and immediately signing with it is not verification. The suite
# is "stable", which trails "latest" by about a week.
ARG CLAUDE_CODE_KEY_FPR=31DDDE24DDFAB679F42D7BD2BAA929FF1A7ECACE
ARG CLAUDE_CODE_SUITE=stable
RUN set -eu; \
    install -d -m 0755 /etc/apt/keyrings; \
    curl -fsSL https://downloads.claude.ai/keys/claude-code.asc -o /etc/apt/keyrings/claude-code.asc; \
    actual=$(gpg --show-keys --with-fingerprint --with-colons /etc/apt/keyrings/claude-code.asc | awk -F: '/^fpr/{print $10; exit}'); \
    [ "$actual" = "$CLAUDE_CODE_KEY_FPR" ] || { echo "claude-code key fingerprint mismatch: $actual" >&2; exit 1; }; \
    echo "deb [signed-by=/etc/apt/keyrings/claude-code.asc] https://downloads.claude.ai/claude-code/apt/${CLAUDE_CODE_SUITE} ${CLAUDE_CODE_SUITE} main" \
      > /etc/apt/sources.list.d/claude-code.list; \
    apt-get update && apt-get install -y --no-install-recommends claude-code && rm -rf /var/lib/apt/lists/*
# A self-updater under a read-only root is a confusing crash, not an update.
ENV CLAUDE_CODE_DISABLE_AUTOUPDATER=1 \
    DISABLE_AUTOUPDATER=1 \
    DO_NOT_TRACK=1

# Everything this image adds to the filesystem lives under rootfs/, laid out at
# the path it lands on. Nothing here enumerates a filename: a new script is a
# new file in rootfs/usr/local/bin/ and nothing else to remember. The previous
# spelling listed every script twice -- once to COPY and once to chmod -- and a
# script that made the first list but not the second installed fine, at the
# right path, and would not run.
#
# Two copies rather than one because the modes differ and they matter in
# opposite directions: a script that is not executable does not run, and sudo
# refuses to read a drop-in that is group- or world-writable. --chmod also
# makes the modes independent of the checkout, which git cannot express (it
# records only 0755 vs 0644, never 0440) and a zip download loses entirely.
#
# --chmod needs BuildKit, which is the default from Docker 23. There is
# deliberately no `# syntax=` line pinning a frontend: that would pull an image
# from Docker Hub at build time, and this file goes out of its way not to add
# trust anchors (see the Kata digests above).
COPY --chmod=0755 .agentbox/rootfs/usr/local/bin/ /usr/local/bin/

# sudo itself is installed by agentbox's generated layer when
# [security.vm].guest_root is "allow" -- it is the only way an agent inside the
# box reaches root. This is just the environment carry-over; the file explains
# why it is needed.
COPY --chmod=0440 .agentbox/rootfs/etc/sudoers.d/ /etc/sudoers.d/

# The box image contract. agentbox composes nothing on top of this image -- it
# runs what [image].ref names, verbatim -- so the things it needs of any image
# are done here, exactly as they are in the agentbox.dockerfile `agentbox init`
# writes for an ordinary project. See internal/image/image.go: BoxImageContract.
#
# `make dev-image` passes AGENTBOX_UID, AGENTBOX_GID and AGENTBOX_GUEST_ROOT,
# which is what a project building its own image with [image].ref has to do:
# with the defaults below the box would run as the wrong uid and have no sudo,
# and the rig needs both.
ARG AGENTBOX_UID=1000
ARG AGENTBOX_GID=1000
ARG AGENTBOX_GUEST_ROOT=deny

RUN set -eu; \
    existing=$(getent passwd "$AGENTBOX_UID" | cut -d: -f1 || true); \
    if [ -n "$existing" ] && [ "$existing" != agent ]; then userdel -r "$existing" 2>/dev/null || userdel "$existing"; fi; \
    getent group "$AGENTBOX_GID" >/dev/null || groupadd -g "$AGENTBOX_GID" agent; \
    useradd -m -u "$AGENTBOX_UID" -g "$AGENTBOX_GID" -s /bin/bash agent

RUN set -eu; \
    if [ "$AGENTBOX_GUEST_ROOT" = allow ]; then \
      apt-get update && apt-get install -y --no-install-recommends sudo && rm -rf /var/lib/apt/lists/*; \
      echo 'agent ALL=(ALL) NOPASSWD:ALL' > /etc/sudoers.d/agent; \
    else \
      apt-get purge -y sudo 2>/dev/null || true; \
    fi

RUN git config --system --add safe.directory '*'

# Setuid strip, last, with sudo's bit restored where guest root was asked for:
# a stripped sudo is installed, on PATH and inert, and this rig cannot start its
# nested engine without one. The build proves it works rather than assuming it.
RUN set -eu; \
    find / -xdev -perm /6000 -type f -exec chmod a-s {} + 2>/dev/null || true; \
    if [ "$AGENTBOX_GUEST_ROOT" = allow ]; then \
      bin=$(readlink -f "$(command -v sudo)"); \
      chown root:root "$bin"; chmod u+s "$bin"; \
      su agent -s /bin/sh -c 'sudo -n true' \
        || { echo "agentbox dev image: sudo does not work after the setuid strip" >&2; exit 1; }; \
    fi

# Marks a box as this rig, for the scripts and for anyone reading `env`.
ENV AGENTBOX_DEV_RIG=1

USER agent
WORKDIR /home/agent
CMD ["bash", "-l"]

# The engine comes up with the box, so `agentbox claude` is the whole command
# and there is no setup step to forget. This works by fitting into a gap
# agentbox leaves rather than by overriding anything it does:
#
#   - agentbox sets no ENTRYPOINT of its own on any image, so this one is what
#     runs;
#   - agentbox passes `sleep infinity` as the container's *command*
#     (internal/backend/vm.go), so it arrives here as "$@" and is exec'd, which
#     leaves the box's pid 1 exactly what it was before;
#   - sudo is NOPASSWD for the agent user under guest_root = "allow", so the
#     script can reach root from the image's unprivileged USER.
#
# All three are load-bearing. If a future agentbox sets its own ENTRYPOINT, or
# passes `sleep infinity` via --entrypoint, this stops running and the only
# symptom is an engine that is not there -- which is what agentbox-dev-doctor
# checks for by name.
ENTRYPOINT ["/usr/local/bin/agentbox-dev-init"]

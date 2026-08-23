# Configuration examples

Copy-paste starting points. Every key here is documented in
[configuration.md](configuration.md) / `agentbox.toml(5)`; this file is
about *shapes* of real projects, not the schema.

**These are fragments, not whole files.** agentbox has no defaults, so a
complete `agentbox.toml` sets every required key — `agentbox init` writes one.
Each example below shows only the keys that stack changes; merge them into what
init wrote. A config missing a required key exits 78 and names every key that
is missing.

Check what any of them actually resolves to with:

```console
$ agentbox config --origin      # every key, and the layer that set it
$ agentbox --dry-run --json     # the full plan: masks, egress, backend, image
```

## Contents

- [Minimal starter](#minimal-starter)
- [Node / TypeScript web app](#node--typescript-web-app)
- [Python data project](#python-data-project)
- [Go service](#go-service)
- [.NET project](#net-project)
- [Air-gapped / offline](#air-gapped--offline)
- [Hardened VM tier](#hardened-vm-tier)
- [Private registry](#private-registry)
- [Prebuilt or custom image](#prebuilt-or-custom-image)
- [Parallel boxes](#parallel-boxes)
- [User-global config](#user-global-config)
- [Matching `.agentignore` files](#matching-agentignore-files)

## Minimal starter

What `agentbox init` scaffolds: a Dockerfile the project owns, and
default-deny egress with the agent's own endpoints and GitHub.

```toml
version = 1

[image]
dockerfile = "agentbox.dockerfile"

[network]
mode    = "proxy"
allow = ["api.anthropic.com", "github.com"]

[security]
min_isolation = "container"
```

The scaffolded `agentbox.dockerfile` is the baseline agentbox would have built
anyway — a shell, `git`, and an `agent` user — with the reasons written in. It
installs no agent, because agentbox does not know which one you use. Add it:

```dockerfile
# in agentbox.dockerfile, before the setuid strip
RUN set -eu; \
    install -d -m 0755 /etc/apt/keyrings; \
    curl -fsSL https://downloads.claude.ai/keys/claude-code.asc \
      -o /etc/apt/keyrings/claude-code.asc; \
    fpr=$(gpg --show-keys --with-colons /etc/apt/keyrings/claude-code.asc | awk -F: '/^fpr/{print $10; exit}'); \
    [ "$fpr" = 31DDDE24DDFAB679F42D7BD2BAA929FF1A7ECACE ] || exit 1; \
    echo "deb [signed-by=/etc/apt/keyrings/claude-code.asc] https://downloads.claude.ai/claude-code/apt/stable stable main" \
      > /etc/apt/sources.list.d/claude-code.list; \
    apt-get update && apt-get install -y --no-install-recommends claude-code \
    && rm -rf /var/lib/apt/lists/*
```

That needs `gnupg`, which the baseline package list does not carry — add it to
the `apt-get install` line above it. Then `agentbox --recreate --rebuild`.

`[network].allow` is the other half: it names the endpoints the agent may
reach, and installs nothing. agentbox ships no curated lists — start with the
allowlist empty, run the agent once, and read `agentbox logs --denied`, which
names every host that was refused. Using a different agent? Install that one
and allow its endpoints; nothing in agentbox is specific to either.

## Node / TypeScript web app

```dockerfile
# agentbox.dockerfile
RUN set -eu; \
    curl -fsSL https://deb.nodesource.com/gpgkey/nodesource-repo.gpg.key -o /tmp/ns.key; \
    fpr=$(gpg --show-keys --with-colons /tmp/ns.key | awk -F: '/^fpr/{print $10; exit}'); \
    [ "$fpr" = 6F71F525282841EEDAF851B42F59B5F99B1BE0B4 ] || exit 1; \
    gpg --dearmor < /tmp/ns.key > /usr/share/keyrings/nodesource.gpg; \
    echo "deb [signed-by=/usr/share/keyrings/nodesource.gpg] https://deb.nodesource.com/node_24.x nodistro main" \
      > /etc/apt/sources.list.d/nodesource.list; \
    apt-get update && apt-get install -y --no-install-recommends nodejs \
    && rm -rf /var/lib/apt/lists/*
ENV NPM_CONFIG_PREFIX=/opt/npm-global PATH=/opt/npm-global/bin:$PATH
```

`NPM_CONFIG_PREFIX` under `/opt`, not `/home/agent`: the home directory is a
persistent volume that shadows the image, so a global install into it
disappears the first time the box starts.

```toml
version = 1

[image]
dockerfile = "agentbox.dockerfile"

[network]
mode    = "proxy"
allow = [
    "api.anthropic.com",
    "github.com",
    "registry.npmjs.org",
    "registry.company.example",
]

[resources]
memory = "8g"
cpus   = 4

[security]
min_isolation = "container"
```

Note the trap in [`configuration.md`](configuration.md#mask-patterns-agentignore):
do **not** mask `node_modules/` under `mask_mode = "view"`. A masked
directory is a small writable ramdisk there, and the first `npm install`
fills it. Under `filter` mode a masked directory simply does not exist, so
the failure is different but still unhelpful — there is no reason to mask it
either way.

## Python data project

```dockerfile
# agentbox.dockerfile — uv owns the interpreter; no distro python beside it,
# so a broken install is a missing command rather than a silent downgrade to
# whatever version the distro ships.
RUN set -eu; \
    curl -fsSL https://astral.sh/uv/install.sh -o /tmp/uv.sh; \
    env UV_INSTALL_DIR=/usr/local/bin INSTALLER_NO_MODIFY_PATH=1 sh /tmp/uv.sh; \
    env UV_PYTHON_INSTALL_DIR=/opt/uv/python UV_PYTHON_BIN_DIR=/usr/local/bin \
      uv python install --default 3.13; \
    chmod -R a+rX /opt/uv; \
    python3 --version | grep -q '^Python 3\.13\.'
ENV UV_PYTHON_INSTALL_DIR=/opt/uv/python UV_CACHE_DIR=/opt/uv/cache
```

The last line of the `RUN` asserts the interpreter that answers `python3` is
the one you asked for. Without it a dependency dragging in the distro python
is a silent version change.

```toml
version = 1

[image]
dockerfile = "agentbox.dockerfile"

[network]
mode    = "proxy"
allow   = ["api.anthropic.com", "github.com", "pypi.org", "files.pythonhosted.org"]

[resources]
memory = "16g"          # notebooks and dataframes are hungry
cpus   = 8
```

## Go service

```dockerfile
# agentbox.dockerfile — keep the version in step with go.mod's `go` directive
RUN set -eu; \
    v=1.26.5; arch=$(dpkg --print-architecture); \
    curl -fsSL "https://dl.google.com/go/go${v}.linux-${arch}.tar.gz" -o /tmp/go.tgz; \
    curl -fsSL "https://dl.google.com/go/go${v}.linux-${arch}.tar.gz.sha256" -o /tmp/go.sha; \
    echo "$(cat /tmp/go.sha)  /tmp/go.tgz" | sha256sum -c -; \
    tar -C /usr/local -xzf /tmp/go.tgz && rm /tmp/go.tgz
ENV PATH=/usr/local/go/bin:$PATH GOTOOLCHAIN=local
```

```toml
version = 1

[image]
dockerfile = "agentbox.dockerfile"

[network]
mode    = "proxy"
allow   = ["api.anthropic.com", "github.com", "proxy.golang.org", "sum.golang.org"]

[security]
min_isolation = "container"
```

`GOTOOLCHAIN=local` is worth setting: a `go` directive newer than the
installed toolchain then fails loudly instead of silently downloading a
different compiler through the proxy.

## .NET project

```dockerfile
# agentbox.dockerfile — the distro archive, not packages.microsoft.com, which
# ships no SDK for Ubuntu >= 22.04 and would add a trust anchor for nothing.
RUN apt-get update \
    && apt-get install -y --no-install-recommends dotnet-sdk-10.0 \
    && rm -rf /var/lib/apt/lists/*
ENV DOTNET_CLI_TELEMETRY_OPTOUT=1 DOTNET_NOLOGO=1 \
    NUGET_PACKAGES=/opt/nuget/packages
```

```toml
version = 1

[image]
dockerfile = "agentbox.dockerfile"

[network]
mode    = "proxy"
allow   = ["api.anthropic.com", "github.com", "api.nuget.org"]
```

## Air-gapped / offline

No egress path exists at all: the box network is `--internal`, and no proxy
is created. Use a prebuilt image so nothing needs fetching at build time.

```toml
version = 1

[image]
ref = "registry.internal.example/agentbox/base:2026-06"

[network]
mode = "off"

[security]
min_isolation = "vm"
```

`agentbox rm` will not delete that image: it is pinned with `[image].ref`, so
agentbox did not build it and does not reclaim it.

## Hardened VM tier

Everything the vm tier can be asked to tighten.

```toml
version = 1

[security]
min_isolation = "vm"
mask_mode     = "filter"   # lookup-time filtering; hides files created later

[security.vm]
guest_root     = "deny"
nested_docker  = false
memory_backing = "prealloc"

[workspace]
readonly = false           # set true for review-only boxes

[network]
mode    = "proxy"
allow   = ["api.anthropic.com", "github.com"]
audit   = true
```

`mask_mode = "filter"` requires the vm tier, `/dev/fuse`, and a mount route
(agentbox as root, or setuid `fusermount3` with `user_allow_other`). If it
cannot be delivered, this is an **error** — never a quiet fallback to
`view`. Use `"auto"` if you would rather have the fallback, which then warns
and names the reason.

## Private registry

```toml
version = 1

[image]
dockerfile = "agentbox.dockerfile"   # its FROM names the internal mirror

[network]
mode    = "proxy"
allow   = [
    "api.anthropic.com",
    "registry.internal.example",
    "artifacts.internal.example",
]

[image.build_args]
NPM_CONFIG_REGISTRY = "https://artifacts.internal.example/npm/"
```

If the registry needs a credential, keep it out of the tree and forward it
by name:

```toml
[variables.passthrough]
names = ["NPM_TOKEN"]
```

## Prebuilt or custom image

Three mutually exclusive strategies, highest precedence first.

**A prebuilt image, used verbatim.** agentbox builds nothing and reclaims
nothing: `agentbox rm` never deletes an image you pinned.

```toml
version = 1

[image]
ref = "ghcr.io/me/agentbox-base:2026-06"
```

Use this for an image whose build needs a real context — anything with a
`COPY` — since agentbox builds a Dockerfile with only itself as the context.
Build it in CI, push it, and pin the tag.

**A Dockerfile you own, built as-is** — what `agentbox init` sets up. A
relative path resolves against the directory of the config file that set it,
so a shared baseline beside your user config works from every project. The
tag is a digest of the file's contents: edit it and the next invocation
rebuilds.

```toml
version = 1

[image]
dockerfile = "docker/agentbox.dockerfile"

[image.build_args]
VARIANT = "full"
```

The image must provide a user named `agent` matching your uid/gid; agentbox
passes `AGENTBOX_UID` and `AGENTBOX_GID` as build args for exactly this, and
`AGENTBOX_GUEST_ROOT=allow` when the vm tier grants guest root.

**Neither** is an error. agentbox does not choose an image for a project that
did not name one:

```console
$ agentbox up
agentbox: [image]: this project does not say what image its box runs.
  agentbox does not choose one: an image nobody wrote down is a box nobody reviewed.
  Set exactly one of:
    [image] dockerfile = "agentbox.dockerfile"   # a file you own, built as-is
    [image] ref        = "ghcr.io/you/box:tag"   # an image you built elsewhere
  `agentbox init` writes an agentbox.dockerfile to start from.
```

## Parallel boxes

There is no configuration for this, and that is the point. A box is
identified by its workspace root, so a second root is a second box:

```console
$ git worktree add ../myapp-feature feature/thing
$ cd ../myapp-feature
$ agentbox claude
```

That box has its own container, its own network, its own persistent home,
its own mask view, and — because it is a git worktree — its own branch and
its own checkout. Nothing is shared, and nothing had to be configured.

The committed `agentbox.toml` comes along with the worktree, so both boxes
get the same policy without duplication.

## User-global config

`$XDG_CONFIG_HOME/agentbox/config.toml` (default
`~/.config/agentbox/config.toml`) applies to every project. It sits *below*
the workspace layer, so a project can override it — and agentbox warns on
every invocation when a project overrides one of these in the loosening
direction.

```toml
# ~/.config/agentbox/config.toml
[security]
min_isolation = "vm"        # my machine has KVM; hold the line by default

[network]
allow = ["api.anthropic.com"]   # every project may reach the agent's API

[resources]
memory = "16g"

[variables.passthrough]
names = ["GH_TOKEN"]
```

A user-global `.agentignore` lives beside it at
`$XDG_CONFIG_HOME/agentbox/agentignore` and applies to every project — the
right place for patterns like `*.pem` that you never want visible anywhere.

## Matching `.agentignore` files

gitignore syntax, matched by the same engine and differentially tested
against `git check-ignore`.

```gitignore
# secrets
.env
.env.*
!.env.example
*.pem
*.key
id_rsa
id_ed25519
credentials.json
secrets/

# local state that isn't the agent's business
.terraform/
*.tfstate
*.tfstate.backup
```

Two rules worth internalizing:

- **Do not mask `.git/`.** It costs diff, commit and history for almost no
  gain, which is why the scaffolded file leaves it out.
- **Do not mask build directories** (`node_modules/`, `.venv/`, `obj/`,
  `target/`). Under `view` mode they become small ramdisks that fill; under
  `filter` mode they vanish and the build fails differently. Neither is what
  you want.

Confirm what actually got masked before trusting it:

```console
$ agentbox --dry-run --json | jq '.masks.entries[].path'
```

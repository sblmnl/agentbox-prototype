# Configuration reference

`agentbox.toml` is the project's declarative configuration: committed,
reviewable, and statically validated. This document is the full reference;
`agentbox.toml(5)` is the same material as a man page.

## Nothing is assumed

agentbox has no defaults. There is no compiled-in layer of values it applies
when a project does not say otherwise: every setting it acts on comes from a
file you own or a flag you typed, and a required setting that is missing is an
error naming the key.

That is a deliberate trade of convenience for legibility. A default is a
decision about someone else's machine — how much memory a box may take, whether
its root filesystem is writable, what its agent may reach — made by this
program, invisible in their config, and changeable by a release they did not
read. `agentbox init` writes a complete `agentbox.toml` once; from then on the
file is the whole story.

An incomplete configuration exits **78** and lists every missing key at once:

```console
$ agentbox status
agentbox: configuration is incomplete: 26 required key(s) are not set in any configuration file
  agentbox assumes no defaults -- every value it acts on has to be stated in a
  file you own, so that the config is the whole story.

  missing:
    box.default_command
    ...
  fix: `agentbox init` writes a complete agentbox.toml (and the image and mask
       files that go with it); agentbox.toml(5) documents every key.
```

Keys whose absence means "nothing" rather than "some value" are not required:
an absent `[network].allow` is an empty allowlist, an absent `[image].build_args`
is no build args. An empty set cannot grow behind your back; a default can.

`[image]` is required in a different shape: exactly one of `ref` or
`dockerfile`, because a box needs an image and agentbox will not choose one.

## Layers

Three layers, merged lowest to highest — and every one of them is something you
wrote:

| # | Layer | Location |
|---|---|---|
| 1 | user | `$XDG_CONFIG_HOME/agentbox/config.toml` (default `~/.config/agentbox/config.toml`) |
| 2 | workspace | `agentbox.toml` or `.agentbox.toml` in the workspace root |
| 3 | flags | command line |

There is deliberately no system layer, no environment-variable layer, and no
profile layer. Each was one more place a value could come from that nobody
thought to look at; three layers is the whole story, and
`agentbox config --origin` attributes every key to the one that set it.

A required key may be satisfied by any of them, including a flag: `--network
off` supplies `network.mode` for that invocation, because a flag is as explicit
as a file — someone typed it.

`-c FILE` replaces the workspace layer with a file of your choosing.

### Merge semantics

Scalars replace. Tables merge key-wise, so a higher layer setting one key
does not discard its siblings. Arrays **append**, with two escapes:

```toml
allow = ["!reset", "github.com"] # discard everything inherited, then add
allow = ["!registry.npmjs.org"]  # remove an inherited entry
```

### When the workspace layer weakens something

A workspace config is written by whoever wrote the repository, not by the
person about to run an agent in it, and it outranks the user layer. agentbox
lets it win and then says so: any workspace value that *loosens* a ranked
security key relative to a lower layer produces a warning on **every**
invocation, naming the key, both values, and the file.

Ranked keys, loosest value first:

| Key | Order |
|---|---|
| `security.min_isolation` | `container` → `vm` |
| `network.mode` | `open` → `proxy` → `off` |
| `security.mask_mode` | `view` → `auto` → `filter` |
| `network.audit` | `false` → `true` |
| `workspace.readonly` | `false` → `true` |
| `security.container.read_only_root` | `false` → `true` |
| `security.container.no_new_privileges` | `false` → `true` |
| `security.vm.guest_root` | `allow` → `deny` |
| `security.vm.nested_docker` | `true` → `false` |

Tightening is silent — a project asking for a stronger box is a project
config doing its job. A flag both overrides the workspace value and clears
the warning, because a flag is typed by the person at the prompt. Only
`security.min_isolation` and `network.mode` have such a flag
(`--min-isolation`, `--network`); for the rest the warning names no flag,
because `--config` replaces the whole workspace layer rather than one key.

`network.allow` is **not** ranked: declaring the registries a project needs is
the ordinary case for a project config. Use `agentbox config --origin` to see
where any domain came from.

Two settings are disclosed on **every** invocation whichever layer set them,
because their consequences are the least visible from outside the box:
`security.vm.nested_docker = true` (the box gets every capability inside the
guest) and a non-empty `security.container.cap_add`. With no defaults layer
there is no baseline to call them a *reduction* from, so they are simply always
said out loud.

## Full schema

Every key below is the complete set. Unknown keys are a **hard error**
(exit 78) on every machine — a silently ignored key is a security bug.

```toml
version = 1                      # required; only 1 is supported

[box]
default_command = ["bash", "-l"] # what bare `agentbox` runs

[workspace]
mount    = "/workspace"          # where the tree appears in the box
readonly = false

[image]                          # exactly one of ref or dockerfile is required
#   ref        — a prebuilt OCI image, used verbatim; agentbox builds nothing
#   dockerfile — a Dockerfile you own, built as-is; `agentbox init` writes one
# ref        = "ghcr.io/me/box:2026-06"
dockerfile   = "agentbox.dockerfile"  # relative to this config file's directory
# [image.build_args]             # passed to the build as --build-arg
#
# There is no [toolchains], no [agents] and no base to layer onto: what a box
# contains — a language runtime, a package manager, the agent itself — is a
# Dockerfile question, and the Dockerfile is yours.

[network]
mode    = "proxy"                # off | proxy | open
allow   = []                     # every domain this box may reach; nothing implied
deny    = []                     # evaluated first, always wins
audit   = true

[network.proxy]
read_timeout    = "1h"           # streamed model responses must not be cut off
request_timeout = "5m"

[resources]
memory     = "8g"
cpus       = 4
pids       = 4096
tmpfs_size = "4g"
nofile     = 65536

# ---- security: neutral keys only ----
[security]
min_isolation = "container"      # container | vm
# backend     = "container"      # pin a backend; never selected below the floor
mask_mode     = "auto"           # auto | view | filter

# ---- security: container tier ----
[security.container]
read_only_root    = true
no_new_privileges = true
cap_drop          = ["ALL"]
cap_add           = []           # non-empty warns: it weakens the boundary
userns            = "auto"       # auto | keep-id | host | off
seccomp           = "default"    # default, or a path to a stricter profile

# ---- security: vm tier ----
[security.vm]
guest_root     = "allow"         # allow | deny
nested_docker  = false
memory_backing = "balloon"       # balloon | prealloc

[masking]
ignore_files   = [".agentignore"]
tmpfs_size     = "1m"
files_readonly = true

[variables]                      # environment variables set in the box
# FOO = "bar"
[variables.passthrough]
names = []                       # host variables to forward by name
```

## Notes on specific keys

### Customizing the image

The image a box runs is the project's, not agentbox's. agentbox installs no
toolchain and no agent: every installer it used to ship assumed a base image,
a package manager and an upstream layout that the next project or the next
release changed, and a config key that quietly stopped working is worse than
no key at all.

Three mutually exclusive strategies, highest precedence first:

1. **`[image].ref`** — a prebuilt OCI image used verbatim. agentbox builds
   nothing and reclaims nothing: `agentbox rm` never deletes an image you
   pinned this way. It warns if you set both `ref` and `dockerfile`.
2. **`[image].dockerfile`** — a Dockerfile you own, built as-is, and the
   ordinary case: `agentbox init` writes `agentbox.dockerfile` and points the
   scaffolded config at it. The tag is a digest of the file's *contents*, so
   editing it rebuilds on the next invocation and two projects with identical
   files share one image. A relative path resolves against the directory of
   the config file that set it, so a baseline kept beside your user config
   resolves the same way from every project. The build context contains only
   the Dockerfile, so it must be self-contained: install via `RUN`, not `COPY`
   from the host — for a build that needs a context, build the image yourself
   and name it with `ref`.
**Neither is an error.** A project that names no image is refused, naming both
ways to fix it. There is no third strategy and no fallback: agentbox composing
an image would mean deciding what goes in someone's box, and the last version
of that decision was a list of toolchain installers that only worked on the
base images agentbox happened to know.

#### What agentbox asks of an image

Whatever you point it at, three things, and nothing about what language or
agent is in it:

- **A user named `agent`** at the uid/gid of the `AGENTBOX_UID` and
  `AGENTBOX_GID` build args, which agentbox passes on every build, with home
  `/home/agent`. The box runs as that user against a workspace bind-mounted
  from the host, so a mismatched uid makes the checkout unwritable.
- **Nothing you need kept under `/home/agent`.** That path is a persistent
  volume at run time: it outlives the box and shadows whatever the image put
  there. Install into `/opt` or `/usr/local`.
- **Whatever the agent needs on `PATH`.** A missing command is reported as
  such, naming the image the box was built from.

Under the vm tier with `[security.vm].guest_root = "allow"`, agentbox also
passes `AGENTBOX_GUEST_ROOT=allow`; the scaffolded baseline uses it to decide
whether `sudo` is installed. An image that ignores the arg simply has whatever
`sudo` it shipped with.

#### Migrating a config that still has `[toolchains]` or `[agents]`

Both tables are gone, along with `[security].strip_setuid`, and all three are
hard errors naming what replaces them — a key that parses and installs nothing
is a box quietly missing its toolchain, which is worse than a refusal.

```console
$ agentbox init          # writes agentbox.dockerfile even when the config is broken
$ $EDITOR agentbox.dockerfile
```

`init` loads no configuration at all, which is why it still runs when yours is
missing or no longer valid, and it never overwrites a file you already have. Add the toolchain and the agent to the Dockerfile
it wrote (the [examples](configuration-examples.md) carry recipes for Node,
Python, Go and .NET), point `[image].dockerfile` at it, and delete the dead
tables. `agentbox --recreate --rebuild` then replaces the box.

### `security.min_isolation`

The weakest tier the project accepts. If no available backend meets it,
agentbox exits **69** naming what is missing rather than running somewhere
weaker.

`--min-isolation` may raise the floor for one invocation but never lower it.
Lowering requires `--force-isolation TIER`, which is recorded in the box's
metadata and warned about on **every** subsequent invocation.

### `security.mask_mode`

| Mode | Behavior |
|---|---|
| `view` | Masks are materialized as mounts when the box is created. Files matching later do not become masked until the box is recreated. |
| `filter` | Patterns are evaluated at lookup time by agentbox's own FUSE share, so a secret created *after* the box starts is hidden immediately. vm tier only. |
| `auto` | `filter` where it can be delivered, otherwise `view` **with a warning naming the reason**. |

`filter` needs the vm tier, `/dev/fuse`, and a mount route: agentbox running
as root, or setuid `fusermount3` with `user_allow_other` in `/etc/fuse.conf`.
Requesting `filter` where it cannot be delivered is a configuration error,
never a silent downgrade to `view`.

### `network.mode`

| Mode | Behavior |
|---|---|
| `off` | No egress path exists. The box network is `--internal`, so there is no route off the bridge and no proxy. |
| `proxy` | Default deny. The box has no route out; the only path is a squid sidecar enforcing the allowlist, with an audit trail. |
| `open` | Ordinary network access. The allowlist and audit trail do not apply, and agentbox warns on every invocation. |

Under `proxy`, the guest needs no DNS resolver of its own — the proxy
resolves on its behalf, which also denies the box a DNS side channel.

### `network.allow`

Every domain the box may reach, and nothing else. There are no curated bundles
and no implied entries: agentbox does not know what your tools talk to, and a
list it shipped would grant egress your project never wrote down — the entries
that aged worst were the wildcards (one release put `.blob.core.windows.net`,
which is every Azure storage account there is, in a bundle named `nuget`).

The way to build the list is to start empty and read the refusals:

```console
$ agentbox logs --denied
1761... 172.20.0.3 TCP_DENIED/403 CONNECT registry.npmjs.org:443
```

A leading dot matches a domain and its subdomains (`.internal.example`); a bare
entry matches exactly. Prefer exact names — see
[security.md](security.md#what-the-allowlist-does-not-do) for why a wildcard on
shared infrastructure reaches more than it looks like it does. IP literals and
CIDR ranges are rejected rather than silently ignored.

`deny` is evaluated first and always wins, which is how you carve a hole out of
a wildcard you cannot avoid.

An allowed domain is allowed for HTTP and for `CONNECT` to port 443, and for
nothing else: the generated proxy configuration carries an explicit
`http_access deny CONNECT !SSL_ports`. Allowing `github.com` does not permit
`CONNECT github.com:22`.

### `network.audit`

`true` writes one line per request, refusals included, which is what `agentbox
logs --denied` reads. `false` removes the request log from the generated proxy
configuration entirely — the allowlist is still enforced, but there is no
record of what the box reached or was refused, and `logs --denied` then has
nothing to show. It is a reduction of an enforced property, so it is warned
about on every invocation, whichever layer asked for it.

### Backend-scoped keys

Keys under `[security.container]` and `[security.vm]` are validated
**statically on every machine**, whether or not that backend is in use.
Putting `cap_drop` under `[security.vm]`, or `nested_docker` under
`[security.container]`, is an error naming where the key belongs. This is
deliberate: a config that is only wrong on someone else's laptop is worse
than one that is wrong everywhere.

They reach the engine only under the tier that owns them — a container box
never reads `[security.vm]`, and a vm box never reads `[security.container]`.

### `[security.container]`

| Key | Effect |
|---|---|
| `read_only_root = true` | the box is created `--read-only`; `false` leaves the image's filesystem writable |
| `no_new_privileges = true` | `--security-opt no-new-privileges` |
| `cap_drop = ["ALL"]` | one `--cap-drop` per entry, applied first |
| `cap_add = []` | one `--cap-add` per entry, applied after the drops; non-empty warns on every invocation |
| `userns` | see below |
| `seccomp` | `"default"` uses the engine's own profile and passes nothing; anything else is a path to a profile the project ships, checked for readability before the box is created. `"unconfined"` is [refused](security.md#universal-refusals): unfiltered syscalls make the rest of this table decorative, so the key exists to tighten, not to loosen |

`userns` is engine-aware, because the mapping that matters only exists under
one of them:

| Value | Docker | Podman |
|---|---|---|
| `auto` | nothing (Docker does not remap unless the daemon is configured to) | `--userns=keep-id`, mapping the invoking user |
| `keep-id` | **error**: Docker has no equivalent, and a silently dropped mapping is an unwritable workspace | `--userns=keep-id` |
| `host` | `--userns=host` | `--userns=host` |
| `off` | nothing — the engine default, untouched | nothing |

Under rootless Podman, `auto` (or `keep-id`) is what makes the bind-mounted
workspace writable from inside the box; `off` there gives a checkout the box
cannot write to.

### Mask patterns (`.agentignore`)

gitignore syntax, matched by the same engine and differentially tested
against `git check-ignore`. Patterns come from `$XDG_CONFIG_HOME/agentbox/agentignore`
and every file named in `[masking].ignore_files`, in that order.

A masked file is not readable from the box, and writes to it never reach the
host. Under `filter` mode a masked path does not appear in directory
listings at all.

`.git` is deliberately absent from the scaffolded patterns: masking it would
break every tool the agent needs.

`--no-mask` disables masking for one invocation and warns loudly. There is
no configuration key for it: turning masking off should require saying so at
the prompt, every time.

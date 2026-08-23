# The development rig

The box you develop agentbox in.

It is a development environment first: it is where you edit, build, run
`make all` and read the man pages. What makes it particular is that it can also
*fully test* the software, which an ordinary box cannot. Most of agentbox is
covered by `go test ./...`, but the half that matters most is not — the parts
that only run when there is a container engine, a Kata runtime, a mount
namespace you may write to, and a `/dev/fuse` to serve. Those are exactly the
parts a box denies you, which is why the suites that exercise them are excluded
from the default test run and gated behind CI jobs.

This directory builds a base image carrying all of them, so an agent working
inside a box can create **nested** boxes and drive agentbox end to end against
a real engine instead of a fake one. Anything the rig lacks is not just a gap
in coverage; it is a claim you cannot check before saying the work is done.

| file | what it is |
| --- | --- |
| `rootfs/` | everything installed *into* the image, at the path it lands on |

The Dockerfile itself is not in here: it is `../agentbox.dockerfile`, at the
repository root, because that is the name every agentbox project uses for the
image it owns and this project is not an exception.

There is no config file in here. The rig is `../agentbox.toml` and nothing
else — see below for why a second one is worse than no second one.

The build context is the repository root (`make dev-image` is
`docker build -f agentbox.dockerfile .`), so nothing in here runs on your
machine. `rootfs/` is the image payload,
mirroring its destination:

| file | runs where |
| --- | --- |
| `rootfs/usr/local/bin/agentbox-dev-init` | the box's entrypoint — starts the engine, then hands off |
| `rootfs/usr/local/bin/agentbox-dev-up` | brings the nested engine up; idempotent, rerunnable |
| `rootfs/usr/local/bin/agentbox-dev-doctor` | reports what this box can and cannot test |
| `rootfs/usr/local/bin/agentbox-dev-smoke` | drives real nested boxes through agentbox's contract |
| `rootfs/etc/sudoers.d/20-agentbox-dev-env` | keeps the proxy variables across `sudo` |

The layout is what installs them: `agentbox.dockerfile` copies whole directories and
names no individual file, so adding a script means adding a file and nothing
else. It also keeps generated content out of `RUN` blocks — the sudoers
drop-in is a file you can read and lint rather than a shell-quoted heredoc.

**One filename is forbidden here: `agentbox.toml`.** Workspace detection walks
*up* from the current directory looking for exactly that name, so a file called
`agentbox.toml` in `.agentbox/` would make `.agentbox/` its own workspace root for anyone
who ran agentbox from inside it — a second box, silently, with a different mask
set. Config that belongs to this directory needs a different name, or it does
not belong in a file at all.

## Using it

The rig is this repository's default box, so there is no `-c` to remember and
no setup step inside it:

```console
$ make dev-image            # on the host, once (~5 min)
$ agentbox claude           # or `agentbox shell`, or any command
```

The nested engine comes up with the box. `agentbox-dev-init` is the base
image's `ENTRYPOINT`, so it runs on every box **start** — which is the right
granularity, because nothing it sets up survives a stop. There is nothing to
remember and nothing to forget.

Inside the box:

```console
$ agentbox-dev-doctor       # what works here, and why anything does not
$ agentbox-dev-smoke        # nested boxes, both tiers, checked end to end
$ agentbox-dev-up --wait    # block until the engine is up (see below)
```

`make dev-image` is not optional and is not run for you. Nothing publishes
`agentbox-devbase:1`, so without it the box's own build fails trying to pull
the tag from a registry.

### When the engine is not there yet

`docker start` returns once the entrypoint is *running*, not once it has
finished, so a command can land in the box while dockerd is still coming up.
`agentbox-dev-up --wait` blocks until it is ready; put it in front of anything
that needs the engine and cannot tolerate a few seconds of not-yet.

The start is deliberately **best-effort**. An entrypoint that exits is a box
that does not start at all — and `agentbox claude` with it — so a failed engine
degrades the rig rather than destroying it. That means failure is quiet by
design at the point it happens, and loud everywhere afterwards:
`agentbox-dev-doctor` reports it, and the entrypoint's own output is in
`agentbox logs` on the host. `sudo agentbox-dev-up` reruns it in the
foreground when you want to watch it fail properly.

### Changing the rig itself

`make dev-image` runs on the **host**. The engine inside the box builds into
the *nested* image store, and the box you are sitting in was created by the
host's engine — so a box cannot rebuild its own base. Edits to
`agentbox.dockerfile` or to anything under `rootfs/` need, from the host:

```console
$ make dev-image && agentbox --recreate
```

This is the one workflow that cannot be driven from inside the rig.

Wanting a second box at the same time — a strict one to sanity-check the
shipped defaults against, say — is the same question agentbox answers for every
project: a second box needs a second workspace root. `git worktree add
../agentbox-strict` costs one command, and that root can carry whatever config
you like.

## What the image carries

- **Docker** (`docker.io`, the distro package — no third-party apt repo and no
  new trust anchor) plus the kernel-adjacent tooling a nested daemon needs:
  iptables, kmod, e2fsprogs, fuse3.
- **Kata Containers**, from the upstream static release, pinned by version and
  verified against GitHub's published sha256 for the release asset. The
  tarball carries the matched set the vm tier needs: the shim, qemu,
  virtiofsd, the guest kernel and the guest rootfs. Hypervisors the vm tier
  never selects and the confidential-computing artifacts are pruned.
- `/etc/kata-containers/configuration.toml`, with `enable_annotations`
  extended so `[security.vm].memory_backing = "prealloc"` is reachable —
  Kata rejects annotations the configuration has not opted into, and agentbox
  asks for that one with an annotation.
- The repository's own tooling: `make`, `mandoc` (for `make man-lint`), `git`
  (the ignore-matcher conformance suite shells out to `git check-ignore`), and
  `jq`.
- **The Go toolchain**, pinned by version and verified against a digest pinned
  here rather than fetched beside the tarball. `go.mod` decides which version
  belongs here; a box that cannot build the binary cannot test anything.
- **The agent** (`claude-code`, from its apt repo, key fingerprint asserted
  before the repo is trusted).

The last two are here because agentbox installs neither. There is no
`[toolchains]` and no `[agents]`: what a box has in it is the project's
business, expressed in the project's image, and agentbox.dockerfile is this
project's. A team's own project says the same things in the
`agentbox.dockerfile` that `agentbox init` writes; this one is an
`[image].ref` instead because it also has to `COPY .agentbox/rootfs/` in, and an
`[image].dockerfile` is built with itself as the entire context.

agentbox composes nothing on top of what it runs, so the box image contract —
the `agent` user at the invoking uid, the sudo policy, the setuid strip — is at
the bottom of `agentbox.dockerfile` too, exactly as it is in the file `agentbox
init` writes for an ordinary project. `make dev-image` passes the same build
args agentbox would.

## The two settings that are weaker than a normal project's

agentbox has no defaults, so "weaker than the default" is not a thing that can
be said any more: `../agentbox.toml` states every value this box runs under,
and two of them are looser than what a project not building agentbox would
write. agentbox names both on every invocation. That is working as intended —
it is how a loosening announces itself — and here is what each one buys.

**`[security.vm].nested_docker = true`** — the box is created with every
capability, an unconfined seccomp and AppArmor profile, and an open device
cgroup (`--device-cgroup-rule 'a *:* rwm'`). Under this tier that is
guest-local: the loosening lands inside the VM, and the KVM barrier is what it
runs into. That is the whole reason the setting exists at this tier and nowhere
else. Without it there is no second engine and no nested box of any kind.

Note what is *not* passed: `--privileged`. Docker's privileged flag bundles the
capability grant together with enumerating every host `/dev` node into the OCI
spec, and only the first half is wanted here. Under Kata the second half is
also fatal — the shim has to create each of those nodes inside the guest and
dies on the first one the guest's default device set already has, which reads
as `Creating container device LinuxDevice { path: "/dev/full", ... }` at
`docker start` and looks nothing like a device-passthrough problem. A CRI
deployment turns that half off with the runtime handler's
`privileged_without_host_devices`; agentbox drives the engine directly rather
than through CRI, so that option never applies to it. Passing no host devices
at all is both the fix and the stronger claim: nothing host-side crosses the
barrier, by construction rather than by configuration.

**`[network].mode = "open"`** — this one is not about privilege. A nested box
in proxy mode runs its own squid, and squid has to resolve the hosts it is
asked for. Under an outer *proxy*-mode box there is no resolver and no route
off the bridge for one to use, so every nested proxy-mode box would fail to
reach anything, and agentbox's central feature would be the one thing the rig
could not test. Open mode gives this box a real resolver and a routable path;
the nested squid then enforces its allowlist over that, which is what the
smoke test checks.

## What is testable here, and what is not

**The container tier, fully.** Nested boxes create, start, mask, proxy, log,
stop and remove against a real engine.

**Masking, both modes.** `view` needs `CAP_SYS_ADMIN` (run the nested agentbox
under `sudo`); `filter` also needs `/dev/fuse`, which `agentbox-dev-up`
creates when the guest kernel has the driver. Run the nested agentbox
unprivileged to exercise the degradation path instead — it is warned about,
never silent, and that warning is worth reading at least once.

**The vm tier: only where this box has a usable KVM.** This is the rig's one
hard limit, and it is worth stating plainly rather than discovering later.

The nested vm tier needs `/dev/kvm` *inside* the box, which is a stricter
requirement than the host having it. The box is itself a Kata guest, so a
nested guest is a third level of virtualization: it needs nested virt enabled
on the host **and** a Kata guest kernel that carries the KVM driver. The stock
guest kernel does not, and `--privileged` does not change that — Kata does not
pass host devices into the guest, and a `/dev/kvm` node created inside a guest
whose kernel has no KVM driver is a node that fails to open. `agentbox-dev-doctor`
distinguishes those two states (`/proc/misc` is the kernel's own answer) and
`agentbox-dev-smoke` skips the vm tier rather than reporting a false pass.

Where that leaves the vm tier:

- Everything up to box creation — selection, the plan, the image, the mask
  set, the policy, `--dry-run --json` — is exercised at both tiers from here.
- Creating and entering a nested vm-tier box needs a host that gives this box
  KVM: a Kata configuration using a guest kernel with the KVM driver, on a
  host with nested virtualization on. Absent that, run the vm-tier suites
  (`test/vmconformance/`, `AGENTBOX_VM_CONFORMANCE=1`) on the host, as CI
  does.

## Traps this rig has already hit

- **A tmpfs image store is memory.** Where the guest has no loop devices,
  `agentbox-dev-up` falls back to a tmpfs for `/var/lib/docker` and says so.
  It comes out of the box's 8 GB, and everything in it is gone when the box
  stops.
- **`docker exec` shims reparent to pid 1, and this box's pid 1 is `sleep
  infinity`**, which reaps nothing. The daemon is started as pid 1 of its own
  namespace under `dumb-init` so a long session of create/destroy cycles does
  not fill the box with zombies.
- **Do not set `proxies` in the box user's `~/.docker/config.json`.** The CLI
  would inject this box's `HTTP_PROXY` into every container it creates —
  including nested boxes — overriding the proxy agentbox points at that box's
  own sidecar. Egress tests would then pass by talking to the outer proxy,
  which is the worst way for them to pass.
- **Subnet allocation could not see the box's own bridge.** The vm backend
  allocates box bridges from 100.64.0.0/10 by surveying the *engine's*
  networks — and a nested engine cannot see the outer box's bridge, which came
  from the same pool. It would pick the address its own proxy lives behind.
  Allocation now excludes the subnets the machine itself sits on
  (`TestVMAllocateSubnetSkipsLocalInterfaces`).

## Maintenance

The image is not rebuilt for you, and it cannot rebuild itself — `make
dev-image` runs on the host. After editing `agentbox.dockerfile` or anything under
`.agentbox/rootfs/`:

```console
$ make dev-image
$ agentbox --recreate up
```

The tag in `[image].ref` does not change when the image contents do, so nothing
about the box's identity notices the new base: `make dev-image` is what makes
the tag point at it, and `--recreate` is what replaces a box already built on
the old one. `--rebuild` has no part in this and refuses if you pass it —
agentbox builds an `[image].dockerfile` and this rig pins a `ref`, which
agentbox uses verbatim and never builds.

To move to a new Kata release:

```console
$ make dev-image-digests KATA_VERSION=4.2.0
```

which prints the two `ARG KATA_SHA256_*` lines to paste into the Dockerfile
beside the new `KATA_VERSION`. Both architectures are pinned; the build fails
on an architecture that is not, rather than installing an archive nobody
verified.

Expect the *layout* to move too, not just the digests. Kata 4.x dropped the Go
runtime: the shim is at `/opt/kata/runtime-rs/bin/containerd-shim-kata-v2`,
there is no `kata-runtime` binary at all, and the tarball's
`share/defaults/kata-containers/configuration.toml` is a dangling symlink to a
file only the old runtime installed — the real default is the `runtime-rs/` one
beside it. The Dockerfile asserts each of those paths and fails naming the one
it could not find, because the version of this that shipped as a bare `test -x`
failed with no output at all at the end of a two-minute layer.

CI installs Kata separately for `test/vmconformance/` and is still pinned to
3.10.1, which predates that move. The two pins are independent; bumping the
image does not bump CI.

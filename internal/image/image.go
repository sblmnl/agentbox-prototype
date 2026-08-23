// Package image resolves which image a box runs and renders the baseline
// Dockerfile `agentbox init` hands a project.
//
// agentbox composes no image. There is no base to layer on, no package list to
// merge, no toolchain and no agent -- and no generated Dockerfile at all. A
// project states its image in [image].dockerfile (a file it owns, which
// agentbox builds verbatim) or [image].ref (an image it built elsewhere, which
// agentbox uses verbatim), and a project that states neither is an error, not
// a project agentbox picks something for.
//
// The one Dockerfile agentbox knows how to write is Scaffold's, and it writes
// it once, into the project's tree, where it is reviewable and editable and
// stops being agentbox's. Nothing reads it back.
package image

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/sblmnl/agentbox/internal/config"
)

// BoxImageContract is what agentbox requires of any image it runs a box from.
// It is short on purpose: every line is something the runtime depends on, and
// there is nothing here about what language, package manager or agent the box
// contains.
//
// It is exported because it is documentation in two places at once -- the
// header of the Dockerfile `agentbox init` scaffolds, and the contract
// docs/configuration.md states for [image].ref and [image].dockerfile.
const BoxImageContract = `  - A user named "agent" at the uid/gid of the build args AGENTBOX_UID and
    AGENTBOX_GID, which agentbox passes on every build, with home /home/agent.
    The box runs as that user against a workspace bind-mounted from the host,
    so a mismatched uid makes every file in the checkout unwritable.

  - Nothing you need kept under /home/agent. That path is a persistent volume
    at run time: it outlives the box and it shadows whatever the image put
    there. Install into /opt or /usr/local instead.

  - Whatever this project's agent needs on PATH. agentbox installs no
    toolchain and no agent on its own account.`

// Resolution describes how the image reference was chosen.
type Resolution struct {
	Ref      string   `json:"ref"`
	Source   string   `json:"source"` // "config-ref" | "dockerfile"
	Warnings []string `json:"warnings,omitempty"`
}

// LocalBuild reports whether the reference must be built on this host before a
// box can be created, as opposed to pulled from a registry.
func (r Resolution) LocalBuild() bool { return r.Source == "dockerfile" }

// ErrNoImage is the refusal to invent one. It is a distinct type so the CLI
// can map it to a configuration error and so tests can assert the refusal
// rather than a message.
type ErrNoImage struct{}

func (ErrNoImage) Error() string {
	return "[image]: this project does not say what image its box runs.\n" +
		"  agentbox does not choose one: an image nobody wrote down is a box nobody reviewed.\n" +
		"  Set exactly one of:\n" +
		"    [image] dockerfile = \"agentbox.dockerfile\"   # a file you own, built as-is\n" +
		"    [image] ref        = \"ghcr.io/you/box:tag\"   # an image you built elsewhere\n" +
		"  `agentbox init` writes an agentbox.dockerfile to start from."
}

// Resolve picks the image reference: an explicit [image].ref verbatim,
// otherwise a build of the project's own [image].dockerfile, otherwise an
// error.
//
// buildArgs is the complete set the build will be given -- AGENTBOX_UID,
// AGENTBOX_GID and AGENTBOX_GUEST_ROOT as well as the project's own
// [image].build_args -- because the tag has to identify the image the build
// would produce, not the file it would produce it from. The scaffolded
// Dockerfile branches on AGENTBOX_GUEST_ROOT to install sudo setuid with
// NOPASSWD:ALL, so a tag keyed on contents alone let a box built under the vm
// tier be reused verbatim under the container tier, where root is not a
// boundary, with no build and no warning.
func Resolve(cfg *config.Config, buildArgs map[string]string) (Resolution, error) {
	if cfg.Image.Ref != "" {
		res := Resolution{Ref: cfg.Image.Ref, Source: "config-ref"}
		if cfg.Image.Dockerfile != "" {
			res.Warnings = append(res.Warnings,
				"both [image].ref and [image].dockerfile are set: ref takes precedence and the dockerfile is ignored")
		}
		return res, nil
	}
	if cfg.Image.Dockerfile != "" {
		res := Resolution{Source: "dockerfile"}
		content, err := os.ReadFile(cfg.Image.Dockerfile)
		if err != nil {
			// The file may not exist yet at planning time; tag off its path so
			// the plan stays stable and warn. The build reads it authoritatively
			// and fails there if it is still missing.
			content = []byte("dockerfile-path\x00" + cfg.Image.Dockerfile)
			res.Warnings = append(res.Warnings, fmt.Sprintf(
				"[image].dockerfile %q could not be read (%v); it must exist and be readable at build time", cfg.Image.Dockerfile, err))
		}
		res.Ref = "agentbox/box:" + BuildDigest(content, buildArgs)
		return res, nil
	}
	return Resolution{}, ErrNoImage{}
}

// BuildDigest returns the 16-hex tag suffix identifying one build: the
// Dockerfile contents together with every build argument it will be given.
// Editing either produces a new tag, and a new tag is a rebuild.
func BuildDigest(content []byte, buildArgs map[string]string) string {
	h := sha256.New()
	h.Write([]byte("dockerfile\x00"))
	h.Write(content)
	h.Write([]byte("\x00build-args\x00"))
	keys := make([]string, 0, len(buildArgs))
	for k := range buildArgs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		// Length-prefixed rather than delimited: a build arg whose value
		// contains the delimiter would otherwise collide with a different pair.
		fmt.Fprintf(h, "%d:%s=%d:%s\x00", len(k), k, len(buildArgs[k]), buildArgs[k])
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// DockerfileDigest names the build-context directory for a Dockerfile. The
// context holds that file and nothing else, so it is keyed on the file alone
// -- unlike the image tag, which also depends on the build arguments.
func DockerfileDigest(content []byte) string {
	sum := sha256.Sum256(append([]byte("dockerfile\x00"), content...))
	return hex.EncodeToString(sum[:])[:16]
}

// ScaffoldBase is the base image the scaffolded Dockerfile starts from. It is
// a literal in a file the project owns from the moment it is written -- not a
// default agentbox applies, because agentbox never reads it back.
const ScaffoldBase = "ubuntu:26.04"

const scaffoldHeader = "agentbox box image -- yours to edit, and yours to keep working.\n" + `
agentbox builds this file and runs your box from the result. It installs no
toolchain and no agent of its own: what this box contains is decided here, by
you, in a file your team reviews like any other. Add what this project needs
below, then ` + "`agentbox --recreate --rebuild`" + ` to build it and replace the box.

agentbox.toml points at this file with [image].dockerfile. The build context
is this file alone -- COPY has nothing to copy from, so install with RUN, or
build the image elsewhere and name it with [image].ref.

What agentbox needs from this image, whatever else you do to it:

` + BoxImageContract

// Scaffold renders the baseline Dockerfile `agentbox init` writes.
//
// It is deliberately dull: a shell, git, an agent user at the invoking uid,
// and the setuid strip. Everything a real project needs is missing, which is
// the point -- the file is a starting point in the project's tree, not a
// hidden default agentbox keeps applying. Nothing in agentbox reads it after
// it is written, so editing it, replacing it, or deleting it and pointing
// [image].ref somewhere else are all equally supported.
func Scaffold() string {
	var b strings.Builder
	for _, line := range strings.Split(scaffoldHeader, "\n") {
		b.WriteString(strings.TrimRight("# "+line, " \t") + "\n")
	}
	b.WriteString("\n")
	b.WriteString(baseline())
	return b.String()
}

// baselinePackages is what the scaffolded image installs. It is the shell an
// agent needs to move around a checkout, not a development environment.
var baselinePackages = []string{
	"ca-certificates", "curl", "fd-find", "git", "jq", "less",
	"locales", "openssh-client", "ripgrep", "sqlite3", "tmux", "unzip",
}

func baseline() string {
	var b strings.Builder
	w := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }

	w("FROM %s", ScaffoldBase)
	w("")
	w("# agentbox passes the invoking user's uid/gid on every build; these")
	w("# defaults only apply if you build this file by hand.")
	w("ARG AGENTBOX_UID=1000")
	w("ARG AGENTBOX_GID=1000")
	w("# \"allow\" under the vm tier ([security.vm].guest_root). The container")
	w("# tier never sets it: root in a container guest is not a boundary.")
	w("ARG AGENTBOX_GUEST_ROOT=deny")
	w("")
	w("ENV DEBIAN_FRONTEND=noninteractive")
	w("")

	w("# Enough to move around a checkout. Add what this project builds with:")
	w("# a language runtime, its package manager, your agent of choice.")
	w("RUN apt-get update && apt-get install -y --no-install-recommends \\")
	w("      %s \\", strings.Join(baselinePackages, " "))
	w("    && rm -rf /var/lib/apt/lists/* \\")
	w("    && (ln -sf $(command -v fdfind) /usr/local/bin/fd || true)")
	w("")

	// Non-root user matching the invoking uid/gid, reclaiming any existing
	// uid in the base image (Ubuntu ships `ubuntu` at 1000).
	w("# The box runs as this user and the workspace is bind-mounted from the")
	w("# host, so the uid has to match or the checkout is unwritable.")
	w("RUN set -eu; \\")
	w("    existing=$(getent passwd \"$AGENTBOX_UID\" | cut -d: -f1 || true); \\")
	w("    if [ -n \"$existing\" ] && [ \"$existing\" != agent ]; then userdel -r \"$existing\" 2>/dev/null || userdel \"$existing\"; fi; \\")
	w("    getent group \"$AGENTBOX_GID\" >/dev/null || groupadd -g \"$AGENTBOX_GID\" agent; \\")
	w("    useradd -m -u \"$AGENTBOX_UID\" -g \"$AGENTBOX_GID\" -s /bin/bash agent")
	w("")

	w("# sudo exists only where guest root is a decision the tier can honor.")
	w("RUN set -eu; \\")
	w("    if [ \"$AGENTBOX_GUEST_ROOT\" = allow ]; then \\")
	w("      apt-get update && apt-get install -y --no-install-recommends sudo && rm -rf /var/lib/apt/lists/*; \\")
	w("      echo 'agent ALL=(ALL) NOPASSWD:ALL' > /etc/sudoers.d/agent; \\")
	w("    else \\")
	w("      apt-get purge -y sudo 2>/dev/null || true; \\")
	w("    fi")
	w("")

	w("RUN git config --system --add safe.directory '*'")
	w("")

	// Setuid strip, last so that nothing installed above keeps its bits. sudo
	// gets its bit back when the tier grants guest root, because a stripped
	// sudo is installed, on PATH, and inert -- a box that cannot reach root
	// and cannot say why. Restoring after the strip rather than excluding a
	// path from it: on Ubuntu `sudo` is a symlink through /etc/alternatives to
	// a differently-named binary, so an exclusion by the path `command -v`
	// reports misses the file `find` actually visits.
	w("# Nothing in a box should need to change uid. Delete this if your build")
	w("# genuinely does -- it is last so you can see what it costs.")
	w("RUN set -eu; \\")
	w("    find / -xdev -perm /6000 -type f -exec chmod a-s {} + 2>/dev/null || true; \\")
	w("    if [ \"$AGENTBOX_GUEST_ROOT\" = allow ]; then \\")
	w("      bin=$(readlink -f \"$(command -v sudo)\"); \\")
	w("      chown root:root \"$bin\"; chmod u+s \"$bin\"; \\")
	w("      su agent -s /bin/sh -c 'sudo -n true' \\")
	w("        || { echo \"agentbox: guest root was asked for, but sudo does not work after the setuid strip\" >&2; exit 1; }; \\")
	w("    fi")
	w("")

	w("USER agent")
	w("WORKDIR /home/agent")
	w("CMD [\"bash\", \"-l\"]")
	return b.String()
}

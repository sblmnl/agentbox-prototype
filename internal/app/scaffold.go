package app

import (
	"os"
	"path/filepath"

	"github.com/sblmnl/agentbox/internal/image"
)

// DockerfileName is the file `agentbox init` scaffolds and points
// [image].dockerfile at. It sits beside agentbox.toml at the workspace root:
// the image a box is built from is project configuration, and a team reviews
// a change to it the same way it reviews a change to the config.
const DockerfileName = "agentbox.dockerfile"

// ScaffoldConfig is what `agentbox init` writes to agentbox.toml.
//
// It sets every required key, because agentbox has no defaults layer to fall
// back on: what this file says is what the box gets, and what it does not say
// is an error rather than a number agentbox picked. The values below are
// starting points chosen once, here, in a file the project owns from the
// moment it is written -- not policy agentbox keeps applying and can change
// under a project in a later release.
//
// TestScaffoldSetsEveryRequiredKey parses this and compares it against
// config.RequiredKeys(), so a new required key cannot ship without a line
// here.
const ScaffoldConfig = `# agentbox project configuration — see agentbox.toml(5)
#
# agentbox assumes nothing. Every value it acts on is in this file, and a
# required key that is missing is an error naming the key rather than a
# default agentbox chose for you. That is what makes this file the whole
# story: nothing about the box changes because a release changed its mind.
version = 1

[image]
# The box's image is this project's. agentbox installs no toolchain and no
# agent: add what this project builds with to ` + DockerfileName + `, then
# ` + "`agentbox --recreate --rebuild`" + `. The tag follows the file's contents, so an
# edit is a rebuild.
#
# An image built elsewhere goes in ref instead, and takes precedence:
# ref = "ghcr.io/acme/box:2026-06"
dockerfile = "` + DockerfileName + `"

[box]
# What a bare ` + "`agentbox`" + ` runs in the box, and how long an idle box lives.
default_command = ["bash", "-l"]
idle_timeout    = "30m"

[workspace]
# Where this tree appears inside the box, and whether the box may write to it.
mount    = "/workspace"
readonly = false

[network]
# "proxy": the box has no route out at all; its only path is a per-box proxy
# that allows the domains below and refuses everything else, logging both.
# "off" removes even that. "open" gives the box ordinary network access and
# warns on every invocation.
mode = "proxy"

# Every domain this box may reach, and nothing implied. agentbox ships no
# curated sets: it does not know what your tools talk to, and a list it
# maintained would grant egress you never wrote down. Start empty, run the
# agent, and read ` + "`agentbox logs --denied`" + ` — it names every host that was
# refused, which is the list to work from.
#
# A leading dot matches subdomains (".internal.example" covers any host under
# it), so prefer exact names: a wildcard on shared infrastructure reaches
# every tenant on it.
allow = [
    # "api.anthropic.com",
    # "github.com",
]

# Evaluated first and always wins, for carving a hole out of a wildcard above.
deny = []

# One log line per request, including every refusal.
audit = true

[network.proxy]
# Long enough that a streamed model response is not severed mid-flight.
read_timeout    = "1h"
request_timeout = "5m"

[resources]
# What this box may take from the machine. agentbox computes none of it: a
# limit it derived would be a decision about someone else's hardware.
memory     = "8g"
cpus       = 4
pids       = 4096
tmpfs_size = "4g"
nofile     = 65536

[security]
# The weakest isolation tier this project accepts. If no backend on the host
# meets it, agentbox exits 69 naming what is missing rather than running
# somewhere weaker.
min_isolation = "container"

# "auto" is lookup-time filtering where the host can deliver it (vm tier plus
# /dev/fuse), and a static mount view otherwise, with a warning naming the
# reason. "filter" demands the first and errors if it cannot be had; "view"
# demands the second.
mask_mode = "auto"

[security.container]
read_only_root    = true
no_new_privileges = true
cap_drop          = ["ALL"]
cap_add           = []
userns            = "auto"
seccomp           = "default"

[security.vm]
# Guest root is confined by the KVM barrier at this tier, which is why it can
# be granted here and nowhere else.
guest_root     = "allow"
nested_docker  = false
memory_backing = "balloon"

[masking]
# Files matching these patterns are unreadable from inside the box, enforced
# host-side. See .agentignore.
ignore_files   = [".agentignore"]
tmpfs_size     = "1m"
files_readonly = true
`

// ScaffoldIgnore is what `agentbox init` writes to .agentignore. It MUST NOT
// include .git: masking it breaks every git command in the box for no gain,
// since the tree it protects is already visible.
const ScaffoldIgnore = `# agentbox mask patterns — gitignore syntax
# Files matched here are unreadable from inside the box.
.env
.env.*
!.env.example
*.pem
*.key
id_rsa
id_ed25519
*.p12
*.pfx
credentials.json
secrets/
`

// CmdInit scaffolds agentbox.toml, agentbox.dockerfile and .agentignore.
//
// It is the only command that writes to the workspace, the only command that
// runs without a configuration, and the answer to every "agentbox needs X and
// it is not set" error: what it writes is a complete, working configuration
// and an image to go with it, in the project's tree, where they can be read
// and changed and reviewed.
//
// Nothing here is overwritten. Each of the three files is the project's, and a
// scaffold that clobbers one is not a scaffold. That also makes init the way
// an existing project picks up a piece it is missing.
func (c *Ctx) CmdInit() error {
	wrote := 0
	write := func(name, content string) error {
		path := filepath.Join(c.Workspace, name)
		if _, err := os.Stat(path); err == nil {
			return nil // theirs; leave it alone
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			return Softwaref("%v", err)
		}
		c.Notef("wrote %s", path)
		wrote++
		return nil
	}

	// The Dockerfile first: agentbox.toml is about to name it, and a config
	// pointing at a file that does not exist is a build error at the far end
	// of `agentbox up`.
	if err := write(DockerfileName, image.Scaffold()); err != nil {
		return err
	}
	cfgPath := filepath.Join(c.Workspace, "agentbox.toml")
	_, err := os.Stat(cfgPath)
	cfgExists := err == nil
	if err := write("agentbox.toml", ScaffoldConfig); err != nil {
		return err
	}
	if err := write(".agentignore", ScaffoldIgnore); err != nil {
		return err
	}

	if wrote == 0 {
		return Usagef("%s already exists, and so does everything else init writes", cfgPath)
	}
	if cfgExists {
		// The existing config is the project's and stays untouched, so the key
		// that connects it to the image just written has to be named: writing
		// it silently would be editing their file, and saying nothing would
		// leave a Dockerfile nothing builds.
		c.Notef("%s already exists and was left alone; to use the image above, set:", cfgPath)
		c.Notef("    [image]\n    dockerfile = %q", DockerfileName)
		return nil
	}
	c.Notef("next: add what this project needs to %s and name the domains it may reach in [network].allow,", DockerfileName)
	c.Notef("      then `agentbox config` for the effective merge and `agentbox --dry-run` for the plan")
	return nil
}

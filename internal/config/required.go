package config

import (
	"fmt"
	"sort"
	"strings"
)

// agentbox assumes nothing. There is no built-in defaults layer: every value
// it acts on is stated in a file the user owns, and a value that is not stated
// is an error naming the key rather than a number agentbox picked.
//
// The reasoning is what a default actually is here. "8g of memory", "proxy
// mode", "read_only_root = true" are not neutral conveniences -- they are
// decisions about someone else's machine, made by this program, invisible in
// their config, and changeable by a release they did not read. A box that
// silently gained 4 CPUs or lost a hardening flag between versions is a box
// nobody agreed to. Requiring the key costs one `agentbox init` and buys a
// config whose text is the whole story.
//
// Absence still means something for a *collection*: no [network].allow is no
// allowed domain, no [image].build_args is no build arg. That is not a default
// value, it is an empty set, and it cannot grow behind anyone's back -- so
// collections are not listed here.
var requiredKeys = []string{
	"version",

	// What a bare `agentbox` runs, and when an idle box is reaped.
	"box.default_command",
	"box.idle_timeout",

	// Where the tree appears in the box, and whether it can be written.
	"workspace.mount",
	"workspace.readonly",

	// Egress. The mode decides whether anything is filtered at all; the
	// timeouts decide when a streamed response is severed.
	"network.mode",
	"network.audit",
	"network.proxy.read_timeout",
	"network.proxy.request_timeout",

	// Resource limits are never computed. What a box may take from the
	// machine it runs on is the machine owner's call.
	"resources.memory",
	"resources.cpus",
	"resources.pids",
	"resources.tmpfs_size",
	"resources.nofile",

	"security.min_isolation",
	"security.mask_mode",

	// Both scoped tables are required on every machine, whichever tier this
	// host can actually run. A required set that varied by backend would make
	// the same config valid on one machine and incomplete on another, which is
	// the failure mode static scope validation exists to prevent.
	"security.container.read_only_root",
	"security.container.no_new_privileges",
	"security.container.cap_drop",
	"security.container.userns",
	"security.container.seccomp",
	"security.vm.guest_root",
	"security.vm.nested_docker",
	"security.vm.memory_backing",

	"masking.ignore_files",
	"masking.tmpfs_size",
	"masking.files_readonly",
}

// MissingError lists every required key that no layer set. It is one error
// rather than the first one found: a config written by hand is missing several
// keys at once, and reporting them one invocation at a time is a chore agentbox
// would be imposing on purpose.
type MissingError struct {
	Keys  []string
	Files []string // the config files that did participate, for the message
}

func (e *MissingError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "configuration is incomplete: %d required key(s) are not set in any configuration file\n", len(e.Keys))
	b.WriteString("  agentbox assumes no defaults -- every value it acts on has to be stated in a\n")
	b.WriteString("  file you own, so that the config is the whole story.\n\n  missing:\n")
	for _, k := range e.Keys {
		b.WriteString("    " + k + "\n")
	}
	if len(e.Files) > 0 {
		b.WriteString("\n  files read:\n")
		for _, f := range e.Files {
			b.WriteString("    " + f + "\n")
		}
	} else {
		b.WriteString("\n  no configuration file was found for this workspace.\n")
	}
	b.WriteString("\n  fix: `agentbox init` writes a complete agentbox.toml (and the image and mask\n")
	b.WriteString("       files that go with it); agentbox.toml(5) documents every key.")
	return b.String()
}

// RequireComplete reports the required keys no layer set. It runs after the
// flag layer, because a flag is a value the user typed and is as explicit as a
// file: `--network open` supplies network.mode for that invocation.
func (r *Result) RequireComplete() error {
	g := getter{r.Merged.Tree}
	var missing []string
	for _, k := range requiredKeys {
		if g.at(k) == nil {
			missing = append(missing, k)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	sort.Strings(missing)
	return &MissingError{Keys: missing, Files: r.Files}
}

// RequiredKeys returns the required set, for `init` (which writes all of them)
// and for the documentation tests that keep the two in step.
func RequiredKeys() []string {
	out := append([]string{}, requiredKeys...)
	sort.Strings(out)
	return out
}

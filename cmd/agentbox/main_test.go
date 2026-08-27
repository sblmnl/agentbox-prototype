package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sblmnl/agentbox/internal/app"
)

// A flag agentbox does not recognize must be an error, never a silent drop:
// `agentbox rm --keep-images` dropped in silence destroys the image the user
// just asked to keep.
func TestUnknownSubcommandFlagsAreRejected(t *testing.T) {
	for _, c := range []struct{ cmd, flag string }{
		{"rm", "--keep-images"}, // plural: the image is destroyed
		{"rm", "--keep_image"},  // underscore
		{"logs", "--deny"},      // prints box logs instead of refusals
		{"status", "--verbose"}, // a global flag, in the wrong half
		{"up", "--recreate"},    // likewise
		{"up", "--keep-image"},  // valid flag, wrong subcommand
		{"init", "--proxy"},     // valid flag, wrong subcommand
	} {
		if _, err := dispatch(&app.Options{}, c.cmd, []string{c.flag}); err == nil {
			t.Errorf("`agentbox %s %s` was accepted; an unrecognized flag must be an error", c.cmd, c.flag)
		} else if !strings.Contains(err.Error(), c.flag) {
			t.Errorf("`agentbox %s %s`: the error must name the flag, got %q", c.cmd, c.flag, err)
		}
	}
}

// Every reserved subcommand needs an entry, or its flags all become unknown
// and the command is unusable with any flag at all.
func TestEveryReservedSubcommandHasAFlagSet(t *testing.T) {
	for cmd := range reserved {
		if _, ok := subcommandFlags[cmd]; !ok {
			t.Errorf("reserved subcommand %q has no entry in subcommandFlags", cmd)
		}
	}
	for cmd := range subcommandFlags {
		if !reserved[cmd] {
			t.Errorf("subcommandFlags names %q, which is not a reserved subcommand", cmd)
		}
	}
}

// Every reserved name is a name the box cannot have, so the set is closed and
// small. These in particular are ordinary commands a project runs in its box.
func TestCommonCommandNamesAreNotReserved(t *testing.T) {
	for _, name := range []string{"run", "shell", "build", "config", "version", "help", "make", "go", "test"} {
		if reserved[name] {
			t.Errorf("%q is reserved, so `agentbox %s` cannot reach the box without `--`", name, name)
		}
	}
}

// An unknown global flag is an error rather than something forwarded to the
// box, because a typo'd agentbox flag is not a command line for the guest.
func TestUnknownGlobalFlagIsAnError(t *testing.T) {
	if _, err := run([]string{"--no-mask"}); err == nil {
		t.Fatal("an unknown global flag must be rejected")
	} else if ee, ok := err.(*app.ExitError); !ok || ee.Code != app.ExUsage {
		t.Fatalf("want exit %d, got %v", app.ExUsage, err)
	}
}

// `init` is the answer to every "agentbox needs X and it is not set" error, so
// it has to run against a config that no longer loads: init loading the very
// file it is being run to fix would be a loop with no way out.
func TestInitRunsWithAnUnloadableWorkspaceConfig(t *testing.T) {
	ws := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	stale := "[nonsense]\nnode = \"24\"\n"
	if err := os.WriteFile(filepath.Join(ws, "agentbox.toml"), []byte(stale), 0o644); err != nil {
		t.Fatal(err)
	}

	// Every other command still refuses: an invalid config is not something to
	// run an agent under.
	if _, err := run([]string{"-w", ws, "status"}); err == nil {
		t.Fatal("an unknown key must keep failing for commands other than init")
	} else if ee, ok := err.(*app.ExitError); !ok || ee.Code != app.ExConfig {
		t.Fatalf("want exit %d, got %v", app.ExConfig, err)
	}

	if _, err := run([]string{"-w", ws, "init"}); err != nil {
		t.Fatalf("init must run so the config can be fixed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(ws, app.DockerfileName)); err != nil {
		t.Errorf("init wrote no %s: %v", app.DockerfileName, err)
	}
	// The stale config is the user's to fix; init must not have touched it.
	got, err := os.ReadFile(filepath.Join(ws, "agentbox.toml"))
	if err != nil || string(got) != stale {
		t.Errorf("init rewrote the workspace config: %q (%v)", got, err)
	}
}

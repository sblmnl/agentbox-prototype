package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sblmnl/agentbox/internal/app"
)

// consumeFlags is what dispatch does to args, without a workspace, a config or
// an engine: consume the subcommand's own flags within the scan limit, then
// drop a leading `--`.
func consumeFlags(t *testing.T, cmd string, args []string) (map[string]bool, []string) {
	t.Helper()
	seen, rest, err := parseSubcommandFlags(cmd, args)
	if err != nil {
		t.Fatalf("parsing `agentbox %s %v`: %v", cmd, args, err)
	}
	return seen, rest
}

// The command after `run` belongs to the box. agentbox reading its own flag
// names out of the middle of it rewrites the user's command line silently,
// and `--root` is a name real tools use.
func TestRunArgsAreNotRewritten(t *testing.T) {
	cases := []struct {
		name     string
		cmd      string
		args     []string
		wantRoot bool
		wantRest []string
	}{
		{
			name:     "leading flag is agentbox's",
			cmd:      "run",
			args:     []string{"--root", "mytool"},
			wantRoot: true,
			wantRest: []string{"mytool"},
		},
		{
			name:     "trailing flag belongs to the in-box command",
			cmd:      "run",
			args:     []string{"mytool", "--root"},
			wantRoot: false,
			wantRest: []string{"mytool", "--root"},
		},
		{
			name:     "-- ends agentbox's flags and is dropped",
			cmd:      "run",
			args:     []string{"--", "mytool", "--root"},
			wantRoot: false,
			wantRest: []string{"mytool", "--root"},
		},
		{
			// A flag agentbox knows, appearing after the box command, is the
			// box command's. Only the leading run is agentbox's, so this is
			// not an unknown-flag error either -- it is not agentbox's flag
			// at all.
			name:     "a known flag is not lifted out of the command",
			cmd:      "run",
			args:     []string{"mytool", "--keep-image"},
			wantRest: []string{"mytool", "--keep-image"},
		},
		{
			name:     "subcommands without in-box args keep scanning everywhere",
			cmd:      "logs",
			args:     []string{"--denied"},
			wantRest: []string{},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			seen, rest := consumeFlags(t, c.cmd, c.args)
			if seen["--root"] != c.wantRoot {
				t.Errorf("--root consumed = %v, want %v", seen["--root"], c.wantRoot)
			}
			if strings.Join(rest, " ") != strings.Join(c.wantRest, " ") {
				t.Errorf("in-box argv = %v, want %v", rest, c.wantRest)
			}
		})
	}
}

// A flag agentbox does not recognize used to be dropped in silence, which is
// how `agentbox rm --keep-images` came to delete the image the user had just
// asked it to keep. Flags before the subcommand were always rejected by name;
// both halves of the command line have to agree.
func TestUnknownSubcommandFlagsAreRejected(t *testing.T) {
	for _, c := range []struct{ cmd, flag string }{
		{"rm", "--keep-images"}, // plural: the image is destroyed
		{"rm", "--keep_image"},  // underscore
		{"logs", "--deny"},      // prints box logs instead of refusals
		{"build", "--nocache"},  // builds from cache
		{"config", "--origins"}, // prints no attribution
		{"status", "--verbose"}, // a global flag, in the wrong half
		{"up", "--recreate"},    // likewise
		{"run", "--no-cache"},   // valid flag, wrong subcommand
		{"version", "--origin"}, // valid flag, wrong subcommand
	} {
		if _, _, err := parseSubcommandFlags(c.cmd, []string{c.flag}); err == nil {
			t.Errorf("`agentbox %s %s` was accepted; an unrecognized flag must be an error, not a silent drop", c.cmd, c.flag)
		} else if !strings.Contains(err.Error(), c.flag) {
			t.Errorf("`agentbox %s %s`: the error must name the flag, got %q", c.cmd, c.flag, err)
		}
	}

	// And every flag the table does list still parses.
	for cmd, flags := range subcommandFlags {
		for _, f := range flags {
			seen, _, err := parseSubcommandFlags(cmd, []string{f})
			if err != nil {
				t.Errorf("`agentbox %s %s`: %v", cmd, f, err)
			} else if !seen[f] {
				t.Errorf("`agentbox %s %s` was not consumed", cmd, f)
			}
		}
	}
}

// Every reserved subcommand needs an entry, or its flags all become unknown
// and the command becomes unusable with any flag at all.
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

// The usage text is the one place a user is told where values come from, so it
// must not advertise a layer that does not exist: there is no built-in defaults
// layer, which is the whole reason required.go does.
func TestUsageDoesNotAdvertiseADefaultsLayer(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	usage(w)
	w.Close()
	var buf strings.Builder
	if _, err := io.Copy(&buf, r); err != nil {
		t.Fatal(err)
	}
	text := buf.String()
	if strings.Contains(text, "lowest first: built-in") {
		t.Errorf("usage still lists a built-in layer among the configuration layers:\n%s", text)
	}
	if !strings.Contains(text, "no built-in layer") {
		t.Error("usage must say there is no built-in layer; that absence is the whole reason required keys exist")
	}
	for _, want := range []string{"user (", "workspace (agentbox.toml)", "flags"} {
		if !strings.Contains(text, want) {
			t.Errorf("usage does not name the %q layer", want)
		}
	}
}

// The keys removed in the scale-back are a hard error, and the error tells the
// user to run `agentbox init`. That has to work: init loading the very config
// it is being run to fix, and failing on it, is a loop with no way out.
func TestInitRunsWithAnUnloadableWorkspaceConfig(t *testing.T) {
	ws := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	stale := "version = 1\n[toolchains]\nnode = \"24\"\n"
	if err := os.WriteFile(filepath.Join(ws, "agentbox.toml"), []byte(stale), 0o644); err != nil {
		t.Fatal(err)
	}

	// Every other command still refuses: an invalid config is not something to
	// run an agent under.
	if _, err := run([]string{"-C", ws, "config"}); err == nil {
		t.Fatal("a removed key must keep failing for commands other than init")
	} else if ee, ok := err.(*app.ExitError); !ok || ee.Code != app.ExConfig {
		t.Fatalf("want exit %d, got %v", app.ExConfig, err)
	}

	if _, err := run([]string{"-C", ws, "init"}); err != nil {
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

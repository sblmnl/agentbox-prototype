// agentbox runs an agentic coding tool inside an isolated environment built
// for the current project.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/sblmnl/agentbox/internal/app"
	"github.com/sblmnl/agentbox/internal/share"
)

// Reserved subcommands are a closed set. Anything else is a command to run
// inside the box, so adding a name here takes it away from the guest.
var reserved = map[string]bool{
	"up": true, "down": true, "status": true, "logs": true,
	"init": true, "rm": true,
}

// subcommandFlags is the closed set of flags each subcommand accepts. A flag
// that is not listed is an error rather than a silent no-op.
var subcommandFlags = map[string][]string{
	"up":     {},
	"down":   {},
	"status": {},
	"logs":   {"--proxy", "--denied", "-f", "--follow"},
	"init":   {},
	"rm":     {"--keep-image"},
}

func main() {
	code, err := run(os.Args[1:])
	if err != nil {
		if ee, ok := err.(*app.ExitError); ok {
			if ee.Msg != "" {
				fmt.Fprintln(os.Stderr, "agentbox: "+ee.Msg)
			}
			os.Exit(ee.Code)
		}
		fmt.Fprintln(os.Stderr, "agentbox: "+err.Error())
		os.Exit(app.ExSoftware)
	}
	os.Exit(code)
}

func run(args []string) (int, error) {
	// fsd is the share daemon for mask_mode "filter", spawned by agentbox
	// itself. It needs no workspace, so it is intercepted before parsing.
	if len(args) > 0 && args[0] == "fsd" {
		return runFsd(args[1:])
	}

	opts := &app.Options{}
	var rest []string
	forced := false // saw "--"

	i := 0
	for ; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			forced = true
			rest = args[i+1:]
			break
		}
		if !strings.HasPrefix(a, "-") {
			rest = args[i:]
			break
		}
		flagName, inline, hasInline := strings.Cut(a, "=")
		take := func() (string, error) {
			if hasInline {
				return inline, nil
			}
			i++
			if i >= len(args) {
				return "", app.Usagef("flag %s requires a value", a)
			}
			return args[i], nil
		}
		var err error
		var v string
		switch flagName {
		case "-w", "--workspace":
			if v, err = take(); err == nil {
				opts.Workspace = v
			}
		case "--rebuild":
			opts.Rebuild = true
		case "--recreate":
			opts.Recreate = true
		case "-q", "--quiet":
			opts.Quiet = true
		case "-v", "--verbose":
			opts.Verbose = true
		case "-h", "--help":
			usage()
			return 0, nil
		default:
			return 0, app.Usagef("unknown flag %s (see `agentbox -h`)", a)
		}
		if err != nil {
			return 0, err
		}
	}

	// The first non-flag argument dispatches if it is a subcommand; anything
	// else is a command line for the box. `--` forces the latter.
	if forced {
		if len(rest) == 0 {
			return 0, app.Usagef("`--` requires a command to run in the box")
		}
		return runInBox(opts, rest)
	}
	if len(rest) == 0 {
		return runInBox(opts, nil)
	}
	if !reserved[rest[0]] {
		return runInBox(opts, rest)
	}
	return dispatch(opts, rest[0], rest[1:])
}

func runFsd(args []string) (int, error) {
	spec, pidfile := "", ""
	for j := 0; j < len(args); j++ {
		switch {
		case args[j] == "--spec" && j+1 < len(args):
			spec = args[j+1]
			j++
		case args[j] == "--pidfile" && j+1 < len(args):
			pidfile = args[j+1]
			j++
		}
	}
	if spec == "" {
		return 0, app.Usagef("fsd: --spec is required")
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := share.RunDaemon(ctx, spec, pidfile, os.Stdout); err != nil {
		return 0, app.Softwaref("fsd: %v", err)
	}
	return 0, nil
}

func runInBox(opts *app.Options, argv []string) (int, error) {
	c, err := app.Resolve(opts)
	if err != nil {
		return 0, err
	}
	return c.CmdRun(argv)
}

func dispatch(opts *app.Options, cmd string, args []string) (int, error) {
	accepted := map[string]bool{}
	for _, f := range subcommandFlags[cmd] {
		accepted[f] = true
	}
	seen := map[string]bool{}
	for _, a := range args {
		if !accepted[a] {
			return 0, app.Usagef("unknown flag %s for `agentbox %s` (see `agentbox -h`)", a, cmd)
		}
		seen[a] = true
	}
	flag := func(names ...string) bool {
		for _, n := range names {
			if seen[n] {
				return true
			}
		}
		return false
	}

	// init writes a configuration, so it cannot require one to be loadable
	// first: the project most in need of it is the one whose config no
	// longer loads.
	if cmd == "init" {
		c, err := app.ResolveForInit(opts)
		if err != nil {
			return 0, err
		}
		return 0, c.CmdInit()
	}

	c, err := app.Resolve(opts)
	if err != nil {
		return 0, err
	}
	switch cmd {
	case "up":
		return 0, c.CmdUp()
	case "down":
		return 0, c.CmdDown()
	case "status":
		return 0, c.CmdStatus()
	case "logs":
		return 0, c.CmdLogs(flag("--proxy"), flag("--denied"), flag("-f", "--follow"))
	case "rm":
		return 0, c.CmdRm(flag("--keep-image"))
	}
	return 0, app.Usagef("unknown subcommand %q", cmd)
}

func usage() {
	fmt.Print(`agentbox — run an agentic coding tool in an isolated per-project environment

usage:
  agentbox [flags] [COMMAND] [ARGS...]
  agentbox [flags] [--] COMMAND-IN-BOX [ARGS...]

There is one box per workspace root: cd into a project and you are in its box.
For a second box, make a second root — ` + "`git worktree add ../feature`" + ` gets its
own box, on its own branch, for free.

A bare ` + "`agentbox`" + ` runs [box].default_command in the box. Any command that is
not reserved runs in the box too; use ` + "`--`" + ` for one whose name collides.

Subcommands:
  up              create and start the box; run nothing
  down            stop and remove the box, keeping its home and identity
  rm              remove the box and everything it holds, image included
  status          backend, tier, egress, masking, and any config drift
  logs            box logs (--proxy for the egress proxy, --denied for refusals)
  init            scaffold agentbox.toml, agentbox.dockerfile and .agentignore

Flags:
  -w DIR          override workspace-root detection
  --rebuild       rebuild the image before starting
  --recreate      recreate the box from current configuration
  -q / -v         quieter / more verbose diagnostics

Everything else the box runs under is stated in a configuration file you own:
user ($XDG_CONFIG_HOME/agentbox/config.toml), then workspace (agentbox.toml).
There is no built-in layer — a key nobody set is an error naming it.
`)
}

// Package app wires the subsystems into the CLI commands.
package app

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/sblmnl/agentbox/internal/backend"
	"github.com/sblmnl/agentbox/internal/config"
	"github.com/sblmnl/agentbox/internal/identity"
	"github.com/sblmnl/agentbox/internal/state"
	"github.com/sblmnl/agentbox/internal/workspace"
)

// sysexits.h codes used for agentbox's own failures.
const (
	ExUsage       = 64
	ExUnavailable = 69 // no backend satisfies the isolation floor
	ExSoftware    = 70
	ExConfig      = 78 // configuration invalid, including backend-scope violations
)

// ExitError carries an agentbox-owned failure to main.
type ExitError struct {
	Code int
	Msg  string
}

func (e *ExitError) Error() string { return e.Msg }

func Usagef(format string, a ...any) *ExitError {
	return &ExitError{Code: ExUsage, Msg: fmt.Sprintf(format, a...)}
}
func Configf(format string, a ...any) *ExitError {
	return &ExitError{Code: ExConfig, Msg: fmt.Sprintf(format, a...)}
}
func Unavailablef(format string, a ...any) *ExitError {
	return &ExitError{Code: ExUnavailable, Msg: fmt.Sprintf(format, a...)}
}
func Softwaref(format string, a ...any) *ExitError {
	return &ExitError{Code: ExSoftware, Msg: fmt.Sprintf(format, a...)}
}

// Options mirrors the global flags.
type Options struct {
	Workspace string // -w
	Rebuild   bool
	Recreate  bool
	Quiet     bool
	Verbose   bool

	// Test seams.
	StateRoot     string
	Availabilties []backend.Availability // nil = probe the host
	Stderr        *os.File
}

// Ctx is everything resolved before a command runs.
type Ctx struct {
	Opts      *Options
	StartDir  string
	Workspace string // resolved workspace root (realpath)
	Key       string
	Slug      string
	Cfg       *config.Result
	Store     *state.Store
	Stderr    *os.File

	// warnedPlan makes emitPlanWarnings idempotent. Creating a box builds a
	// plan inside selectBox and the caller then builds its own, so without
	// this the first invocation says everything twice.
	warnedPlan bool
}

// emitPlanWarnings prints a plan's warnings to stderr. Every command that
// builds a plan calls it: a plan's warnings describe the box you are about to
// enter, so firing them only on the invocation that created it would hide
// them from every invocation that follows.
func (c *Ctx) emitPlanWarnings(p *Plan) {
	if c.warnedPlan {
		return
	}
	c.warnedPlan = true
	for _, w := range p.Warnings {
		fmt.Fprintln(c.Stderr, "warning: "+w)
	}
}

// ResolveForInit builds a context with no configuration at all: workspace
// detection and nothing else. `init` is the command that produces a
// configuration, so requiring a loadable one would close the loop on the
// project most in need of it.
func ResolveForInit(opts *Options) (*Ctx, error) {
	stderr := opts.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}
	startDir, real, err := detectWorkspace(opts)
	if err != nil {
		return nil, err
	}
	return &Ctx{
		Opts:      opts,
		StartDir:  startDir,
		Workspace: real,
		Key:       identity.BoxKey(real),
		Slug:      identity.SanitizeSlug(filepath.Base(real)),
		Store:     state.Open(opts.StateRoot),
		Stderr:    stderr,
	}, nil
}

func detectWorkspace(opts *Options) (startDir, root string, err error) {
	startDir, err = os.Getwd()
	if err != nil {
		return "", "", Softwaref("getwd: %v", err)
	}
	ws, err := workspace.Detect(startDir, opts.Workspace)
	if err != nil {
		return "", "", Usagef("%v", err)
	}
	real, err := filepath.EvalSymlinks(ws)
	if err != nil {
		return "", "", Softwaref("resolving %s: %v", ws, err)
	}
	return startDir, real, nil
}

// Resolve builds the context: workspace detection, configuration load, and
// the completeness check that makes every value the box runs under something
// someone wrote.
func Resolve(opts *Options) (*Ctx, error) {
	stderr := opts.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}
	startDir, real, err := detectWorkspace(opts)
	if err != nil {
		return nil, err
	}

	res, err := config.Load(config.LoadOptions{WorkspaceRoot: real})
	if err != nil {
		return nil, asConfigErr(err)
	}

	// Before anything reads res.Config: nothing downstream substitutes a
	// value for a key no layer set.
	if err := res.RequireComplete(); err != nil {
		return nil, asConfigErr(err)
	}

	if opts.Verbose {
		if len(res.Files) == 0 {
			fmt.Fprintln(stderr, "config: no configuration file was read for this workspace")
		}
		for i, f := range res.Files {
			fmt.Fprintf(stderr, "config: layer %d: %s\n", i+1, f)
		}
	}
	for _, w := range res.Warnings {
		fmt.Fprintln(stderr, "warning: "+w)
	}
	if res.Config.Network.Mode == "open" {
		fmt.Fprintln(stderr, "warning: network mode \"open\": the box has ordinary network access; the egress allowlist and audit trail do not apply")
	}

	return &Ctx{
		Opts:      opts,
		StartDir:  startDir,
		Workspace: real,
		Key:       identity.BoxKey(real),
		Slug:      identity.SanitizeSlug(filepath.Base(real)),
		Cfg:       res,
		Store:     state.Open(opts.StateRoot),
		Stderr:    stderr,
	}, nil
}

func asConfigErr(err error) error {
	if se, ok := err.(*config.SchemaError); ok {
		return &ExitError{Code: ExConfig, Msg: se.Error()}
	}
	return &ExitError{Code: ExConfig, Msg: err.Error()}
}

// ConfigDigest hashes the effective merged tree for drift detection.
func (c *Ctx) ConfigDigest() string {
	blob, _ := json.Marshal(c.Cfg.Merged.Tree)
	sum := sha256.Sum256(blob)
	return hex.EncodeToString(sum[:])
}

// Availabilities returns probe results (or the test seam).
func (c *Ctx) Availabilities() []backend.Availability {
	if c.Opts.Availabilties != nil {
		return c.Opts.Availabilties
	}
	return backend.Probe()
}

// Verbosef prints a diagnostic when -v is set.
func (c *Ctx) Verbosef(format string, a ...any) {
	if c.Opts.Verbose {
		fmt.Fprintf(c.Stderr, format+"\n", a...)
	}
}

// Notef prints a diagnostic unless -q.
func (c *Ctx) Notef(format string, a ...any) {
	if !c.Opts.Quiet {
		fmt.Fprintf(c.Stderr, format+"\n", a...)
	}
}

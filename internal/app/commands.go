package app

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/sblmnl/agentbox/internal/backend"
	"github.com/sblmnl/agentbox/internal/image"
	"github.com/sblmnl/agentbox/internal/state"
)

// posture states what is actually in force, on every invocation that starts a
// box. A workspace config outranks the user's own, so the guard against a repo
// quietly weakening someone's setup is not to refuse the value but to state
// the result.
func (c *Ctx) posture(plan *Plan) {
	if c.Opts.Quiet {
		return
	}
	net := plan.Policy.Mode
	if net == "proxy" {
		net = fmt.Sprintf("proxy (%d domain(s) allowed)", len(plan.Policy.Allow))
	}
	masked := "off"
	if plan.Masks != nil && len(plan.Masks.Entries) > 0 {
		masked = fmt.Sprintf("%s, %d path(s) hidden", plan.MaskMode, len(plan.Masks.Entries))
	} else if plan.Masks != nil {
		masked = plan.MaskMode + ", nothing matched"
	}
	fmt.Fprintf(c.Stderr, "agentbox: backend %s (tier %s) | egress %s | masking %s\n",
		plan.Backend.Name, plan.Backend.Tier, net, masked)
}

// CmdRun implements bare `agentbox` and `agentbox CMD...`.
func (c *Ctx) CmdRun(argv []string) (int, error) {
	meta, err := c.selectBox(true)
	if err != nil {
		return 0, err
	}
	plan, err := c.BuildPlan()
	if err != nil {
		return 0, err
	}
	c.emitPlanWarnings(plan)
	c.warnDrift(meta, plan)
	if c.Opts.Recreate {
		if err := c.recreate(meta, plan); err != nil {
			return 0, err
		}
	}

	be, err := c.activeBackend(meta)
	if err != nil {
		return 0, err
	}

	// Two phases, two locks. Creating networks, containers and persistent
	// state takes the exclusive lock: without it two invocations in one
	// workspace both see the box absent and both try to create it. The exec
	// that follows takes the shared lock, because concurrent commands in one
	// box are ordinary and holding the exclusive lock for the lifetime of a
	// shell would serialize them.
	lock, err := c.acquireRunLock(be, meta, plan)
	if err != nil {
		return 0, err
	}
	defer lock.Release()

	c.posture(plan)

	if len(argv) == 0 {
		argv = c.Cfg.Config.Box.DefaultCommand
	}
	code, err := be.Exec(plan.ResourceName, backend.ExecSpec{
		Argv:    argv,
		TTY:     stdinIsTTY() && stdoutIsTTY(), // only when both are terminals
		Workdir: plan.GuestWorkdir,
		Env:     plan.Env,
	})
	if err != nil {
		if hint := c.missingCommandHint(argv, err.Error()); hint != "" {
			return 0, Usagef("%s", hint)
		}
		return 0, Softwaref("%v", err)
	}
	// 126/127 is deliberately not hinted on: those codes are indistinguishable
	// from the same codes produced by a command that ran fine (`bash -c
	// 'nosuchtool'`, or make propagating a 127 out of a recipe). Guessing
	// there tells a user whose build is broken that bash is missing.
	return code, nil // in-box exit code returned verbatim
}

// missingCommandHint explains an in-box command that could not be started,
// naming the image the box was built from: agentbox installs nothing into a
// box on its own account, so that image is the only place the answer can be.
func (c *Ctx) missingCommandHint(argv []string, engineErr string) string {
	if len(argv) == 0 {
		return ""
	}
	// The engine's own words are the only evidence that the box is what
	// failed; without them the hint is wrong for every command that ran and
	// exited 126/127 on its own account.
	if !strings.Contains(engineErr, "not found") &&
		!strings.Contains(engineErr, "no such file") &&
		!strings.Contains(engineErr, "executable file not found") {
		return ""
	}
	cmd := argv[0]
	msg := fmt.Sprintf("%q is not in this box's image.\n\n", cmd)
	cfg := c.Cfg.Config
	switch {
	case cfg.Image.Ref != "":
		msg += fmt.Sprintf("The box runs [image].ref = %q, which agentbox uses verbatim.\n"+
			"Install %s in that image, or point [image].ref at one that has it.", cfg.Image.Ref, cmd)
	case cfg.Image.Dockerfile != "":
		msg += fmt.Sprintf("Add it to %s, then `agentbox --recreate --rebuild %s`.",
			c.relToWorkspace(cfg.Image.Dockerfile), cmd)
	}
	msg += "\n\nHaving a tool and being allowed to reach its endpoints are separate:\n" +
		"[network].allow only names who the box may talk to."
	return msg
}

// relToWorkspace shortens a path for a message when it sits inside the
// workspace, which is where a scaffolded agentbox.dockerfile lives.
func (c *Ctx) relToWorkspace(path string) string {
	if rel, err := filepath.Rel(c.Workspace, path); err == nil && !strings.HasPrefix(rel, "..") {
		return rel
	}
	return path
}

func (c *Ctx) recreate(meta *state.BoxMeta, plan *Plan) error {
	lock, err := c.Store.LockBoxExclusive(c.Key)
	if err != nil {
		return Softwaref("%v", err)
	}
	defer lock.Release()

	be, err := c.activeBackend(meta)
	if err == nil {
		_ = be.Remove(plan.ResourceName, true)
	}
	// Every field createBox freezes is refreshed, not a chosen subset: a
	// recreated box is built from current configuration by definition, so a
	// field left behind describes a box that no longer exists. ImageBuilt is
	// the one that bites — stale at true after a switch from
	// [image].dockerfile to [image].ref, it makes `rm` delete the user's own
	// pinned image.
	meta.ConfigDigest = c.ConfigDigest()
	meta.ImageRef = plan.Image.Ref
	meta.ImageBuilt = plan.Image.LocalBuild()
	meta.MaskDigest = plan.MaskDigest()
	meta.MaskMode = plan.MaskMode
	meta.Backend = plan.Backend.Name
	meta.Tier = string(plan.Backend.Tier)
	meta.MemoryLimit = c.Cfg.Config.Resources.Memory
	if err := c.Store.SaveBox(meta); err != nil {
		return Softwaref("%v", err)
	}
	return c.writeGeneratedArtifacts(plan)
}

// CmdUp creates and starts the box without running anything in it.
func (c *Ctx) CmdUp() error {
	meta, err := c.selectBox(true)
	if err != nil {
		return err
	}
	plan, err := c.BuildPlan()
	if err != nil {
		return err
	}
	c.emitPlanWarnings(plan)
	c.warnDrift(meta, plan)
	// --recreate is a global flag, so `up` honors it as bare `agentbox` does:
	// reusing the stale box right after warning about drift would be the
	// worst of both.
	if c.Opts.Recreate {
		if err := c.recreate(meta, plan); err != nil {
			return err
		}
	}
	be, err := c.activeBackend(meta)
	if err != nil {
		return err
	}
	// The same two-phase acquisition the run path uses, for the same reason:
	// `up` against a box that is already running has no lifecycle work to do,
	// and taking the exclusive lock to find that out would fail against a box
	// with sessions in it — the state `up` is most likely to be asked about.
	lock, err := c.acquireRunLock(be, meta, plan)
	if err != nil {
		return err
	}
	defer lock.Release()
	c.posture(plan)
	return nil
}

// CmdDown stops the box and removes its guest and networks. The persistent
// home and the box's identity survive, so `agentbox` brings back the same box
// rather than a fresh one — that is what separates `down` from `rm`.
func (c *Ctx) CmdDown() error {
	meta, err := c.selectBox(false)
	if err != nil {
		return err
	}
	lock, err := c.Store.LockBoxExclusive(c.Key)
	if err != nil {
		return Softwaref("%v", err)
	}
	defer lock.Release()

	be, err := c.activeBackend(meta)
	if err != nil {
		return err
	}
	if err := be.Remove(ResourceNameFor(c.Slug, c.Key), true); err != nil {
		return Softwaref("%v", err)
	}
	c.Notef("box stopped and removed; its home and configuration are kept (`agentbox rm` discards those too)")
	return nil
}

// CmdRm removes the box and everything it holds: guest, networks, persistent
// home volume, recorded state, and -- unless it is shared with another box --
// the image built for it.
func (c *Ctx) CmdRm(keepImage bool) error {
	meta, err := c.selectBox(false)
	if err != nil {
		return err
	}
	lock, err := c.Store.LockBoxExclusive(c.Key)
	if err != nil {
		return Softwaref("%v", err)
	}

	resource := ResourceNameFor(c.Slug, c.Key)
	be, beErr := c.activeBackend(meta)
	if beErr == nil {
		// keepState=false: the persistent home volume goes with the box.
		if err := be.Remove(resource, false); err != nil {
			lock.Release()
			return Softwaref("%v", err)
		}
	}

	switch {
	case keepImage || beErr != nil || meta.ImageRef == "":
	case !meta.ImageBuilt:
		// A pinned [image].ref is the user's image, not ours; agentbox only
		// reclaims what it built.
		c.Notef("image %s kept: agentbox did not build it ([image].ref)", meta.ImageRef)
	default:
		if shared, other := c.imageSharedWith(meta); shared {
			c.Notef("image %s kept: it is also used by the box for %s", meta.ImageRef, other)
		} else if err := be.RemoveImage(meta.ImageRef); err != nil {
			// A build cache or another tag can legitimately hold the image;
			// failing the whole removal over it would leave the box
			// half-removed, which is worse than a retained image.
			c.Notef("could not remove image %s: %v", meta.ImageRef, err)
		} else {
			c.Notef("removed image %s", meta.ImageRef)
		}
	}

	// Release before removing the directory the lock file lives in.
	lock.Release()
	if err := c.Store.RemoveBox(c.Key); err != nil {
		return Softwaref("%v", err)
	}
	c.Notef("removed the box for %s and everything it held", c.Workspace)
	return nil
}

// imageSharedWith reports whether another box references the same image, so
// `rm` never deletes an image out from under a box that is still using it.
func (c *Ctx) imageSharedWith(meta *state.BoxMeta) (bool, string) {
	boxes, err := c.Store.ListBoxes()
	if err != nil {
		// Unable to tell: assume shared. Keeping an image costs disk; removing
		// one another box needs costs that box its next start.
		return true, "another workspace (box list unreadable)"
	}
	for _, b := range boxes {
		if b.Key != meta.Key && b.ImageRef == meta.ImageRef {
			return true, b.WorkspaceRealpath
		}
	}
	return false, ""
}

// WriteBuildContext copies the project's [image].dockerfile into the cache dir
// and returns the build-context directory, named by the file's content digest.
// The context holds only the Dockerfile, so it must be self-contained:
// install via RUN rather than COPY from the host, and use [image].ref for an
// image whose build needs a context.
func (c *Ctx) WriteBuildContext() (string, error) {
	p := c.Cfg.Config.Image.Dockerfile
	if p == "" {
		return "", Configf("nothing to build: this project pins [image].ref, which agentbox uses verbatim and never builds")
	}
	df, err := os.ReadFile(p)
	if err != nil {
		return "", Configf("reading [image].dockerfile %q: %v", p, err)
	}
	digest := image.DockerfileDigest(df)
	dir := filepath.Join(state.CacheDir(), "build", digest)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", Softwaref("%v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), df, 0o600); err != nil {
		return "", Softwaref("%v", err)
	}
	return dir, nil
}

// CmdLogs shows box or proxy logs; --denied filters the proxy log to
// refused requests.
func (c *Ctx) CmdLogs(proxy, denied, follow bool) error {
	meta, err := c.selectBox(false)
	if err != nil {
		return err
	}
	be, err := c.activeBackend(meta)
	if err != nil {
		return err
	}
	resource := ResourceNameFor(c.Slug, c.Key)
	if denied {
		proxy = true
	}
	if !denied {
		return be.Logs(resource, proxy, follow)
	}
	// Denied filter: squid logs TCP_DENIED for refused requests.
	pr, pw, err := os.Pipe()
	if err != nil {
		return Softwaref("%v", err)
	}
	// The engine's stderr gets its own buffer rather than the pipe, where the
	// DENIED filter would swallow it: against a box whose sidecar is gone
	// (the ordinary state after `down`) that prints nothing and exits 0,
	// which reads as "no requests were ever denied".
	var engineErr bytes.Buffer
	done := make(chan error, 1)
	go func() {
		defer pw.Close()
		cmd := be.ProxyLogCmd(resource, follow)
		cmd.Stdout = pw
		cmd.Stderr = &engineErr
		done <- cmd.Run()
	}()
	sc := bufio.NewScanner(pr)
	for sc.Scan() {
		line := sc.Text()
		if strings.Contains(line, "DENIED") || strings.Contains(line, "/403") {
			fmt.Println(line)
		}
	}
	if err := <-done; err != nil {
		return Usagef("no proxy audit log for box %s: %s",
			resource, strings.TrimSpace(engineErr.String()))
	}
	return nil
}

func stdinIsTTY() bool  { return isTTY(os.Stdin) }
func stdoutIsTTY() bool { return isTTY(os.Stdout) }

func isTTY(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

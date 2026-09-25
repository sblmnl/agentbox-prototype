package app

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/sblmnl/agentbox/internal/backend"
	"github.com/sblmnl/agentbox/internal/config"
	"github.com/sblmnl/agentbox/internal/state"
)

// selectBox resolves the workspace's box. There is exactly one, keyed by the
// workspace root, so there is nothing to choose between and no default to
// keep pointing somewhere: standing in the directory is the selection.
// createIfMissing distinguishes the commands that may bring a box into being
// from the ones that may only address an existing one.
func (c *Ctx) selectBox(createIfMissing bool) (*state.BoxMeta, error) {
	if c.Store.BoxExists(c.Key) {
		meta, err := c.Store.LoadBox(c.Key)
		if err != nil {
			return nil, Softwaref("reading box metadata: %v", err)
		}
		return meta, nil
	}
	if !createIfMissing {
		return nil, Usagef("no box for this workspace yet; run `agentbox` or `agentbox up` to create one")
	}
	return c.createBox()
}

// createBox creates this workspace's box under its exclusive lock.
func (c *Ctx) createBox() (*state.BoxMeta, error) {
	lock, err := c.Store.LockBoxExclusive(c.Key)
	if err != nil {
		return nil, Softwaref("%v", err)
	}
	defer lock.Release()

	// A concurrent invocation may have created it while we waited.
	if c.Store.BoxExists(c.Key) {
		return c.Store.LoadBox(c.Key)
	}

	plan, err := c.BuildPlan()
	if err != nil {
		return nil, err
	}
	c.emitPlanWarnings(plan)

	meta := &state.BoxMeta{
		Key:               c.Key,
		WorkspaceRealpath: c.Workspace,
		Slug:              c.Slug,
		Backend:           plan.Backend.Name,
		Tier:              string(plan.Backend.Tier),
		ConfigDigest:      c.ConfigDigest(),
		ImageRef:          plan.Image.Ref,
		ImageBuilt:        plan.Image.LocalBuild(),
		MaskDigest:        plan.MaskDigest(),
		MaskMode:          plan.MaskMode,
		MemoryLimit:       c.Cfg.Config.Resources.Memory,
		CreatedAt:         time.Now().UTC(),
	}
	// Auto-selecting a higher tier silently changes boot time and filesystem
	// behavior; say so once per workspace, then stay quiet.
	if meta.Tier == string(backend.TierVM) && c.Cfg.Config.Security.Backend == "" {
		meta.VMTierNoticed = true
		fmt.Fprintln(c.Stderr, "notice: selected the vm backend (highest available isolation tier) for this box; boots take seconds and the workspace is shared via virtiofs. Pin the container tier with [security].backend = \"container\".")
	}
	if err := c.Store.SaveBox(meta); err != nil {
		return nil, Softwaref("%v", err)
	}
	if err := c.writeGeneratedArtifacts(plan); err != nil {
		return nil, err
	}
	c.Notef("created box for %s (backend %s, tier %s)", c.Workspace, meta.Backend, meta.Tier)
	return meta, nil
}

// writeGeneratedArtifacts persists masks.json, spec.json, and the proxy
// config under the box state dir. All are reconstructible.
func (c *Ctx) writeGeneratedArtifacts(plan *Plan) error {
	dir := c.Store.BoxDir(c.Key)
	if err := os.MkdirAll(filepath.Join(dir, "proxy"), 0o700); err != nil {
		return Softwaref("%v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "logs"), 0o700); err != nil {
		return Softwaref("%v", err)
	}
	if err := state.WriteJSONFile(filepath.Join(dir, "masks.json"), plan.Masks); err != nil {
		return Softwaref("%v", err)
	}
	if err := state.WriteJSONFile(filepath.Join(dir, "spec.json"), plan.Spec); err != nil {
		return Softwaref("%v", err)
	}
	if plan.Policy.Mode == "proxy" {
		// Both tiers run the same squid sidecar against the same generated
		// configuration; the tiers differ only in how the box addresses it.
		cfg := c.Cfg.Config
		conf, err := plan.Policy.SquidConfig(3128, cfg.Network.Proxy.ReadTimeout, cfg.Network.Proxy.RequestTimeout)
		if err != nil {
			return Configf("%v", err)
		}
		sc := state.GeneratedFileHeader("agentbox.toml") + conf
		// The path is fixed by BuildPlan; this only fills it in. The sidecar
		// bind-mounts it read-only, so it must be readable by the sidecar's
		// unprivileged uid rather than 0600 like the rest of the box state.
		if err := os.WriteFile(plan.Spec.ProxyConfigPath(), []byte(sc), 0o644); err != nil {
			return Softwaref("%v", err)
		}
	}
	return nil
}

// activeBackend instantiates the recorded backend for a box, honestly
// failing when it is not available on this host.
func (c *Ctx) activeBackend(meta *state.BoxMeta) (backend.Backend, error) {
	for _, av := range c.Availabilities() {
		if av.Name == meta.Backend {
			if !av.Available {
				return nil, Unavailablef("this box was created on backend %q, which is unavailable here: %s\n"+
					"Restore that backend, or rebuild the box on one that is available here with `--recreate` (the box's persistent home is kept).",
					meta.Backend, av.Reason)
			}
			switch av.Name {
			case "container":
				return backend.NewContainerBackend(av.Runtime), nil
			case "vm":
				return backend.NewVMBackend(av.Runtime, c.Store.Root), nil
			}
			return nil, Unavailablef("backend %q is not implemented in this build", av.Name)
		}
	}
	return nil, Unavailablef("this box records unknown backend %q", meta.Backend)
}

// warnDrift warns about configuration drift for a resolved box.
func (c *Ctx) warnDrift(meta *state.BoxMeta, plan *Plan) {
	var drifted []string
	if meta.ConfigDigest != c.ConfigDigest() {
		drifted = append(drifted, "configuration")
	}
	if meta.ImageRef != plan.Image.Ref {
		drifted = append(drifted, fmt.Sprintf("image (%s -> %s)", meta.ImageRef, plan.Image.Ref))
	}
	if meta.MaskDigest != plan.MaskDigest() {
		drifted = append(drifted, "mask set")
	}
	if plan.Reselect != "" {
		drifted = append(drifted, fmt.Sprintf("backend (created on %s; %s would be selected now)", meta.Backend, plan.Reselect))
	}
	if len(drifted) > 0 {
		// A box is deliberately not rebuilt out from under a running agent, so
		// drift is a warning — but one that only reports a mismatch leaves the
		// user re-running the same command against the same stale box, so it
		// names the remedy.
		fmt.Fprintf(c.Stderr, "warning: this box drifts from current configuration: %s\n"+
			"  the box keeps running as built; `agentbox --recreate` rebuilds it from current configuration\n",
			strings.Join(drifted, "; "))
	}
	if meta.HostGatewayOnBridge && plan.Policy != nil && plan.Policy.Mode != "open" {
		// The box has no route to the internet, but it does have one to this
		// machine, and the proxy never sees it. That is weaker than the mode's
		// name promises, so it is said every time rather than once.
		fmt.Fprintf(c.Stderr, "warning: this box's bridge carries the host's own address: services bound on the\n"+
			"  host (0.0.0.0) are reachable from inside the box, bypassing the egress proxy and its log.\n"+
			"  The engine that created it could not make a bridge without one — Docker 28+ can\n"+
			"  (gateway_mode_ipv4=isolated). Recreate the box on a newer engine to close it.\n")
	}
}

// shouldBuildImage decides whether ensureUp builds before starting. --rebuild
// is honored whether or not the box already exists in the runtime. A pinned
// [image].ref is never built, so there is nothing to do for a new box; asking
// for it explicitly is still routed to the build, where it is refused by name
// rather than ignored.
func shouldBuildImage(rebuild, localBuild, created bool) bool {
	return rebuild || (localBuild && !created)
}

// boxIsUp reports whether the box already exists in the runtime and is
// running, which is the case in which the run path has no lifecycle work to
// do. --rebuild is lifecycle work by definition, so it never reports up.
func (c *Ctx) boxIsUp(be backend.Backend, plan *Plan) bool {
	if c.Opts.Rebuild {
		return false
	}
	st, err := be.Inspect(plan.ResourceName)
	return err == nil && st.Running
}

// acquireRunLock brings the box up if it needs bringing up and returns the
// shared lock the exec then runs under.
//
// The lifecycle phase is conditional, and that is the whole point. A box that
// is already running needs nothing from it, but the shared run lock is held
// for the entire lifetime of an in-box command — an interactive agent, for
// hours — and flock(2) refuses LOCK_EX while any LOCK_SH is held. Taking the
// exclusive lock unconditionally therefore made every session after the first
// block on the sessions already inside the box and fail on lockTimeout, which
// is the exact serialization the two-phase split exists to avoid.
//
// Skipping the phase is safe rather than racy: `down`, `rm` and creation all
// take the exclusive lock, so once the shared lock is held the box cannot be
// torn down under it. Only the window between the probe and the acquisition is
// open, which is why the probe is repeated once the lock is held.
func (c *Ctx) acquireRunLock(be backend.Backend, meta *state.BoxMeta, plan *Plan) (*state.Lock, error) {
	if c.boxIsUp(be, plan) {
		lock, err := c.Store.LockBoxShared(c.Key)
		if err != nil {
			return nil, Softwaref("%v", err)
		}
		if c.boxIsUp(be, plan) {
			return lock, nil
		}
		// Stopped while we waited: fall through to the lifecycle phase, which
		// needs the exclusive lock this one would block.
		lock.Release()
	}

	upLock, err := c.Store.LockBoxExclusive(c.Key)
	if err != nil {
		return nil, Softwaref("%v", err)
	}
	err = c.ensureUp(be, meta, plan)
	upLock.Release()
	if err != nil {
		return nil, err
	}

	lock, err := c.Store.LockBoxShared(c.Key)
	if err != nil {
		return nil, Softwaref("%v", err)
	}
	return lock, nil
}

// ensureUp creates backend resources and starts the box. It runs under the
// exclusive box lock.
func (c *Ctx) ensureUp(be backend.Backend, meta *state.BoxMeta, plan *Plan) error {
	st, ierr := be.Inspect(plan.ResourceName)
	created := ierr == nil

	if shouldBuildImage(c.Opts.Rebuild, plan.Image.LocalBuild(), created) {
		if err := c.buildImage(be, plan, false); err != nil {
			return err
		}
		if created {
			// The guest was made from the old image and keeps running on it:
			// a container is not re-imaged in place. Saying so is the
			// difference between a rebuild that took effect and one that sits
			// unused in the image store.
			c.Notef("image rebuilt; this box still runs the image it was created from -- `agentbox --recreate` replaces the box with one built from it")
		}
	}

	if !created {
		// Not created yet in the runtime. Regenerate the derived artifacts
		// first: they are reconstructible by design and the box cannot be
		// created without them, so rebuilding beats failing on a state
		// directory someone cleaned out.
		if err := c.writeGeneratedArtifacts(plan); err != nil {
			return err
		}
		for _, step := range []struct {
			name string
			fn   func(*backend.BoxSpec) error
		}{
			{"prepare rootfs", be.PrepareRootfs},
			{"set up the workspace share", be.SetupShare},
			{"create networks", be.CreateNetwork},
			{"create persistent state", be.CreatePersistentState},
			{"create the box", be.Create},
		} {
			c.Verbosef("%s", step.name)
			if err := step.fn(plan.Spec); err != nil {
				return Softwaref("%v", err)
			}
		}
		// CreateNetwork learns whether this engine could keep the host off the
		// box's bridge. That is a property of the box as built, not of the
		// config, so it is frozen in metadata here and warned about on every
		// later invocation from there.
		if plan.Spec.HostGatewayOnBridge != meta.HostGatewayOnBridge {
			meta.HostGatewayOnBridge = plan.Spec.HostGatewayOnBridge
			if err := c.Store.SaveBox(meta); err != nil {
				return Softwaref("%v", err)
			}
		}
	} else if st.Running {
		return nil
	}
	if err := be.Start(plan.Spec); err != nil {
		return Softwaref("%v", err)
	}
	if cb, ok := be.(*backend.ContainerBackend); ok {
		if err := cb.VerifyWorkspaceWritable(plan.ResourceName, plan.Spec.Mount); err != nil && !c.Cfg.Config.Workspace.ReadOnly {
			return Softwaref("%v", err)
		}
	}
	return nil
}

// BuildArgsFor is the complete build-argument set for a plan's image build.
//
// uid/gid are passed so the project's [image].dockerfile can create the agent
// user at the invoking identity, which is half of the box image contract. A
// Dockerfile that ignores them still builds; its box then runs as whatever uid
// it baked, against a workspace owned by another.
//
// AGENTBOX_GUEST_ROOT is always set rather than only when root is granted, so
// that the two cases are distinguishable in the image tag: the scaffolded
// Dockerfile installs a setuid sudo with NOPASSWD:ALL under "allow", and an
// image carrying it must not be reused under a tier where root is not a
// boundary.
//
// It is exported and shared with plan building because the tag is derived from
// exactly these values: a second copy that drifted would produce a tag naming
// an image the build never made.
func BuildArgsFor(cfg *config.Config, guestRoot bool) map[string]string {
	root := "deny"
	if guestRoot {
		root = "allow"
	}
	args := map[string]string{
		"AGENTBOX_UID":        strconv.Itoa(os.Getuid()),
		"AGENTBOX_GID":        strconv.Itoa(os.Getgid()),
		"AGENTBOX_GUEST_ROOT": root,
	}
	for k, v := range cfg.Image.BuildArgs {
		args[k] = v
	}
	return args
}

func (c *Ctx) buildImage(be backend.Backend, plan *Plan, noCache bool) error {
	dir, err := c.WriteBuildContext()
	if err != nil {
		return err
	}
	c.Notef("building image %s", plan.Image.Ref)
	if err := be.BuildImage(dir, plan.Image.Ref, plan.BuildArgs, noCache); err != nil {
		return Softwaref("image build failed: %v", err)
	}
	return nil
}

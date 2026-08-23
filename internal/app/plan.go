package app

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/sblmnl/agentbox/internal/backend"
	"github.com/sblmnl/agentbox/internal/config"
	"github.com/sblmnl/agentbox/internal/identity"
	"github.com/sblmnl/agentbox/internal/image"
	"github.com/sblmnl/agentbox/internal/mask"
	"github.com/sblmnl/agentbox/internal/netpol"
	"github.com/sblmnl/agentbox/internal/share"
	"github.com/sblmnl/agentbox/internal/workspace"
)

// Plan is the full "what would this do" for the workspace's box. Building a
// plan never creates or starts anything, which is what lets --dry-run answer
// the question honestly: the plan printed is the plan enacted.
type Plan struct {
	Key          string               `json:"key"`
	ResourceName string               `json:"resource_name"` // see ResourceNameFor
	TreeRoot     string               `json:"tree_root"`
	Backend      backend.Availability `json:"backend"`
	// Reselect names the backend selection would pick from current
	// configuration when that is not the one this plan is enacted through --
	// which is to say, when an existing box was created on another. It is
	// reported as drift; it never changes the plan, because a box is enacted
	// through the backend it was created on.
	Reselect     string                  `json:"reselect,omitempty"`
	Floor        string                  `json:"isolation_floor"`
	Forced       string                  `json:"force_isolation,omitempty"`
	Image        image.Resolution        `json:"image"`
	BuildArgs    map[string]string       `json:"build_args,omitempty"`
	MaskMode     string                  `json:"mask_mode"`
	Masks        *mask.Set               `json:"masks"`
	Policy       *netpol.Policy          `json:"policy"`
	GuestWorkdir string                  `json:"guest_workdir"`
	Env          map[string]string       `json:"env"`
	Warnings     []string                `json:"warnings,omitempty"`
	Spec         *backend.BoxSpec        `json:"-"`
	Matcher      func(string, bool) bool `json:"-"`
	MaskSources  []mask.SourceBlob       `json:"-"`
}

// seamProbe is a test seam over share.SeamAvailable: whether this host
// can deliver the Layer 3 filtered share.
var seamProbe = share.SeamAvailable

// resolveMaskMode maps "auto" per tier: filter where available, else
// view. Requesting filter where it cannot be delivered is an error, not a
// downgrade; auto degrading to view returns a warning so the fallback is
// always visible, never silent.
func resolveMaskMode(mode string, tier backend.Tier) (resolved, warning string, err error) {
	switch mode {
	case "view":
		return "view", "", nil
	case "filter":
		if tier != backend.TierVM {
			return "", "", Configf("security.mask_mode = \"filter\" requires the vm tier; the container backend cannot filter at lookup time (forbids downgrading this silently)")
		}
		if ok, reason := seamProbe(); !ok {
			return "", "", Configf("security.mask_mode = \"filter\": %s; use \"view\" or \"auto\"", reason)
		}
		return "filter", "", nil
	default: // auto
		if tier == backend.TierVM {
			ok, reason := seamProbe()
			if ok {
				return "filter", "", nil
			}
			return "view", "mask_mode \"auto\" resolved to \"view\": " + reason, nil
		}
		return "view", "", nil
	}
}

// ResourceNameFor derives the engine resource name for a box. It is the
// single derivation: teardown decides what the engine holds for this box by
// matching against it, and a second copy that drifted would let it miss a
// live container or claim someone else's.
func ResourceNameFor(slug, key string) string {
	digest := key[strings.LastIndex(key, "-")+1:]
	return backend.ResourcePrefix + identity.TruncateForLimit(slug, digest, 63)
}

// BuildPlan computes everything needed to create or inspect the box without
// touching runtime state.
func (c *Ctx) BuildPlan() (*Plan, error) { return c.buildPlan(false) }

// BuildPlanLenient is for the inspection paths (`config`, `--dry-run`), which
// answer "what would this do" and must work before any backend exists.
// Selection failure degrades to a hypothetical backend at the floor tier
// instead of exit 69; creation paths stay strict.
func (c *Ctx) BuildPlanLenient() (*Plan, error) { return c.buildPlan(true) }

// planFor picks the strictness a command needs: lenient under --dry-run,
// strict otherwise.
//
// A dry run changes nothing, so refusing to produce one is refusing to answer
// a question. The box whose backend has since gone missing -- Docker stopped
// after the box was created -- is exactly when "what would this do" is worth
// asking, and exiting 69 with no plan there hides the answer behind the
// problem the user is trying to diagnose. The refusal is not lost: the plan
// reports the unsatisfiable floor as a warning of its own.
func (c *Ctx) planFor() (*Plan, error) {
	if c.Opts.DryRun {
		return c.BuildPlanLenient()
	}
	return c.BuildPlan()
}

// recordedBackend returns the availability of the backend this workspace's
// existing box was created on, if there is one and this invocation is not
// about to replace it.
func (c *Ctx) recordedBackend() (backend.Availability, bool) {
	if c.Opts.Recreate || c.Store == nil || !c.Store.BoxExists(c.Key) {
		return backend.Availability{}, false
	}
	meta, err := c.Store.LoadBox(c.Key)
	if err != nil {
		return backend.Availability{}, false
	}
	for _, av := range c.Availabilities() {
		if av.Name == meta.Backend {
			// Availability is reported whether or not the backend works here;
			// an unavailable one produces the honest error in activeBackend,
			// which names the backend and what would restore it.
			return av, true
		}
	}
	return backend.Availability{
		Name: meta.Backend, Tier: backend.Tier(meta.Tier),
		Reason: "this box records a backend this build does not implement",
	}, true
}

func (c *Ctx) buildPlan(lenient bool) (*Plan, error) {
	cfg := c.Cfg.Config
	p := &Plan{Floor: cfg.Security.MinIsolation}

	// Backend selection.
	floor := backend.Tier(cfg.Security.MinIsolation)
	forced := backend.Tier("")
	if c.Opts.ForceIsolation != "" {
		// Recorded only where it actually lowers the floor. --force-isolation
		// vm on a container-floor project raises it, which is not the thing
		// the recorded override exists to warn about on every invocation, and
		// saying "this box runs BELOW the declared floor" about it would be
		// false.
		forced = backend.Tier(c.Opts.ForceIsolation)
		if !backend.Meets(forced, floor) {
			p.Forced = c.Opts.ForceIsolation
		}
	}
	av, err := backend.Select(backend.SelectionInput{
		Floor:          floor,
		ForcedTier:     forced,
		RequestedName:  cfg.Security.Backend,
		Availabilities: c.Availabilities(),
	})
	if err != nil {
		nb, isNB := err.(*backend.ErrNoBackend)
		if !isNB {
			return nil, Softwaref("%v", err)
		}
		if !lenient {
			return nil, Unavailablef("%s", nb.Error())
		}
		av = backend.Availability{
			Name: "none", Tier: floor,
			Available: false, Reason: nb.Error(),
		}
		p.Warnings = append(p.Warnings, "no backend satisfies the isolation floor on this host; the plan below assumes the floor tier ("+nb.Error()+")")
	}

	// Selection is a creation-time decision, frozen in the box's meta.json:
	// an existing box is enacted through the backend it was created on, so the
	// plan -- and every tier-dependent field of the spec built from it -- has
	// to describe *that* backend rather than the one selection picks today.
	// Re-selecting on every invocation is how a host that gained a Kata
	// runtime came to hand the container backend a vm-tier spec, and fail
	// creating a box over a change the user never made. --recreate is the one
	// case that re-selects, because rebuilding from current configuration is
	// exactly what it is for.
	if pinned, ok := c.recordedBackend(); ok {
		if pinned.Name != av.Name {
			p.Reselect = av.Name
			if !lenient && !backend.Meets(pinned.Tier, floor) && forced == "" {
				return nil, Unavailablef(
					"this box was created on backend %q (tier %s), which is below the isolation floor %q this project now declares.\n"+
						"`agentbox --recreate` rebuilds it on a backend that meets the floor (its persistent home is kept).",
					pinned.Name, pinned.Tier, floor)
			}
		}
		av = pinned
	}
	p.Backend = av

	// The box mounts the workspace itself. There is no separate tree to
	// materialize: a second box on the same project is a second workspace
	// root (`git worktree add`), which agentbox sees as a different project
	// entirely and gives its own box, branch and all.
	p.TreeRoot = c.Workspace
	p.Key = c.Key
	p.ResourceName = ResourceNameFor(c.Slug, c.Key)

	// Mask mode and mask set.
	maskMode, maskWarn, err := resolveMaskMode(cfg.Security.MaskMode, av.Tier)
	if err != nil {
		return nil, err
	}
	p.MaskMode = maskMode
	if maskWarn != "" {
		p.Warnings = append(p.Warnings, maskWarn)
	}
	if c.Opts.NoMask {
		p.Masks = &mask.Set{TreeRoot: p.TreeRoot, Mode: maskMode}
		p.Warnings = append(p.Warnings, "--no-mask: the mask set is empty by explicit request")
	} else {
		userGlobal := filepath.Join(config.UserConfigDir(), "agentignore")
		// One read serves every layer: the matcher compiled here and the
		// pattern contents frozen into the share daemon spec under filter
		// mode come from the same bytes, so they cannot diverge.
		blobs, err := mask.ReadSources(userGlobal, p.TreeRoot, cfg.Masking.IgnoreFiles)
		if err != nil {
			return nil, Configf("%v", err)
		}
		matcher, sources, err := mask.MatcherFromSources(blobs)
		if err != nil {
			return nil, Configf("%v", err)
		}
		p.MaskSources = blobs
		set, err := mask.Compute(p.TreeRoot, matcher, maskMode, sources)
		if err != nil {
			return nil, Softwaref("computing mask set: %v", err)
		}
		set.TreeRoot = p.TreeRoot
		p.Masks = set
		p.Matcher = mask.FilterFn(matcher)
	}

	// Egress policy.
	pol, err := netpol.Resolve(cfg.Network.Mode, cfg.Network.Allow, cfg.Network.Deny, cfg.Network.Audit)
	if err != nil {
		return nil, Configf("%v", err)
	}
	p.Policy = pol

	// Image. A project that names none is an error, not a project agentbox
	// picks one for. The build arguments are resolved first because the tag
	// is derived from them as well as from the Dockerfile: the same file built
	// with AGENTBOX_GUEST_ROOT=allow is a different image.
	guestRoot := av.Tier == backend.TierVM && cfg.Security.VM.GuestRoot == "allow"
	p.BuildArgs = BuildArgsFor(cfg, guestRoot)
	img, err := image.Resolve(cfg, p.BuildArgs)
	if err != nil {
		return nil, Configf("%v", err)
	}
	p.Image = img
	p.Warnings = append(p.Warnings, p.Image.Warnings...)

	// Environment: [variables] and passthrough, plus the proxy variables in
	// both casings. Nothing is added on the box's behalf -- no telemetry
	// opt-outs, no tool-specific variables. A variable the box sees is one
	// this project asked for.
	env := map[string]string{}
	for k, v := range cfg.Variables {
		env[k] = v
	}
	for _, k := range append(append([]string{}, cfg.Passthrough...), c.Opts.EnvPassthrough...) {
		if v, ok := lookupEnviron(k); ok {
			env[k] = v
		}
	}
	p.Env = env
	p.GuestWorkdir = workspace.GuestWorkdir(cfg.Workspace.Mount, c.Workspace, c.StartDir)

	// Backend-neutral box spec.
	spec := &backend.BoxSpec{
		BoxID:        p.Key,
		ResourceName: p.ResourceName,
		ImageRef:     p.Image.Ref,
		TreeRoot:     p.TreeRoot,
		Mount:        cfg.Workspace.Mount,
		Workdir:      p.GuestWorkdir,
		ReadOnly:     cfg.Workspace.ReadOnly,
		Policy:       pol,
		Env:          env,
		Memory:       cfg.Resources.Memory,
		CPUs:         cfg.Resources.CPUs,
		Pids:         cfg.Resources.Pids,
		TmpfsSize:    cfg.Resources.TmpfsSize,
		Nofile:       cfg.Resources.Nofile,
		GuestRoot:    guestRoot,

		StateDir: c.Store.BoxDir(c.Key),

		ProxyReadTimeout:    cfg.Network.Proxy.ReadTimeout,
		ProxyRequestTimeout: cfg.Network.Proxy.RequestTimeout,
	}
	// The scoped tables are carried only to the tier that reads them, which is
	// the config's own scoping expressed in the spec.
	switch av.Tier {
	case backend.TierVM:
		spec.NestedDocker = cfg.Security.VM.NestedDocker
		spec.MemoryBacking = cfg.Security.VM.MemoryBacking
	case backend.TierContainer:
		spec.ReadOnlyRoot = cfg.Security.Container.ReadOnlyRoot
		spec.NoNewPrivileges = cfg.Security.Container.NoNewPrivileges
		spec.CapDrop = cfg.Security.Container.CapDrop
		spec.CapAdd = cfg.Security.Container.CapAdd
		spec.Userns = cfg.Security.Container.Userns
		spec.Seccomp = cfg.Security.Container.Seccomp
	}
	spec.MaskMode = p.MaskMode
	spec.MaskSources = p.MaskSources
	if p.Masks != nil {
		spec.MaskPlan = p.Masks.Layer0Plan(cfg.Workspace.Mount, cfg.Masking.TmpfsSize, cfg.Masking.FilesReadonly)
	}
	if pol.Mode == netpol.ModeProxy {
		// The generated squid.conf lives at a path derived from the box key,
		// so it is set here rather than when the file happens to be written.
		// A plan built for `up` or `run` is not the plan that created the box,
		// and a spec that only knew its own proxy config on the creating plan
		// would hand the engine an empty --mount source on every later start.
		spec.SetProxyConfigPath(filepath.Join(c.Store.BoxDir(c.Key), "proxy", "squid.conf"))
		if av.Tier == backend.TierContainer {
			// The container tier reaches its sidecar by container DNS name.
			// The vm tier cannot -- the engine's embedded resolver is
			// unreachable from a VM guest -- so its backend sets ProxyEnv from
			// the pinned sidecar IP once the box subnet is allocated.
			spec.ProxyEnv = netpol.ProxyEnv("http://" + p.ResourceName + "-proxy:3128")
		}
	}
	p.Spec = spec
	return p, nil
}

// MaskDigest hashes what is frozen for drift comparison. Under view mode
// that is the computed entry list — the mounts are fixed at creation.
// Under filter mode entries come and go live by design (a new .env is
// masked the moment it appears), so the frozen input is the pattern
// sources the daemon compiled; only a pattern change is drift.
func (p *Plan) MaskDigest() string {
	var blob []byte
	if p.MaskMode == "filter" {
		blob, _ = json.Marshal(p.MaskSources)
	} else {
		blob, _ = json.Marshal(p.Masks.Entries)
	}
	sum := sha256.Sum256(blob)
	return hex.EncodeToString(sum[:])
}

func lookupEnviron(key string) (string, bool) { return os.LookupEnv(key) }

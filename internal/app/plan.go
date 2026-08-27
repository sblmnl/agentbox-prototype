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
// plan never creates or starts anything.
type Plan struct {
	Key          string
	ResourceName string // see ResourceNameFor
	TreeRoot     string
	Backend      backend.Availability
	// Reselect names the backend selection would pick from current
	// configuration when that is not the one this plan is enacted through:
	// an existing box was created on another. It is reported as drift and
	// never changes the plan.
	Reselect     string
	Image        image.Resolution
	BuildArgs    map[string]string
	MaskMode     string
	Masks        *mask.Set
	Policy       *netpol.Policy
	GuestWorkdir string
	Env          map[string]string
	Warnings     []string
	Spec         *backend.BoxSpec
	MaskSources  []mask.SourceBlob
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

// BuildPlanLenient is for `status`, which reports on a box and must work
// before any backend exists. Selection failure degrades to a hypothetical
// backend at the floor tier instead of exit 69; creation paths stay strict.
func (c *Ctx) BuildPlanLenient() (*Plan, error) { return c.buildPlan(true) }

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
	p := &Plan{}

	// Backend selection.
	floor := backend.Tier(cfg.Security.MinIsolation)
	av, err := backend.Select(backend.SelectionInput{
		Floor:          floor,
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
	// an existing box is enacted through the backend it was created on, so
	// the plan — and every tier-dependent field of the spec built from it —
	// describes that backend rather than the one selection picks today.
	// --recreate is the one case that re-selects.
	if pinned, ok := c.recordedBackend(); ok {
		if pinned.Name != av.Name {
			p.Reselect = av.Name
			if !lenient && !backend.Meets(pinned.Tier, floor) {
				return nil, Unavailablef(
					"this box was created on backend %q (tier %s), which is below the isolation floor %q this project now declares.\n"+
						"`agentbox --recreate` rebuilds it on a backend that meets the floor (its persistent home is kept).",
					pinned.Name, pinned.Tier, floor)
			}
		}
		av = pinned
	}
	p.Backend = av

	// The box mounts the workspace itself. A second box on the same project
	// is a second workspace root (`git worktree add`), which agentbox sees as
	// a different project entirely.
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
	userGlobal := filepath.Join(config.UserConfigDir(), "agentignore")
	// One read serves every layer: the matcher compiled here and the pattern
	// contents frozen into the share daemon spec under filter mode come from
	// the same bytes, so they cannot diverge.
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

	// Egress policy.
	pol, err := netpol.Resolve(cfg.Network.Mode, cfg.Network.Allow, cfg.Network.Deny, cfg.Network.Audit)
	if err != nil {
		return nil, Configf("%v", err)
	}
	p.Policy = pol

	// Image. Build arguments are resolved first because the tag derives from
	// them as well as from the Dockerfile: the same file built with
	// AGENTBOX_GUEST_ROOT=allow is a different image.
	guestRoot := av.Tier == backend.TierVM && cfg.Security.VM.GuestRoot == "allow"
	p.BuildArgs = BuildArgsFor(cfg, guestRoot)
	img, err := image.Resolve(cfg, p.BuildArgs)
	if err != nil {
		return nil, Configf("%v", err)
	}
	p.Image = img
	p.Warnings = append(p.Warnings, p.Image.Warnings...)

	// Environment: [variables] and passthrough. Nothing is added on the box's
	// behalf — no telemetry opt-outs, no tool-specific variables. A variable
	// the box sees is one this project asked for.
	env := map[string]string{}
	for k, v := range cfg.Variables {
		env[k] = v
	}
	for _, k := range cfg.Passthrough {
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

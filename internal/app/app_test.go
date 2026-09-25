package app

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sblmnl/agentbox/internal/backend"
	"github.com/sblmnl/agentbox/internal/config"
	"github.com/sblmnl/agentbox/internal/state"
)

// testUserConfig sets every required key except the ones a test is likely to
// be about ([image], and anything the workspace file overrides). It is applied
// as the *user* layer, which is how a real user with a global config sees it:
// agentbox has no defaults, so without something like this every test would
// have to carry two dozen keys it does not care about.
const testUserConfig = `

[box]
default_command = ["bash", "-l"]

[workspace]
mount    = "/workspace"
readonly = false

[network]
mode            = "proxy"
audit           = true

[network.proxy]
read_timeout    = "1h"
request_timeout = "5m"

[resources]
memory     = "8g"
cpus       = 4
pids       = 4096
tmpfs_size = "4g"
nofile     = 65536

[security]
min_isolation = "container"
mask_mode     = "auto"

[security.container]
read_only_root    = true
no_new_privileges = true
cap_drop          = ["ALL"]
userns            = "auto"
seccomp           = "default"

[security.vm]
guest_root     = "allow"
nested_docker  = false
memory_backing = "balloon"

[masking]
ignore_files   = [".agentignore"]
tmpfs_size     = "1m"
files_readonly = true
`

func testEnv(t *testing.T, wsFiles map[string]string, avail []backend.Availability) (*Options, string) {
	t.Helper()
	ws := t.TempDir()

	// The user layer, from a config dir this test owns.
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	if err := os.MkdirAll(filepath.Join(xdg, "agentbox"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(xdg, "agentbox", "config.toml"), []byte(testUserConfig), 0o644); err != nil {
		t.Fatal(err)
	}

	for p, content := range wsFiles {
		// Every box needs an image and agentbox invents none, so a workspace
		// config that is not about the image gets one pointing at a Dockerfile
		// written beside it.
		if p == "agentbox.toml" && !strings.Contains(content, "[image]") {
			content += "\n[image]\ndockerfile = \"" + DockerfileName + "\"\n"
			if _, ok := wsFiles[DockerfileName]; !ok {
				if err := os.WriteFile(filepath.Join(ws, DockerfileName), []byte("FROM ubuntu:26.04\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}
		full := filepath.Join(ws, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	stateRoot := t.TempDir()
	nullf, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { nullf.Close() })
	opts := &Options{
		Workspace:     ws,
		StateRoot:     stateRoot,
		Availabilties: avail,
		Stderr:        nullf,
		Quiet:         true,
	}
	return opts, ws
}

// captureStderr redirects a test context's diagnostics to a file and returns
// a reader for whatever landed there.
func captureStderr(t *testing.T, opts *Options) func() string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	opts.Stderr = f
	return func() string {
		b, err := os.ReadFile(f.Name())
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
}

// seedBox writes box metadata directly, so a command takes the "box already
// exists" path without an engine anywhere in reach.
func seedBox(t *testing.T, c *Ctx) {
	t.Helper()
	if err := c.Store.SaveBox(&state.BoxMeta{
		Key:               c.Key,
		WorkspaceRealpath: c.Workspace,
		Slug:              c.Slug,
		Backend:           "container",
		Tier:              "container",
	}); err != nil {
		t.Fatal(err)
	}
}

func containerOnly() []backend.Availability {
	return []backend.Availability{
		{Name: "container", Tier: backend.TierContainer, Available: true, Runtime: "docker"},
		{Name: "vm", Tier: backend.TierVM, Available: false, Reason: "no /dev/kvm on this host"},
	}
}

func bothTiers() []backend.Availability {
	return []backend.Availability{
		{Name: "container", Tier: backend.TierContainer, Available: true, Runtime: "docker"},
		{Name: "vm", Tier: backend.TierVM, Available: true, Runtime: "docker/kata"},
	}
}

// noBackends is a host where neither tier can be used -- the engine was
// stopped after the box was created.
func noBackends() []backend.Availability {
	return []backend.Availability{
		{Name: "container", Tier: backend.TierContainer, Available: false, Reason: "docker daemon is not running"},
		{Name: "vm", Tier: backend.TierVM, Available: false, Reason: "no /dev/kvm on this host"},
	}
}

func TestVMAutoSelection(t *testing.T) {
	opts, _ := testEnv(t, map[string]string{"agentbox.toml": ""}, bothTiers())
	c, err := Resolve(opts)
	if err != nil {
		t.Fatal(err)
	}
	meta, err := c.createBox()
	if err != nil {
		t.Fatal(err)
	}
	if meta.Backend != "vm" || meta.Tier != "vm" {
		t.Fatalf("auto-selection must take the highest tier, got %s/%s", meta.Backend, meta.Tier)
	}
	if !meta.VMTierNoticed {
		t.Error("the one-time higher-tier notice must be recorded")
	}
}

func TestVMMaskModeHonesty(t *testing.T) {
	setSeam := func(t *testing.T, ok bool, reason string) {
		prev := seamProbe
		seamProbe = func() (bool, string) { return ok, reason }
		t.Cleanup(func() { seamProbe = prev })
	}

	t.Run("seam unavailable: auto falls back to view with a warning", func(t *testing.T) {
		setSeam(t, false, "not running as root")
		opts, _ := testEnv(t, map[string]string{"agentbox.toml": ""}, bothTiers())
		c, err := Resolve(opts)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := c.BuildPlan()
		if err != nil {
			t.Fatal(err)
		}
		if plan.Backend.Name != "vm" || plan.MaskMode != "view" {
			t.Fatalf("auto must resolve to view without the seam, got %s/%s", plan.Backend.Name, plan.MaskMode)
		}
		warned := false
		for _, w := range plan.Warnings {
			if strings.Contains(w, "view") && strings.Contains(w, "not running as root") {
				warned = true
			}
		}
		if !warned {
			t.Errorf("the auto->view fallback must be warned about, naming the reason; warnings: %v", plan.Warnings)
		}
	})

	t.Run("seam unavailable: explicit filter is a config error, not a downgrade", func(t *testing.T) {
		setSeam(t, false, "not running as root")
		opts, _ := testEnv(t, map[string]string{
			"agentbox.toml": "[security]\nmask_mode = \"filter\"\n",
		}, bothTiers())
		c, err := Resolve(opts)
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.BuildPlan()
		ee, ok := err.(*ExitError)
		if !ok || ee.Code != ExConfig {
			t.Fatalf("explicit filter without the seam must be a config error, got %v", err)
		}
	})

	t.Run("seam available: auto resolves to filter, silently is fine (an upgrade)", func(t *testing.T) {
		setSeam(t, true, "")
		opts, _ := testEnv(t, map[string]string{"agentbox.toml": ""}, bothTiers())
		c, err := Resolve(opts)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := c.BuildPlan()
		if err != nil {
			t.Fatal(err)
		}
		if plan.Backend.Name != "vm" || plan.MaskMode != "filter" {
			t.Fatalf("auto must resolve to filter with the seam available, got %s/%s", plan.Backend.Name, plan.MaskMode)
		}
	})

	t.Run("explicit filter under the container tier stays an error", func(t *testing.T) {
		setSeam(t, true, "")
		opts, _ := testEnv(t, map[string]string{
			"agentbox.toml": "[security]\nmask_mode = \"filter\"\nbackend = \"container\"\n",
		}, bothTiers())
		c, err := Resolve(opts)
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.BuildPlan()
		ee, ok := err.(*ExitError)
		if !ok || ee.Code != ExConfig {
			t.Fatalf("filter under container must be a config error, got %v", err)
		}
	})
}

// Both tiers run the same squid sidecar against the same generated
// configuration. What makes one topology serve both is that a Kata guest can
// reach a sibling container by IP.
func TestProxyTopologyIsSharedAcrossTiers(t *testing.T) {
	for _, avail := range []struct {
		name  string
		avail []backend.Availability
	}{
		{"container", containerOnly()},
		{"vm", bothTiers()},
	} {
		t.Run(avail.name, func(t *testing.T) {
			opts, _ := testEnv(t, map[string]string{
				"agentbox.toml": "[network]\nmode = \"proxy\"\n",
			}, avail.avail)
			c, err := Resolve(opts)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.createBox(); err != nil {
				t.Fatal(err)
			}
			// Every proxy-mode box gets a generated squid.conf, whatever the tier.
			conf := filepath.Join(c.Store.BoxDir(c.Key), "proxy", "squid.conf")
			blob, err := os.ReadFile(conf)
			if err != nil {
				t.Fatalf("proxy mode must generate a squid.conf: %v", err)
			}
			if !strings.Contains(string(blob), "http_access deny all") {
				t.Error("generated squid config must end in a terminal deny")
			}
		})
	}
}

func TestIsolationFloorExit69(t *testing.T) {
	opts, _ := testEnv(t, map[string]string{
		"agentbox.toml": "[security]\nmin_isolation = \"vm\"\n",
	}, containerOnly())
	c, err := Resolve(opts)
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.createBox()
	ee, ok := err.(*ExitError)
	if !ok || ee.Code != ExUnavailable {
		t.Fatalf("want exit %d, got %v", ExUnavailable, err)
	}
	if !strings.Contains(ee.Msg, "kvm") {
		t.Errorf("diagnostic must name what is missing: %s", ee.Msg)
	}
	// Nothing was created.
	if c.Store.BoxExists(c.Key) {
		t.Error("no box may be recorded on floor refusal")
	}
}

// The isolation floor is declared in the config and nothing on the command
// line can lower it. A vm-floor project on a container-only host refuses, and
// keeps refusing: there is no escape hatch to reach for.
func TestNoFlagCanLowerTheFloor(t *testing.T) {
	opts, _ := testEnv(t, map[string]string{
		"agentbox.toml": "[security]\nmin_isolation = \"vm\"\n",
	}, containerOnly())
	c, err := Resolve(opts)
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.createBox()
	ee, ok := err.(*ExitError)
	if !ok || ee.Code != ExUnavailable {
		t.Fatalf("an unsatisfiable floor must be exit %d, got %v", ExUnavailable, err)
	}
	if c.Store.BoxExists(c.Key) {
		t.Error("no box may be recorded when the floor cannot be met")
	}
}

// Two invocations racing to create the workspace's box must converge on one
// box, not two half-built ones.
func TestConcurrentCreation(t *testing.T) {
	opts, _ := testEnv(t, map[string]string{"agentbox.toml": ""}, containerOnly())

	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c, err := Resolve(opts)
			if err != nil {
				errs[i] = err
				return
			}
			_, errs[i] = c.createBox()
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("creation %d failed: %v", i, err)
		}
	}
	st := state.Open(opts.StateRoot)
	boxes, err := st.ListBoxes()
	if err != nil {
		t.Fatal(err)
	}
	if len(boxes) != 1 {
		t.Errorf("concurrent creation produced %d boxes, want exactly 1", len(boxes))
	}
}

func TestDriftDetection(t *testing.T) {
	opts, ws := testEnv(t, map[string]string{
		"agentbox.toml": "[network]\nmode = \"proxy\"\n",
	}, containerOnly())
	c, err := Resolve(opts)
	if err != nil {
		t.Fatal(err)
	}
	meta, err := c.createBox()
	if err != nil {
		t.Fatal(err)
	}
	if meta.ConfigDigest != c.ConfigDigest() {
		t.Fatal("fresh box must not drift")
	}
	// Change the workspace config; digest must move.
	if err := os.WriteFile(filepath.Join(ws, "agentbox.toml"),
		[]byte("[network]\nmode = \"off\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c2, err := Resolve(opts)
	if err != nil {
		t.Fatal(err)
	}
	if meta.ConfigDigest == c2.ConfigDigest() {
		t.Error("config change must change the digest")
	}
}

// Two workspaces -- including a git worktree beside its main checkout, which
// is how a project gets a second box -- must never share a container name or
// a state directory.
func TestInterWorkspaceSeparation(t *testing.T) {
	files := map[string]string{
		"agentbox.toml": "",
		".agentignore":  ".env\n",
		".env":          "S=1",
	}
	optsA, _ := testEnv(t, files, containerOnly())
	optsB, _ := testEnv(t, files, containerOnly())
	// Share one state root, so a collision would actually collide.
	optsB.StateRoot = optsA.StateRoot

	ca, err := Resolve(optsA)
	if err != nil {
		t.Fatal(err)
	}
	cb, err := Resolve(optsB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ca.createBox(); err != nil {
		t.Fatal(err)
	}
	if _, err := cb.createBox(); err != nil {
		t.Fatal(err)
	}
	pa, err := ca.BuildPlanLenient()
	if err != nil {
		t.Fatal(err)
	}
	pb, err := cb.BuildPlanLenient()
	if err != nil {
		t.Fatal(err)
	}
	if pa.ResourceName == pb.ResourceName {
		t.Error("derived resource names must differ per workspace")
	}
	if ca.Store.BoxDir(ca.Key) == cb.Store.BoxDir(cb.Key) {
		t.Error("box state dirs must differ per workspace")
	}
	for _, c := range []*Ctx{ca, cb} {
		if _, err := os.Stat(filepath.Join(c.Store.BoxDir(c.Key), "masks.json")); err != nil {
			t.Errorf("masks.json missing for %s", c.Key)
		}
	}
}

// Generated artifacts are reconstructible and carry provenance; the
// workspace is never written during run-adjacent operations.
func TestWorkspaceNotWritten(t *testing.T) {
	opts, ws := testEnv(t, map[string]string{"agentbox.toml": ""}, containerOnly())
	before := listDir(t, ws)
	c, err := Resolve(opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.createBox(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.BuildPlanLenient(); err != nil {
		t.Fatal(err)
	}
	after := listDir(t, ws)
	if before != after {
		t.Errorf("workspace modified: before=%q after=%q", before, after)
	}
}

func listDir(t *testing.T, dir string) string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	return strings.Join(names, ",")
}

// The mask set must reflect the workspace the box actually mounts, and
// .agentignore matches must land in it. This is the plumbing that the whole
// masking story rests on, so it is asserted end to end at the plan level.
func TestMaskSetCoversIgnoredFiles(t *testing.T) {
	opts, _ := testEnv(t, map[string]string{
		"agentbox.toml":   "",
		".agentignore":    ".env\nsecrets/\n",
		".env":            "TOKEN=1",
		"secrets/key.pem": "x",
		"src/main.go":     "package main",
	}, containerOnly())
	c, err := Resolve(opts)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := c.BuildPlan()
	if err != nil {
		t.Fatal(err)
	}
	var masked []string
	for _, e := range plan.Masks.Entries {
		masked = append(masked, e.Path)
	}
	joined := strings.Join(masked, ",")
	if !strings.Contains(joined, ".env") {
		t.Errorf(".env must be masked, got %v", masked)
	}
	if !strings.Contains(joined, "secrets") {
		t.Errorf("secrets/ must be masked, got %v", masked)
	}
	if strings.Contains(joined, "main.go") {
		t.Errorf("ordinary source must not be masked, got %v", masked)
	}
}

// Masking is not optional. There is no flag that empties the mask set, so a
// secret matched by the patterns is hidden on every invocation.
func TestMaskingCannotBeDisabledFromTheCommandLine(t *testing.T) {
	opts, _ := testEnv(t, map[string]string{
		"agentbox.toml": "",
		".agentignore":  ".env\n",
		".env":          "TOKEN=1",
	}, containerOnly())
	c, err := Resolve(opts)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := c.BuildPlan()
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Masks.Entries) == 0 {
		t.Fatal(".env matches the ignore file; it must be masked")
	}
	var masked bool
	for _, e := range plan.Masks.Entries {
		if strings.HasSuffix(e.Path, ".env") {
			masked = true
		}
	}
	if !masked {
		t.Errorf(".env is not in the mask set: %v", plan.Masks.Entries)
	}
}

// state lock: the lock file records the holder pid for the timeout diagnostic.
func TestLockRecordsHolder(t *testing.T) {
	st := state.Open(t.TempDir())
	lock, err := st.LockBoxExclusive("k")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	data, err := os.ReadFile(filepath.Join(st.BoxDir("k"), "lock"))
	if err != nil || len(data) == 0 {
		t.Fatalf("lock file must record the holder pid: %v", err)
	}
}

// The most likely first-run mistake: a project that allows the agent's
// *egress* in a box whose image never installed it. The runtime answers "the
// file claude was not found" attached to a container id, which says nothing
// about either -- so agentbox has to, and it has to point at the image,
// because that is the only place the answer can be.
func TestMissingCommandHintPointsAtTheImage(t *testing.T) {
	t.Run("project's own dockerfile", func(t *testing.T) {
		opts, _ := testEnv(t, map[string]string{
			"agentbox.toml":       "[image]\ndockerfile = \"agentbox.dockerfile\"\n",
			"agentbox.dockerfile": "FROM ubuntu:26.04\n",
		}, containerOnly())
		c, err := Resolve(opts)
		if err != nil {
			t.Fatal(err)
		}
		hint := c.missingCommandHint([]string{"claude"}, "not found")
		if !strings.Contains(hint, "agentbox.dockerfile") {
			t.Errorf("hint must name the file the user edits:\n%s", hint)
		}
		if !strings.Contains(hint, "--rebuild") {
			t.Errorf("editing the Dockerfile needs a rebuild; hint must say so:\n%s", hint)
		}
		// Allowing an agent's endpoints is not installing it, and the two are
		// confused often enough to be worth a sentence.
		if !strings.Contains(hint, "[network].allow") {
			t.Errorf("hint should separate egress from installation:\n%s", hint)
		}
	})

	t.Run("pinned ref", func(t *testing.T) {
		opts, _ := testEnv(t, map[string]string{
			"agentbox.toml": "[image]\nref = \"ghcr.io/me/box:1\"\n",
		}, containerOnly())
		c, err := Resolve(opts)
		if err != nil {
			t.Fatal(err)
		}
		hint := c.missingCommandHint([]string{"claude"}, "not found")
		if !strings.Contains(hint, "ghcr.io/me/box:1") {
			t.Errorf("hint must name the image agentbox was told to use verbatim:\n%s", hint)
		}
		// agentbox never rebuilds a pinned ref, so it must not suggest it.
		if strings.Contains(hint, "--rebuild") {
			t.Errorf("a pinned ref is not agentbox's to rebuild:\n%s", hint)
		}
	})
}

// An unrelated failure must not be dressed up as a missing binary.
func TestMissingCommandHintIgnoresUnrelatedErrors(t *testing.T) {
	opts, _ := testEnv(t, map[string]string{"agentbox.toml": ""}, containerOnly())
	c, err := Resolve(opts)
	if err != nil {
		t.Fatal(err)
	}
	if hint := c.missingCommandHint([]string{"claude"}, "connection refused"); hint != "" {
		t.Errorf("unrelated engine errors must not produce a missing-binary hint: %s", hint)
	}
}

// A 126/127 with no engine error behind it came from a command that ran:
// `bash -c 'nosuchtool'`, or make propagating a recipe's exit code. Announcing
// that bash is missing from the box sends the user to rebuild an image over a
// typo in their own build.
func TestMissingCommandHintNeedsEngineEvidence(t *testing.T) {
	opts, _ := testEnv(t, map[string]string{"agentbox.toml": ""}, containerOnly())
	c, err := Resolve(opts)
	if err != nil {
		t.Fatal(err)
	}
	if hint := c.missingCommandHint([]string{"bash"}, ""); hint != "" {
		t.Errorf("an in-box exit code is not evidence the binary is missing: %s", hint)
	}
}

// What `init` writes must itself be a configuration that works: it loads, it
// plans, it warns about nothing, and the image it resolves is the Dockerfile
// it just handed the project rather than agentbox's own baseline.
func TestInitScaffoldIsInternallyConsistent(t *testing.T) {
	opts, ws := testEnv(t, nil, containerOnly())
	c, err := Resolve(opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.CmdInit(); err != nil {
		t.Fatal(err)
	}
	// Re-resolve against the files init just wrote.
	c2, err := Resolve(opts)
	if err != nil {
		t.Fatalf("init wrote a config that does not load: %v", err)
	}
	plan, err := c2.BuildPlan()
	if err != nil {
		t.Fatalf("init wrote a config that does not plan: %v", err)
	}
	if len(plan.Warnings) > 0 {
		t.Errorf("the scaffolded config warns about itself: %q", plan.Warnings)
	}
	if plan.Image.Source != "dockerfile" {
		t.Errorf("init must hand the project its own image; source = %q", plan.Image.Source)
	}
	blob, err := os.ReadFile(filepath.Join(ws, "agentbox.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(blob), `dockerfile = "`+DockerfileName+`"`) {
		t.Errorf("scaffolded config does not point at the scaffolded Dockerfile:\n%s", blob)
	}
	df, err := os.ReadFile(filepath.Join(ws, DockerfileName))
	if err != nil {
		t.Fatalf("init must write %s: %v", DockerfileName, err)
	}
	// It is a build the engine could run, not a description of one.
	if !strings.HasPrefix(strings.TrimSpace(stripLeadingComments(string(df))), "FROM ") {
		t.Errorf("the scaffolded Dockerfile does not start with a FROM instruction:\n%s", df)
	}
}

// init never overwrites an image a project already has: the Dockerfile is the
// half of a box agentbox does not own, and clobbering one is not a scaffold,
// it is data loss. agentbox.toml still points at it.
func TestInitKeepsAnExistingDockerfile(t *testing.T) {
	const mine = "FROM debian:13\nRUN echo mine\n"
	opts, ws := testEnv(t, map[string]string{DockerfileName: mine}, containerOnly())
	c, err := Resolve(opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.CmdInit(); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(ws, DockerfileName))
	if err != nil || string(got) != mine {
		t.Fatalf("init overwrote an existing %s: %q (%v)", DockerfileName, got, err)
	}
	blob, _ := os.ReadFile(filepath.Join(ws, "agentbox.toml"))
	if !strings.Contains(string(blob), `dockerfile = "`+DockerfileName+`"`) {
		t.Errorf("config must still point at the project's existing Dockerfile:\n%s", blob)
	}
}

// A project that predates the image being its own has an agentbox.toml and no
// Dockerfile. init is how it gets one: the config is left exactly as it is --
// it is the project's, and the file init would write is not what the project
// chose -- and the key that connects the two is named rather than assumed.
func TestInitAddsTheDockerfileToAnExistingProject(t *testing.T) {
	const existing = "[network]\nmode = \"off\"\n[image]\nref = \"ghcr.io/me/box:1\"\n"
	opts, ws := testEnv(t, map[string]string{"agentbox.toml": existing}, containerOnly())
	stderr := captureStderr(t, opts)
	opts.Quiet = false // the notes are the output of this command
	c, err := Resolve(opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.CmdInit(); err != nil {
		t.Fatalf("init on a project with a config must add what is missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(ws, DockerfileName)); err != nil {
		t.Errorf("init wrote no %s: %v", DockerfileName, err)
	}
	got, err := os.ReadFile(filepath.Join(ws, "agentbox.toml"))
	if err != nil || string(got) != existing {
		t.Errorf("init rewrote an existing config: %q (%v)", got, err)
	}
	if out := stderr(); !strings.Contains(out, "dockerfile = \""+DockerfileName+"\"") {
		t.Errorf("init must name the key that connects the config to the file it wrote:\n%s", out)
	}

	// Second run: everything init writes is present, so there is nothing to do
	// and saying so is a usage error rather than a silent success.
	c2, err := Resolve(opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := c2.CmdInit(); err == nil {
		t.Error("init must fail when there is nothing left to write")
	}
}

func stripLeadingComments(s string) string {
	for {
		line, rest, _ := strings.Cut(s, "\n")
		if t := strings.TrimSpace(line); t == "" || strings.HasPrefix(t, "#") {
			s = rest
			continue
		}
		return s
	}
}

// A plan's warnings describe the box you are about to enter, so they must
// reach the user on every invocation, not only the one that created the box.
// Pinning [image].ref over a config that still names a Dockerfile is the
// ordinary case: the box already exists by then.
func TestPlanWarningsReachStderrOnANonCreatingInvocation(t *testing.T) {
	opts, _ := testEnv(t, map[string]string{
		"agentbox.toml": "[image]\nref = \"ghcr.io/me/box:1\"\ndockerfile = \"agentbox.dockerfile\"\n",
	}, containerOnly())
	readErr := captureStderr(t, opts)

	c, err := Resolve(opts)
	if err != nil {
		t.Fatal(err)
	}
	seedBox(t, c)
	plan, err := c.BuildPlan()
	if err != nil {
		t.Fatal(err)
	}
	c.emitPlanWarnings(plan)
	if got := readErr(); !strings.Contains(got, "the dockerfile is ignored") {
		t.Errorf("the ignored-dockerfile warning never reached the user on an existing box; stderr:\n%s", got)
	}
}

// `status` reports on a box whose engine has since stopped rather than exiting
// 69: it changes nothing, so refusing to answer hides the answer behind the
// problem the user is diagnosing. The unsatisfiable floor becomes a warning
// inside the plan instead.
func TestStatusAnswersWhenNoBackendIsAvailable(t *testing.T) {
	opts, _ := testEnv(t, map[string]string{"agentbox.toml": ""}, noBackends())

	c, err := Resolve(opts)
	if err != nil {
		t.Fatal(err)
	}
	seedBox(t, c)

	plan, err := c.BuildPlanLenient()
	if err != nil {
		t.Fatalf("status must not refuse when no backend is available: %v", err)
	}
	found := false
	for _, w := range plan.Warnings {
		if strings.Contains(w, "isolation floor") {
			found = true
		}
	}
	if !found {
		t.Errorf("the unsatisfiable floor must be visible in the plan; warnings: %v", plan.Warnings)
	}
	if err := c.CmdStatus(); err != nil {
		t.Errorf("status on an existing box with no backend: %v", err)
	}
}

// fakeBackend is an engine that records what the lock path asked of it. The
// lifecycle phase is the thing under test, so what matters is whether Start
// was reached, not what it would have done.
type fakeBackend struct {
	running bool
	started int
	created int
}

func (b *fakeBackend) Name() string       { return "container" }
func (b *fakeBackend) Tier() backend.Tier { return backend.TierContainer }
func (b *fakeBackend) Inspect(string) (backend.State, error) {
	if !b.running {
		return backend.State{}, errors.New("no such box")
	}
	return backend.State{Running: true, Status: "running"}, nil
}
func (b *fakeBackend) Create(*backend.BoxSpec) error {
	b.created++
	return nil
}
func (b *fakeBackend) Start(*backend.BoxSpec) error {
	b.started++
	b.running = true
	return nil
}
func (b *fakeBackend) BuildImage(string, string, map[string]string, bool) error { return nil }
func (b *fakeBackend) PrepareRootfs(*backend.BoxSpec) error                     { return nil }
func (b *fakeBackend) SetupShare(*backend.BoxSpec) error                        { return nil }
func (b *fakeBackend) CreateNetwork(*backend.BoxSpec) error                     { return nil }
func (b *fakeBackend) CreatePersistentState(*backend.BoxSpec) error             { return nil }
func (b *fakeBackend) Remove(string, bool) error                                { return nil }
func (b *fakeBackend) Exec(string, backend.ExecSpec) (int, error)               { return 0, nil }
func (b *fakeBackend) Logs(string, bool, bool) error                            { return nil }
func (b *fakeBackend) RemoveImage(string) error                                 { return nil }
func (b *fakeBackend) ProxyLogCmd(string, bool) *exec.Cmd                       { return nil }

// The run path takes the exclusive lock for the lifecycle phase and the shared
// one for the exec that follows. The two-phase hold rests on two properties:
// the hand-off must not deadlock against itself, and the shared phase must
// still admit a second command, or an interactive shell would serialize the
// box.
func TestRunLockPhases(t *testing.T) {
	opts, _ := testEnv(t, map[string]string{"agentbox.toml": ""}, containerOnly())
	c, err := Resolve(opts)
	if err != nil {
		t.Fatal(err)
	}
	seedBox(t, c)

	up, err := c.Store.LockBoxExclusive(c.Key)
	if err != nil {
		t.Fatalf("lifecycle phase could not take the exclusive lock: %v", err)
	}
	up.Release()

	first, err := c.Store.LockBoxShared(c.Key)
	if err != nil {
		t.Fatalf("exec phase could not take the shared lock after the exclusive one: %v", err)
	}
	defer first.Release()
	second, err := c.Store.LockBoxShared(c.Key)
	if err != nil {
		t.Fatalf("a second command must be able to run in a box that already has one: %v", err)
	}
	second.Release()
}

// A session arriving at a box that already has one in it must not touch the
// exclusive lock. The shared run lock is held for as long as the first command
// runs, and flock(2) refuses LOCK_EX while any LOCK_SH is held, so a
// lifecycle phase that ran unconditionally would spin for lockTimeout and fail
// -- every concurrent agent after the first, in a tool whose whole point is
// running them. Holding the first lock for real, rather than asserting on lock
// order, is what makes this catch a regression: the failure is a timeout.
func TestSecondSessionDoesNotBlockOnTheFirst(t *testing.T) {
	opts, _ := testEnv(t, map[string]string{"agentbox.toml": ""}, containerOnly())
	c, err := Resolve(opts)
	if err != nil {
		t.Fatal(err)
	}
	seedBox(t, c)
	meta, err := c.Store.LoadBox(c.Key)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := c.BuildPlan()
	if err != nil {
		t.Fatal(err)
	}
	be := &fakeBackend{running: true}

	// Session 1 is mid-exec: it holds the shared lock and will keep holding it.
	first, err := c.acquireRunLock(be, meta, plan)
	if err != nil {
		t.Fatalf("first session: %v", err)
	}
	defer first.Release()

	done := make(chan error, 1)
	go func() {
		lock, err := c.acquireRunLock(be, meta, plan)
		if lock != nil {
			lock.Release()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("second session could not start in a box that already has one: %v", err)
		}
	case <-time.After(2 * time.Second):
		// Well under lockTimeout: if it is still waiting, it is waiting on the
		// exclusive lock and the fast path is gone.
		t.Fatal("second session blocked on the first; the lifecycle phase is taking the exclusive lock against a running box")
	}
}

// The fast path must not skip the lifecycle phase for a box that is not
// running: the exec would land on a box that does not exist.
func TestRunLockBringsUpAStoppedBox(t *testing.T) {
	opts, _ := testEnv(t, map[string]string{"agentbox.toml": ""}, containerOnly())
	c, err := Resolve(opts)
	if err != nil {
		t.Fatal(err)
	}
	seedBox(t, c)
	meta, err := c.Store.LoadBox(c.Key)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := c.BuildPlan()
	if err != nil {
		t.Fatal(err)
	}
	be := &fakeBackend{running: false}
	lock, err := c.acquireRunLock(be, meta, plan)
	if err != nil {
		t.Fatalf("acquireRunLock: %v", err)
	}
	defer lock.Release()
	if be.created == 0 || be.started == 0 {
		t.Errorf("a stopped box was not brought up: created=%d started=%d; the lifecycle phase was skipped",
			be.created, be.started)
	}
}

// What `agentbox init` writes must be complete on its own. There is no
// defaults layer to fill a gap, so a required key that gained no line in the
// scaffold would make every fresh project fail on its first command.
func TestScaffoldSetsEveryRequiredKey(t *testing.T) {
	ws := t.TempDir()
	// No user layer: the scaffolded file is the only configuration there is.
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	if err := os.WriteFile(filepath.Join(ws, "agentbox.toml"), []byte(ScaffoldConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := config.Load(config.LoadOptions{WorkspaceRoot: ws, UserConfigDir: xdg})
	if err != nil {
		t.Fatalf("the scaffolded config does not load: %v", err)
	}
	if err := res.RequireComplete(); err != nil {
		t.Errorf("the scaffolded config is not complete:\n%v", err)
	}
}

// The image is required too, and the scaffold supplies it by naming the
// Dockerfile it writes alongside. A fresh project plans with no warnings and
// builds from its own file.
func TestScaffoldedProjectPlansCleanly(t *testing.T) {
	opts, ws := testEnv(t, nil, containerOnly())
	c, err := ResolveForInit(opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.CmdInit(); err != nil {
		t.Fatal(err)
	}
	// Drop the test's user layer: only what init wrote may participate.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	c2, err := Resolve(opts)
	if err != nil {
		t.Fatalf("a freshly scaffolded project must resolve with no other configuration: %v", err)
	}
	plan, err := c2.BuildPlan()
	if err != nil {
		t.Fatalf("a freshly scaffolded project must plan: %v", err)
	}
	if len(plan.Warnings) > 0 {
		t.Errorf("the scaffolded project warns about itself: %q", plan.Warnings)
	}
	if plan.Image.Source != "dockerfile" {
		t.Errorf("image source = %q, want the project's own dockerfile", plan.Image.Source)
	}
	if len(plan.Policy.Allow) != 0 {
		t.Errorf("a new project must start with no egress allowed, got %q", plan.Policy.Allow)
	}
	if _, err := os.Stat(filepath.Join(ws, DockerfileName)); err != nil {
		t.Errorf("init wrote no %s: %v", DockerfileName, err)
	}
}

// A project that never says what image its box runs is refused. agentbox does
// not pick one, and the refusal is a configuration error naming both ways to
// fix it.
func TestNoImageIsRefused(t *testing.T) {
	opts, _ := testEnv(t, map[string]string{
		"agentbox.toml": "[image]\nbuild_args = {}\n", // an [image] table that names neither
	}, containerOnly())
	c, err := Resolve(opts)
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.BuildPlan()
	ee, ok := err.(*ExitError)
	if !ok || ee.Code != ExConfig {
		t.Fatalf("a project with no image must be a config error, got %v", err)
	}
	for _, want := range []string{"dockerfile", "ref"} {
		if !strings.Contains(ee.Msg, want) {
			t.Errorf("the refusal must name the way out (%q):\n%s", want, ee.Msg)
		}
	}
}

// A bridge the host is on is a path out of the box that the proxy never sees,
// so a box built on an engine that could not isolate it says so on every
// invocation -- not once, at creation, into a scrollback nobody keeps.
func TestHostGatewayOnBridgeWarnsEveryInvocation(t *testing.T) {
	opts, _ := testEnv(t, map[string]string{"agentbox.toml": ""}, containerOnly())
	readErr := captureStderr(t, opts)
	opts.Quiet = false
	c, err := Resolve(opts)
	if err != nil {
		t.Fatal(err)
	}
	seedBox(t, c)
	meta, err := c.Store.LoadBox(c.Key)
	if err != nil {
		t.Fatal(err)
	}
	meta.HostGatewayOnBridge = true
	if err := c.Store.SaveBox(meta); err != nil {
		t.Fatal(err)
	}
	plan, err := c.BuildPlan()
	if err != nil {
		t.Fatal(err)
	}
	c.warnDrift(meta, plan)
	got := readErr()
	for _, want := range []string{"host", "bypassing the egress proxy", "isolated"} {
		if !strings.Contains(got, want) {
			t.Errorf("the host-reachable warning must mention %q; stderr:\n%s", want, got)
		}
	}
}

// `rm` reclaims only what agentbox built, and BoxMeta.ImageBuilt is what
// distinguishes the two. recreate() refreshed ImageRef but not ImageBuilt, so
// a project switching from [image].dockerfile to a pinned [image].ref got its
// own image deleted by the next `agentbox rm`.
func TestRecreateRefreshesEveryFrozenField(t *testing.T) {
	opts, ws := testEnv(t, map[string]string{"agentbox.toml": ""}, containerOnly())
	c, err := Resolve(opts)
	if err != nil {
		t.Fatal(err)
	}
	meta, err := c.createBox()
	if err != nil {
		t.Fatal(err)
	}
	if !meta.ImageBuilt {
		t.Fatal("a [image].dockerfile box must record ImageBuilt")
	}

	// The project switches to an image it built elsewhere.
	pinned := "ghcr.io/acme/box:2026-06"
	if err := os.WriteFile(filepath.Join(ws, "agentbox.toml"),
		[]byte("[image]\nref = \""+pinned+"\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	opts2, _ := opts, ws
	opts2.Recreate = true
	c2, err := Resolve(opts2)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := c2.BuildPlan()
	if err != nil {
		t.Fatal(err)
	}
	meta2, err := c2.Store.LoadBox(c2.Key)
	if err != nil {
		t.Fatal(err)
	}
	if err := c2.recreate(meta2, plan); err != nil {
		t.Fatal(err)
	}
	after, err := c2.Store.LoadBox(c2.Key)
	if err != nil {
		t.Fatal(err)
	}
	if after.ImageRef != pinned {
		t.Errorf("ImageRef = %q, want %q", after.ImageRef, pinned)
	}
	if after.ImageBuilt {
		t.Error("ImageBuilt stayed true after switching to a pinned ref; `rm` would delete an image agentbox never built")
	}
	if after.MaskMode != plan.MaskMode {
		t.Errorf("MaskMode = %q, want %q", after.MaskMode, plan.MaskMode)
	}
	if after.ConfigDigest != c2.ConfigDigest() {
		t.Error("ConfigDigest was not refreshed")
	}
}

// A box is enacted through the backend it was created on. Re-selecting per
// invocation built the spec for whatever the host can do today: a container
// box on a host that later gained a Kata runtime got a vm-tier spec, and
// ContainerBackend.Create refused it over a change the user never made.
func TestExistingBoxKeepsItsBackendWhenTheHostGainsATier(t *testing.T) {
	opts, _ := testEnv(t, map[string]string{
		// guest_root = "allow" is what the scaffold writes; under the container
		// tier it must stay off, whatever the vm tier would have done.
		"agentbox.toml": "[security]\nmin_isolation = \"container\"\n[security.vm]\nguest_root = \"allow\"\n",
	}, containerOnly())
	c, err := Resolve(opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.createBox(); err != nil {
		t.Fatal(err)
	}

	// The host gains a Kata runtime. Selection would now pick vm.
	opts.Availabilties = bothTiers()
	c2, err := Resolve(opts)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := c2.BuildPlan()
	if err != nil {
		t.Fatal(err)
	}
	if plan.Backend.Name != "container" {
		t.Errorf("plan enacts backend %q; the box was created on container", plan.Backend.Name)
	}
	if plan.Spec.GuestRoot {
		t.Error("the spec granted vm-tier guest root to a container-tier box; Create would refuse it")
	}
	if plan.MaskMode == "filter" {
		t.Error("the spec asked for the vm-only filter mask mode on a container box")
	}
	// The change is still reported -- it is drift, not a silent pin.
	if plan.Reselect != "vm" {
		t.Errorf("Reselect = %q, want %q: the user has to be told a stronger tier is now available", plan.Reselect, "vm")
	}

	// --recreate is the one case that re-selects, because rebuilding from
	// current configuration is what it is for.
	opts.Recreate = true
	c3, err := Resolve(opts)
	if err != nil {
		t.Fatal(err)
	}
	plan3, err := c3.BuildPlan()
	if err != nil {
		t.Fatal(err)
	}
	if plan3.Backend.Name != "vm" {
		t.Errorf("--recreate must re-select; got backend %q", plan3.Backend.Name)
	}
}

// Raising the floor above what an existing box was created on is not something
// to run under quietly.
func TestExistingBoxBelowARaisedFloorIsRefused(t *testing.T) {
	opts, ws := testEnv(t, map[string]string{
		"agentbox.toml": "[security]\nbackend = \"container\"\n",
	}, bothTiers())
	c, err := Resolve(opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.createBox(); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(ws, "agentbox.toml"),
		[]byte("[security]\nmin_isolation = \"vm\"\n[image]\ndockerfile = \""+DockerfileName+"\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c2, err := Resolve(opts)
	if err != nil {
		t.Fatal(err)
	}
	_, err = c2.BuildPlan()
	if err == nil {
		t.Fatal("a box below the floor the project now declares must not be started silently")
	}
	ee, ok := err.(*ExitError)
	if !ok || ee.Code != ExUnavailable {
		t.Fatalf("want exit %d, got %v", ExUnavailable, err)
	}
	if !strings.Contains(ee.Msg, "--recreate") {
		t.Errorf("the refusal must name the way out: %q", ee.Msg)
	}
	// `status` still answers, because it changes nothing.
	if _, err := c2.BuildPlanLenient(); err != nil {
		t.Errorf("status must still produce a plan: %v", err)
	}
}

// --rebuild applies whether or not the box exists in the runtime. Reachable
// only for a box that does not exist yet, it would be a silent no-op on every
// established box: nothing built, nothing printed, exit 0.
func TestRebuildAppliesToAnExistingBox(t *testing.T) {
	for _, c := range []struct {
		name                      string
		rebuild, localBuild, made bool
		want                      bool
	}{
		{"new box with a dockerfile builds", false, true, false, true},
		{"new box with a pinned ref does not", false, false, false, false},
		{"existing box is not rebuilt on its own", false, true, true, false},
		{"--rebuild on an existing box builds", true, true, true, true},
		{"--rebuild on a running box builds", true, true, true, true},
		// Routed to the build, which refuses a pinned ref by name. Doing
		// nothing quietly is the outcome this exists to prevent.
		{"--rebuild on a pinned ref reaches the refusal", true, false, true, true},
	} {
		if got := shouldBuildImage(c.rebuild, c.localBuild, c.made); got != c.want {
			t.Errorf("%s: shouldBuildImage(%v, %v, %v) = %v, want %v",
				c.name, c.rebuild, c.localBuild, c.made, got, c.want)
		}
	}
}

// --recreate is a global flag, so `up` must honor it. Accepting it and reusing
// the stale box — right after printing a drift warning telling the user to
// recreate — would be the worst of both.
func TestUpHonorsRecreate(t *testing.T) {
	opts, ws := testEnv(t, map[string]string{"agentbox.toml": ""}, containerOnly())
	c, err := Resolve(opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.createBox(); err != nil {
		t.Fatal(err)
	}
	before, err := c.Store.LoadBox(c.Key)
	if err != nil {
		t.Fatal(err)
	}

	// Change the configuration, then `up --recreate`.
	if err := os.WriteFile(filepath.Join(ws, "agentbox.toml"),
		[]byte("[resources]\nmemory = \"16g\"\n[image]\ndockerfile = \""+DockerfileName+"\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	opts.Recreate = true
	// A runtime binary that does not exist, so ensureUp fails immediately
	// rather than talking to whatever engine the test machine happens to run.
	opts.Availabilties = []backend.Availability{
		{Name: "container", Tier: backend.TierContainer, Available: true, Runtime: "agentbox-no-such-engine"},
		{Name: "vm", Tier: backend.TierVM, Available: false, Reason: "no /dev/kvm on this host"},
	}
	c2, err := Resolve(opts)
	if err != nil {
		t.Fatal(err)
	}
	// ensureUp needs an engine and there is none here, so CmdUp fails after
	// recreate has run. What matters is that recreate ran at all.
	_ = c2.CmdUp()

	after, err := c2.Store.LoadBox(c2.Key)
	if err != nil {
		t.Fatal(err)
	}
	if after.ConfigDigest == before.ConfigDigest {
		t.Error("`up --recreate` left the box on its old configuration")
	}
	if after.MemoryLimit != "16g" {
		t.Errorf("recorded memory = %q, want %q", after.MemoryLimit, "16g")
	}
}

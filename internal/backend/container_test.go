package backend

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sblmnl/agentbox/internal/netpol"
)

func testContainer(fake *fakeEngine) *ContainerBackend {
	c := NewContainerBackend("docker")
	c.Runner = fake.runner
	return c
}

func containerProxySpec(t *testing.T, name string) *BoxSpec {
	t.Helper()
	s := &BoxSpec{
		BoxID:        "box-" + name,
		ResourceName: "agentbox-" + name,
		ImageRef:     "agentbox/dev:abc",
		TreeRoot:     "/src/tree",
		Mount:        "/workspace",
		Workdir:      "/workspace",
		Policy:       &netpol.Policy{Mode: netpol.ModeProxy, Allow: []string{"api.anthropic.com"}, Audit: true},
		StateDir:     t.TempDir(),
		Memory:       "8g",
		CPUs:         4,
		Pids:         4096,
		TmpfsSize:    "4g",
		Nofile:       65536,
	}
	s.SetProxyConfigPath(t.TempDir() + "/squid.conf")
	return s
}

// The sidecar runs as uid 31337 with every capability dropped. Docker only
// defaults a tmpfs to 1777 when the mountpoint does not already exist in the
// image; /run, /var/log/squid and /var/spool/squid all exist in ubuntu/squid,
// so without an explicit mode the mount inherits 0755 root:root and squid
// exits FATAL before it ever binds -- taking the box's entire egress path
// with it while looking like a network fault. This is a regression test for
// exactly that: every tmpfs the sidecar writes to must carry a mode.
func TestProxySidecarTmpfsIsWritableByTheSidecarUser(t *testing.T) {
	fake := &fakeEngine{}
	c := testContainer(fake)

	if err := c.Create(containerProxySpec(t, "tmpfs")); err != nil {
		t.Fatalf("Create: %v", err)
	}

	var sidecar []string
	for _, call := range fake.calls {
		if len(call) > 2 && call[0] == "create" && strings.HasSuffix(call[2], "-proxy") {
			sidecar = call
		}
	}
	if sidecar == nil {
		t.Fatal("no proxy sidecar was created")
	}

	// Every path squid writes to at startup, in the order it touches them:
	// the pid file, then the access log, then the cache spool.
	for _, target := range []string{"/run", "/var/log/squid", "/var/spool/squid"} {
		var spec string
		for i, a := range sidecar {
			if a == "--tmpfs" && i+1 < len(sidecar) && strings.HasPrefix(sidecar[i+1], target+":") {
				spec = sidecar[i+1]
			}
		}
		if spec == "" {
			t.Errorf("sidecar has no tmpfs for %s", target)
			continue
		}
		if !strings.Contains(spec, "mode=") {
			t.Errorf("tmpfs %q sets no mode: it will inherit 0755 root:root from the image "+
				"and squid (uid 31337, no capabilities) cannot write there, so the sidecar "+
				"exits FATAL and the box has no egress path", spec)
		}
	}
}

// The box must never share a network with anything but its own proxy, and the
// internal network is what makes a tool that ignores HTTPS_PROXY fail closed
// rather than reach the internet directly.
func TestContainerBoxNetworkIsInternal(t *testing.T) {
	fake := &fakeEngine{}
	c := testContainer(fake)

	if err := c.CreateNetwork(containerProxySpec(t, "net")); err != nil {
		t.Fatalf("CreateNetwork: %v", err)
	}

	var internal, egress []string
	for _, call := range fake.calls {
		if len(call) < 3 || call[0] != "network" || call[1] != "create" {
			continue
		}
		switch {
		case strings.HasSuffix(call[len(call)-1], "-int"):
			internal = call
		case strings.HasSuffix(call[len(call)-1], "-egress"):
			egress = call
		}
	}
	if internal == nil {
		t.Fatal("no -int network was created")
	}
	if !contains(internal, "--internal") {
		t.Errorf("box network is not --internal: %v; the guest would have a route off the bridge", internal)
	}
	if egress == nil {
		t.Fatal("proxy mode created no -egress network for the sidecar to straddle")
	}
	if contains(egress, "--internal") {
		t.Errorf("egress network is --internal: %v; the sidecar could not reach anything", egress)
	}
}

func contains(hay []string, needle string) bool {
	for _, s := range hay {
		if s == needle {
			return true
		}
	}
	return false
}

// The box bridge is created without the host's own address on it where the
// engine can do that, and the caller is told when it could not.
//
// `--internal` alone is not enough: it removes the route off the bridge, but
// the host still sits on the same segment, so every service bound to 0.0.0.0
// answers from inside a box whose only egress is supposed to be the proxy.
func TestCreateNetworkPrefersAnIsolatedBridge(t *testing.T) {
	var calls [][]string
	run := func(args ...string) error {
		calls = append(calls, args)
		return nil
	}
	isolated, err := createIsolatedBridge(run, []string{"network", "create", "--internal"}, "box-int", true)
	if err != nil || !isolated {
		t.Fatalf("isolated = %v, err = %v", isolated, err)
	}
	if len(calls) != 1 || !slices.Contains(calls[0], isolatedGatewayOpt) {
		t.Fatalf("the first attempt must ask for an isolated gateway: %v", calls)
	}
}

// Engines that do not know the option (Docker < 28, Podman) must still work --
// but the caller has to learn that the property was not delivered, because a
// box claiming default-deny egress with the host reachable behind the proxy's
// back is exactly the silent weakening the project forbids.
func TestCreateNetworkFallsBackAndReportsIt(t *testing.T) {
	var calls [][]string
	run := func(args ...string) error {
		calls = append(calls, args)
		if slices.Contains(args, isolatedGatewayOpt) {
			return errors.New("unknown option: com.docker.network.bridge.gateway_mode_ipv4")
		}
		return nil
	}
	isolated, err := createIsolatedBridge(run, []string{"network", "create", "--internal"}, "box-int", true)
	if err != nil {
		t.Fatalf("the fallback must still create the network: %v", err)
	}
	if isolated {
		t.Error("the fallback must report that the host is on the bridge")
	}
	if len(calls) != 2 || slices.Contains(calls[1], isolatedGatewayOpt) {
		t.Fatalf("the second attempt must drop the option: %v", calls)
	}
}

// Open mode is the one case where the box is meant to have an ordinary route,
// so there is nothing to isolate and nothing to warn about.
func TestOpenModeSkipsTheIsolatedGateway(t *testing.T) {
	var calls [][]string
	run := func(args ...string) error {
		calls = append(calls, args)
		return nil
	}
	if _, err := createIsolatedBridge(run, []string{"network", "create"}, "box-int", false); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || slices.Contains(calls[0], isolatedGatewayOpt) {
		t.Fatalf("open mode must not ask for an isolated bridge: %v", calls)
	}
}

// argAfter returns the value following a flag on a create command line.
func argAfter(args []string, flag string) (string, bool) {
	for i := 0; i < len(args)-1; i++ {
		if args[i] == flag {
			return args[i+1], true
		}
	}
	return "", false
}

func createCall(t *testing.T, fake *fakeEngine, name string) []string {
	t.Helper()
	for _, call := range fake.calls {
		if len(call) > 2 && call[0] == "create" && call[2] == name {
			return call
		}
	}
	t.Fatalf("no create call for %q in %v", name, fake.calls)
	return nil
}

func hardenedSpec(t *testing.T) *BoxSpec {
	s := containerProxySpec(t, "hard")
	s.ReadOnlyRoot = true
	s.NoNewPrivileges = true
	s.CapDrop = []string{"ALL"}
	s.Userns = "auto"
	s.Seccomp = "default"
	return s
}

// [security.container] is six required keys. They used to be decoded, ranked
// for weakening warnings, and then read by nothing: Create hardcoded its own
// flags. A config that states a boundary the box does not have is worse than
// no key at all -- and the cap_add warning, which said added capabilities
// weaken the boundary while the capabilities were discarded, was the opposite
// of the truth.
func TestContainerHardeningComesFromTheConfig(t *testing.T) {
	fake := &fakeEngine{}
	c := testContainer(fake)
	spec := hardenedSpec(t)
	if err := c.Create(spec); err != nil {
		t.Fatalf("Create: %v", err)
	}
	args := createCall(t, fake, spec.ResourceName)
	for _, want := range []string{"--read-only", "--security-opt", "no-new-privileges", "--cap-drop"} {
		if !contains(args, want) {
			t.Errorf("create is missing %q: %v", want, args)
		}
	}

	// And the other way: what the config does not ask for is not applied.
	fake2 := &fakeEngine{}
	c2 := testContainer(fake2)
	loose := hardenedSpec(t)
	loose.ReadOnlyRoot = false
	loose.NoNewPrivileges = false
	loose.CapDrop = nil
	loose.CapAdd = []string{"NET_ADMIN"}
	if err := c2.Create(loose); err != nil {
		t.Fatalf("Create: %v", err)
	}
	args2 := createCall(t, fake2, loose.ResourceName)
	if contains(args2, "--read-only") {
		t.Errorf("read_only_root = false still produced --read-only: %v", args2)
	}
	if contains(args2, "no-new-privileges") {
		t.Errorf("no_new_privileges = false still produced the security-opt: %v", args2)
	}
	if contains(args2, "--cap-drop") {
		t.Errorf("an empty cap_drop still dropped capabilities: %v", args2)
	}
	if v, ok := argAfter(args2, "--cap-add"); !ok || v != "NET_ADMIN" {
		t.Errorf("cap_add was discarded: %v", args2)
	}
	// An unconfined seccomp profile is a universal refusal. The config layer
	// rejects it first; the backend refuses it too, so no path into Create can
	// construct a box with unfiltered syscalls.
	unconfined := hardenedSpec(t)
	unconfined.Seccomp = "unconfined"
	if err := testContainer(&fakeEngine{}).Create(unconfined); err == nil {
		t.Error("an unconfined seccomp profile must be refused by the backend as well as the config layer")
	}
	// cap_drop is applied before cap_add, so ["ALL"] plus ["NET_ADMIN"] means
	// what it reads as.
	both := hardenedSpec(t)
	both.CapAdd = []string{"NET_ADMIN"}
	fake3 := &fakeEngine{}
	if err := testContainer(fake3).Create(both); err != nil {
		t.Fatalf("Create: %v", err)
	}
	args3 := createCall(t, fake3, both.ResourceName)
	if indexOf(args3, "--cap-drop") > indexOf(args3, "--cap-add") {
		t.Errorf("cap_add must be applied after cap_drop: %v", args3)
	}
}

// userns is the key the rootless-Podman workspace-writability error names, so
// it has to reach the engine -- and it has to mean something different under
// each engine, because keep-id is a Podman feature Docker has no equivalent
// for.
func TestUsernsIsEngineAware(t *testing.T) {
	run := func(engine, userns string) ([]string, error) {
		fake := &fakeEngine{}
		c := NewContainerBackend(engine)
		c.Runner = fake.runner
		spec := hardenedSpec(t)
		spec.Userns = userns
		if err := c.Create(spec); err != nil {
			return nil, err
		}
		for _, call := range fake.calls {
			if len(call) > 2 && call[0] == "create" && call[2] == spec.ResourceName {
				return call, nil
			}
		}
		return nil, errors.New("no create call")
	}

	args, err := run("podman", "auto")
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := argAfter(args, "--userns"); !ok || v != "keep-id" {
		t.Errorf("userns = auto under podman must map the invoking user: %v", args)
	}
	args, err = run("docker", "auto")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := argAfter(args, "--userns"); ok {
		t.Errorf("docker has no keep-id and does not remap by default; auto must add nothing: %v", args)
	}
	args, err = run("docker", "host")
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := argAfter(args, "--userns"); !ok || v != "host" {
		t.Errorf("userns = host must reach the engine: %v", args)
	}
	if _, err := run("docker", "keep-id"); err == nil {
		t.Error("keep-id under docker must be refused by name, not silently dropped")
	}
	args, err = run("podman", "off")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := argAfter(args, "--userns"); ok {
		t.Errorf("userns = off must leave the engine default alone: %v", args)
	}
}

// A seccomp profile that is neither name is a path the project ships. A typo
// there is a config error naming the file, not "no such file" attached to an
// engine create.
func TestSeccompProfilePathIsChecked(t *testing.T) {
	fake := &fakeEngine{}
	spec := hardenedSpec(t)
	spec.Seccomp = filepath.Join(t.TempDir(), "nope.json")
	err := testContainer(fake).Create(spec)
	if err == nil {
		t.Fatal("a seccomp profile that does not exist must be refused")
	}
	if !strings.Contains(err.Error(), "seccomp") || !strings.Contains(err.Error(), spec.Seccomp) {
		t.Errorf("the error must name the key and the file: %v", err)
	}

	profile := filepath.Join(t.TempDir(), "profile.json")
	if werr := os.WriteFile(profile, []byte("{}"), 0o600); werr != nil {
		t.Fatal(werr)
	}
	fake2 := &fakeEngine{}
	spec2 := hardenedSpec(t)
	spec2.Seccomp = profile
	if err := testContainer(fake2).Create(spec2); err != nil {
		t.Fatal(err)
	}
	args := createCall(t, fake2, spec2.ResourceName)
	if !contains(args, "seccomp="+profile) {
		t.Errorf("the profile path did not reach the engine: %v", args)
	}
}

func indexOf(hay []string, needle string) int {
	for i, s := range hay {
		if s == needle {
			return i
		}
	}
	return -1
}

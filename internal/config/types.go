package config

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Config is the effective merged configuration, decoded from the merged tree.
// There are no field defaults: see Decode and required.go.
type Config struct {
	Version int

	Box struct {
		DefaultCommand []string
	}
	Workspace struct {
		Mount    string
		ReadOnly bool
	}
	Image struct {
		Ref        string
		Dockerfile string
		BuildArgs  map[string]string
	}
	Network struct {
		Mode  string
		Allow []string
		Deny  []string
		Audit bool
		Proxy struct {
			ReadTimeout    string
			RequestTimeout string
		}
	}
	Resources struct {
		Memory    string
		CPUs      float64
		Pids      int
		TmpfsSize string
		Nofile    int
	}
	Security struct {
		MinIsolation string
		Backend      string
		MaskMode     string
		Container    struct {
			ReadOnlyRoot    bool
			NoNewPrivileges bool
			CapDrop         []string
			CapAdd          []string
			Userns          string
			Seccomp         string
		}
		VM struct {
			GuestRoot     string
			NestedDocker  bool
			MemoryBacking string
		}
	}
	Masking struct {
		IgnoreFiles   []string
		TmpfsSize     string
		FilesReadonly bool
	}
	Variables   map[string]string
	Passthrough []string
}

// Decode converts a merged raw tree into a typed Config.
//
// Nothing here substitutes a value. The fallbacks passed to the getters are
// zero values, not defaults: every key that matters is in requiredKeys and has
// been checked present by Result.RequireComplete before anything reads this
// struct. A sensible-looking fallback here would be a default by another name,
// and it would be the one place a dropped requirement could pass unnoticed.
func Decode(tree map[string]any) (*Config, error) {
	c := &Config{}
	g := getter{tree}
	c.Version = g.i("version", 0)

	c.Box.DefaultCommand = g.list("box.default_command")

	c.Workspace.Mount = g.s("workspace.mount", "")
	c.Workspace.ReadOnly = g.b("workspace.readonly", false)

	c.Image.Ref = g.s("image.ref", "")
	c.Image.Dockerfile = g.s("image.dockerfile", "")
	c.Image.BuildArgs = g.smap("image.build_args")

	c.Network.Mode = g.s("network.mode", "")
	c.Network.Allow = g.list("network.allow")
	c.Network.Deny = g.list("network.deny")
	c.Network.Audit = g.b("network.audit", false)
	c.Network.Proxy.ReadTimeout = g.s("network.proxy.read_timeout", "")
	c.Network.Proxy.RequestTimeout = g.s("network.proxy.request_timeout", "")

	c.Resources.Memory = g.s("resources.memory", "")
	c.Resources.CPUs = g.f("resources.cpus", 0)
	c.Resources.Pids = g.i("resources.pids", 0)
	c.Resources.TmpfsSize = g.s("resources.tmpfs_size", "")
	c.Resources.Nofile = g.i("resources.nofile", 0)

	c.Security.MinIsolation = g.s("security.min_isolation", "")
	c.Security.Backend = g.s("security.backend", "")
	c.Security.MaskMode = g.s("security.mask_mode", "")

	c.Security.Container.ReadOnlyRoot = g.b("security.container.read_only_root", false)
	c.Security.Container.NoNewPrivileges = g.b("security.container.no_new_privileges", false)
	c.Security.Container.CapDrop = g.list("security.container.cap_drop")
	c.Security.Container.CapAdd = g.list("security.container.cap_add")
	c.Security.Container.Userns = g.s("security.container.userns", "")
	c.Security.Container.Seccomp = g.s("security.container.seccomp", "")

	c.Security.VM.GuestRoot = g.s("security.vm.guest_root", "")
	c.Security.VM.NestedDocker = g.b("security.vm.nested_docker", false)
	c.Security.VM.MemoryBacking = g.s("security.vm.memory_backing", "")

	c.Masking.IgnoreFiles = g.list("masking.ignore_files")
	c.Masking.TmpfsSize = g.s("masking.tmpfs_size", "")
	c.Masking.FilesReadonly = g.b("masking.files_readonly", false)

	c.Variables = g.smap("variables")
	delete(c.Variables, "passthrough")
	c.Passthrough = g.list("variables.passthrough.names")

	// An absent version is a missing required key, reported with every other
	// missing key by RequireComplete rather than as a parse failure here --
	// otherwise an empty configuration would fail with one line about `version`
	// and say nothing about the twenty-odd keys the user also has to write.
	if c.Version != 0 && c.Version != 1 {
		return nil, fmt.Errorf("version: unsupported config version %d (this release supports version = 1)", c.Version)
	}
	// A universal refusal, documented as one in agentbox-security(7): agentbox
	// will not construct a box with an unconfined seccomp profile, whichever
	// layer asked for it. Unfiltered syscalls make the rest of the container
	// tier's hardening decorative, so this is the one [security.container]
	// value that is an error rather than a warning. The key still exists to let
	// a project supply a *stricter* profile of its own.
	if c.Security.Container.Seccomp == "unconfined" {
		return nil, fmt.Errorf("security.container.seccomp: \"unconfined\" is refused under both tiers -- " +
			"unfiltered syscalls make the rest of the container boundary decorative. " +
			"Use \"default\" for the engine's profile, or a path to a stricter profile this project ships")
	}
	return c, nil
}

type getter struct{ tree map[string]any }

func (g getter) at(path string) any {
	parts := strings.Split(path, ".")
	cur := any(g.tree)
	for _, p := range parts {
		t, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = t[p]
	}
	return cur
}

func (g getter) s(path, def string) string {
	if v, ok := g.at(path).(string); ok {
		return v
	}
	return def
}
func (g getter) b(path string, def bool) bool {
	if v, ok := g.at(path).(bool); ok {
		return v
	}
	return def
}
func (g getter) i(path string, def int) int {
	switch v := g.at(path).(type) {
	case int64:
		return int(v)
	case int:
		return v
	}
	return def
}
func (g getter) f(path string, def float64) float64 {
	switch v := g.at(path).(type) {
	case int64:
		return float64(v)
	case float64:
		return v
	}
	return def
}
func (g getter) list(path string) []string {
	v, ok := g.at(path).([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(v))
	for _, el := range v {
		if s, ok := el.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
func (g getter) smap(path string) map[string]string {
	v, ok := g.at(path).(map[string]any)
	out := map[string]string{}
	if !ok {
		return out
	}
	for k, el := range v {
		if s, ok := el.(string); ok {
			out[k] = s
		}
	}
	return out
}

// ParseDuration parses "30m", "1h30m", "0".
func ParseDuration(s string) (time.Duration, error) {
	if s == "0" || s == "" {
		return 0, nil
	}
	return time.ParseDuration(s)
}

// ParseSize parses "8g", "512m", "48g" into bytes.
func ParseSize(s string) (int64, error) {
	str := strings.ToLower(strings.TrimSuffix(strings.ToLower(s), "b"))
	mult := int64(1)
	switch {
	case strings.HasSuffix(str, "k"):
		mult, str = 1<<10, str[:len(str)-1]
	case strings.HasSuffix(str, "m"):
		mult, str = 1<<20, str[:len(str)-1]
	case strings.HasSuffix(str, "g"):
		mult, str = 1<<30, str[:len(str)-1]
	case strings.HasSuffix(str, "t"):
		mult, str = 1<<40, str[:len(str)-1]
	}
	n, err := strconv.ParseFloat(str, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	return int64(n * float64(mult)), nil
}

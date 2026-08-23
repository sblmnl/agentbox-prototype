package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func load(t *testing.T, opts LoadOptions) (*Result, error) {
	t.Helper()
	if opts.UserConfigDir == "" {
		opts.UserConfigDir = t.TempDir()
	}
	return Load(opts)
}

// There is no defaults layer. With no configuration file anywhere, agentbox
// holds no opinion about the box: every required key is reported missing, and
// nothing has quietly acquired a value along the way.
func TestNoDefaultsLayer(t *testing.T) {
	res, err := load(t, LoadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c := res.Config
	if c.Network.Mode != "" || c.Security.MinIsolation != "" ||
		c.Security.MaskMode != "" || c.Workspace.Mount != "" ||
		c.Resources.Memory != "" || c.Resources.CPUs != 0 {
		t.Errorf("a value appeared with no configuration to set it: %+v", c)
	}
	if len(res.Layers) != 0 {
		t.Errorf("no file exists, so no layer may have been applied: %v", res.Layers)
	}

	err = res.RequireComplete()
	if err == nil {
		t.Fatal("an empty configuration must be reported incomplete")
	}
	me, ok := err.(*MissingError)
	if !ok {
		t.Fatalf("want *MissingError, got %T", err)
	}
	if len(me.Keys) != len(RequiredKeys()) {
		t.Errorf("reported %d missing keys, want all %d: the report is one message, not one per invocation",
			len(me.Keys), len(RequiredKeys()))
	}
	// The message has to be actionable: the keys by name, and the way out.
	for _, want := range []string{"resources.memory", "security.min_isolation", "agentbox init"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("incomplete-config error does not mention %q:\n%s", want, err)
		}
	}
}

// A flag is as explicit as a file -- the person at the prompt typed it -- so it
// satisfies a required key for that invocation.
func TestFlagsSatisfyRequiredKeys(t *testing.T) {
	ws := t.TempDir()
	writeFile(t, filepath.Join(ws, "agentbox.toml"), completeConfig("network.mode"))
	res, err := load(t, LoadOptions{WorkspaceRoot: ws})
	if err != nil {
		t.Fatal(err)
	}
	if err := res.RequireComplete(); err == nil {
		t.Fatal("network.mode was omitted; it must be reported missing")
	}
	if err := res.ApplyFlags(map[string]any{"network": map[string]any{"mode": "off"}}); err != nil {
		t.Fatal(err)
	}
	if err := res.RequireComplete(); err != nil {
		t.Errorf("--network supplied the key; it must satisfy the requirement: %v", err)
	}
}

// completeConfig renders a config setting every required key, minus any the
// caller names. It exists so a test about one key does not have to carry the
// other two dozen.
func completeConfig(omit ...string) string {
	skip := map[string]bool{}
	for _, k := range omit {
		skip[k] = true
	}
	values := map[string]string{
		"version":                              "1",
		"box.default_command":                  `["bash", "-l"]`,
		"workspace.mount":                      `"/workspace"`,
		"workspace.readonly":                   "false",
		"network.mode":                         `"proxy"`,
		"network.audit":                        "true",
		"network.proxy.read_timeout":           `"1h"`,
		"network.proxy.request_timeout":        `"5m"`,
		"resources.memory":                     `"8g"`,
		"resources.cpus":                       "4",
		"resources.pids":                       "4096",
		"resources.tmpfs_size":                 `"4g"`,
		"resources.nofile":                     "65536",
		"security.min_isolation":               `"container"`,
		"security.mask_mode":                   `"auto"`,
		"security.container.read_only_root":    "true",
		"security.container.no_new_privileges": "true",
		"security.container.cap_drop":          `["ALL"]`,
		"security.container.userns":            `"auto"`,
		"security.container.seccomp":           `"default"`,
		"security.vm.guest_root":               `"allow"`,
		"security.vm.nested_docker":            "false",
		"security.vm.memory_backing":           `"balloon"`,
		"masking.ignore_files":                 `[".agentignore"]`,
		"masking.tmpfs_size":                   `"1m"`,
		"masking.files_readonly":               "true",
	}
	var b strings.Builder
	tables := map[string][]string{}
	order := []string{""} // top-level keys first: a bare key after a [table] belongs to it
	for _, k := range RequiredKeys() {
		if skip[k] {
			continue
		}
		table, leaf := "", k
		if i := strings.LastIndex(k, "."); i > 0 {
			table, leaf = k[:i], k[i+1:]
		}
		if _, seen := tables[table]; !seen && table != "" {
			order = append(order, table)
		}
		tables[table] = append(tables[table], leaf+" = "+values[k])
	}
	for _, table := range order {
		if table != "" {
			fmt.Fprintf(&b, "[%s]\n", table)
		}
		for _, line := range tables[table] {
			b.WriteString(line + "\n")
		}
		b.WriteString("\n")
	}
	return b.String()
}

func TestDockerfileRelativeToUserConfigDir(t *testing.T) {
	user := t.TempDir()
	ws := t.TempDir()
	// A baseline Dockerfile kept next to the user config in $XDG_CONFIG_HOME.
	writeFile(t, filepath.Join(user, "Dockerfile"), "FROM ubuntu:26.04\n")
	writeFile(t, filepath.Join(user, "config.toml"), "version = 1\n[image]\ndockerfile = \"Dockerfile\"\n")

	res, err := load(t, LoadOptions{WorkspaceRoot: ws, UserConfigDir: user})
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(user, "Dockerfile")
	if res.Config.Image.Dockerfile != want {
		t.Errorf("dockerfile = %q, want %q (resolved next to the config that set it)", res.Config.Image.Dockerfile, want)
	}

	// A workspace config resolves its relative path against the workspace root.
	writeFile(t, filepath.Join(ws, "agentbox.toml"), "version = 1\n[image]\ndockerfile = \"my.Dockerfile\"\n")
	res2, err := load(t, LoadOptions{WorkspaceRoot: ws, UserConfigDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if got := res2.Config.Image.Dockerfile; got != filepath.Join(ws, "my.Dockerfile") {
		t.Errorf("workspace dockerfile = %q, want %q", got, filepath.Join(ws, "my.Dockerfile"))
	}
}

func TestBackendScopeStatic(t *testing.T) {
	cases := []struct {
		toml    string
		wantSub string
	}{
		{"[security]\ncap_drop = [\"ALL\"]", "security.container"},
		{"[security]\nnested_docker = true", "security.vm"},
		{"[security]\nguest_root = \"allow\"", "security.vm"},
		{"[security]\nuserns = \"keep-id\"", "security.container"},
		// cap_drop has no meaning to a hypervisor: absent from vm scope,
		// and the error names where it belongs.
		{"[security.vm]\ncap_drop = [\"ALL\"]", "security.container"},
		// nested_docker is vm-only.
		{"[security.container]\nnested_docker = true", "security.vm"},
	}
	for _, c := range cases {
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "agentbox.toml"), "version = 1\n"+c.toml+"\n")
		_, err := load(t, LoadOptions{WorkspaceRoot: ws})
		if err == nil {
			t.Errorf("config %q: expected schema error, got none", c.toml)
			continue
		}
		if !strings.Contains(err.Error(), c.wantSub) {
			t.Errorf("config %q: error %q does not mention %q", c.toml, err.Error(), c.wantSub)
		}
	}
}

func TestUnknownKeysHardError(t *testing.T) {
	ws := t.TempDir()
	writeFile(t, filepath.Join(ws, "agentbox.toml"),
		"version = 1\n[securiy]\nmin_isolation = \"vm\"\n")
	_, err := load(t, LoadOptions{WorkspaceRoot: ws})
	if err == nil || !strings.Contains(err.Error(), "securiy") {
		t.Fatalf("misspelled table must fail naming the key, got: %v", err)
	}
}

// The keys removed in the MVP scale-back must fail loudly rather than being
// ignored: a config that still carries them is asking for behavior agentbox
// no longer has, and silently dropping it would be the exact "silently
// ignored key" failure the schema exists to prevent.
func TestRemovedKeysAreHardErrors(t *testing.T) {
	for _, body := range []string{
		"extends = \"base.toml\"",
		"[box]\nprofile = \"x\"",
		"[project]\nmax_boxes = 2",
		"[workspace]\ntree_mode = \"worktree\"",
		"[[workspace.mounts]]\nsource = \"/a\"\ntarget = \"/b\"",
		"[hooks]\npre_up = [\"echo hi\"]",
		"[limits]\nmax_boxes = 3",
		"[security.vm]\nruntime = \"krun\"",
		"[security.vm]\nhypervisor = \"libkrun\"",
		"[security.container]\nguest_root = \"deny\"",
		"[profiles.x.network]\nmode = \"off\"",
		"[toolchains]\nnode = \"24\"",
		"[agents]\ninstall = [\"claude-code\"]",
		"[agents]\nchannel = \"latest\"",
		"[security]\nstrip_setuid = false",
	} {
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "agentbox.toml"), "version = 1\n"+body+"\n")
		if _, err := load(t, LoadOptions{WorkspaceRoot: ws}); err == nil {
			t.Errorf("removed key %q was accepted; it must be a hard error", body)
		}
	}
}

// The keys that moved into the project's own image are the ones people will
// still have in a committed config, and "unknown key" reads as a typo there:
// the fix is not a spelling correction, it is a line in a Dockerfile. Each of
// them has to say so.
func TestImageOwnershipKeysExplainTheMigration(t *testing.T) {
	for _, c := range []struct{ body, key string }{
		{"[toolchains]\nnode = \"24\"", "toolchains"},
		{"[agents]\ninstall = [\"claude-code\"]", "agents"},
		{"[security]\nstrip_setuid = true", "security.strip_setuid"},
	} {
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "agentbox.toml"), "version = 1\n"+c.body+"\n")
		_, err := load(t, LoadOptions{WorkspaceRoot: ws})
		if err == nil {
			t.Fatalf("%s was accepted", c.key)
		}
		msg := err.Error()
		if !strings.Contains(msg, c.key) {
			t.Errorf("error for %s does not name the key: %s", c.key, msg)
		}
		if !strings.Contains(msg, "agentbox.dockerfile") && !strings.Contains(msg, "[image]") {
			t.Errorf("error for %s does not say where the behavior went: %s", c.key, msg)
		}
	}
}

func TestArrayMergeSemantics(t *testing.T) {
	user := t.TempDir()
	writeFile(t, filepath.Join(user, "config.toml"),
		"[network]\nallow = [\"github.com\", \"registry.npmjs.org\"]\n")
	ws := t.TempDir()
	writeFile(t, filepath.Join(ws, "agentbox.toml"),
		"version = 1\n[network]\nallow = [\"pypi.org\", \"!registry.npmjs.org\"]\n")
	res, err := load(t, LoadOptions{WorkspaceRoot: ws, UserConfigDir: user})
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(res.Config.Network.Allow, ",")
	if got != "github.com,pypi.org" {
		t.Errorf("append+remove: got %q want %q", got, "github.com,pypi.org")
	}

	ws2 := t.TempDir()
	writeFile(t, filepath.Join(ws2, "agentbox.toml"),
		"version = 1\n[network]\nallow = [\"!reset\", \"crates.io\"]\n")
	res2, err := load(t, LoadOptions{WorkspaceRoot: ws2, UserConfigDir: user})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(res2.Config.Network.Allow, ","); got != "crates.io" {
		t.Errorf("!reset: got %q want %q", got, "crates.io")
	}
}

func TestOriginTracking(t *testing.T) {
	user := t.TempDir()
	writeFile(t, filepath.Join(user, "config.toml"), "[network]\nmode = \"open\"\n")
	ws := t.TempDir()
	writeFile(t, filepath.Join(ws, "agentbox.toml"), "version = 1\n[network]\nmode = \"off\"\n")
	res, err := load(t, LoadOptions{WorkspaceRoot: ws, UserConfigDir: user})
	if err != nil {
		t.Fatal(err)
	}
	origin := res.Merged.Origin["network.mode"]
	if !strings.HasPrefix(origin, LayerWorkspace) {
		t.Errorf("network.mode origin = %q, want workspace layer", origin)
	}
	if res.Config.Network.Mode != "off" {
		t.Errorf("mode = %q", res.Config.Network.Mode)
	}
}

func TestBothWorkspaceFilesError(t *testing.T) {
	ws := t.TempDir()
	writeFile(t, filepath.Join(ws, "agentbox.toml"), "version = 1\n")
	writeFile(t, filepath.Join(ws, ".agentbox.toml"), "version = 1\n")
	_, err := load(t, LoadOptions{WorkspaceRoot: ws})
	if err == nil {
		t.Fatal("expected error with both config files present")
	}
}

// The central invariant: a workspace config may win, but never quietly. A repo
// that drops the tier, opens egress, or turns off masking relative to what the
// user asked for must produce a warning naming the key and both values.
func TestWorkspaceWeakeningWarnsPerKey(t *testing.T) {
	cases := []struct {
		name       string
		userTOML   string
		wsTOML     string
		wantKey    string
		wantValues []string
	}{
		{
			name:       "isolation floor lowered",
			userTOML:   "[security]\nmin_isolation = \"vm\"\n",
			wsTOML:     "version = 1\n[security]\nmin_isolation = \"container\"\n",
			wantKey:    "security.min_isolation",
			wantValues: []string{`"vm"`, `"container"`},
		},
		{
			name:       "egress opened",
			userTOML:   "[network]\nmode = \"proxy\"\n",
			wsTOML:     "version = 1\n[network]\nmode = \"open\"\n",
			wantKey:    "network.mode",
			wantValues: []string{`"proxy"`, `"open"`},
		},
		{
			name:       "masking weakened",
			userTOML:   "[security]\nmask_mode = \"filter\"\n",
			wsTOML:     "version = 1\n[security]\nmask_mode = \"view\"\n",
			wantKey:    "security.mask_mode",
			wantValues: []string{`"filter"`, `"view"`},
		},
		{
			name:       "workspace made read-write",
			userTOML:   "[workspace]\nreadonly = true\n",
			wsTOML:     "version = 1\n[workspace]\nreadonly = false\n",
			wantKey:    "workspace.readonly",
			wantValues: []string{"true", "false"},
		},
		{
			name:       "guest root allowed",
			userTOML:   "[security.vm]\nguest_root = \"deny\"\n",
			wsTOML:     "version = 1\n[security.vm]\nguest_root = \"allow\"\n",
			wantKey:    "security.vm.guest_root",
			wantValues: []string{`"deny"`, `"allow"`},
		},
		{
			name:       "nested engine enabled",
			userTOML:   "[security.vm]\nnested_docker = false\n",
			wsTOML:     "version = 1\n[security.vm]\nnested_docker = true\n",
			wantKey:    "security.vm.nested_docker",
			wantValues: []string{"false", "true"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			user := t.TempDir()
			writeFile(t, filepath.Join(user, "config.toml"), c.userTOML)
			ws := t.TempDir()
			writeFile(t, filepath.Join(ws, "agentbox.toml"), c.wsTOML)

			res, err := load(t, LoadOptions{WorkspaceRoot: ws, UserConfigDir: user})
			if err != nil {
				t.Fatal(err)
			}
			var warning string
			for _, w := range res.Warnings {
				if strings.Contains(w, c.wantKey) {
					warning = w
				}
			}
			if warning == "" {
				t.Fatalf("no warning naming %s; a workspace config weakened a security key silently.\nwarnings: %v",
					c.wantKey, res.Warnings)
			}
			for _, v := range c.wantValues {
				if !strings.Contains(warning, v) {
					t.Errorf("warning does not show value %s: %q", v, warning)
				}
			}
			// Naming the file is the actionable half: in a repo the user did
			// not write, "the workspace config" alone leaves them with
			// nothing to open.
			wsFile := filepath.Join(ws, "agentbox.toml")
			if !strings.Contains(warning, wsFile) {
				t.Errorf("warning does not name the file that weakened the key (%s): %q", wsFile, warning)
			}
			// A remediation clause naming a flag that cannot override the key
			// is worse than none: --config takes a path and replaces the
			// whole workspace layer.
			if strings.Contains(warning, "--config") {
				t.Errorf("warning advises --config, which cannot override a single key: %q", warning)
			}
		})
	}
}

// The mirror image: a workspace config that *tightens* is doing exactly what a
// project config is for, and must not be nagged about.
func TestWorkspaceTighteningIsQuiet(t *testing.T) {
	user := t.TempDir()
	writeFile(t, filepath.Join(user, "config.toml"), "[security]\nmin_isolation = \"container\"\n[network]\nmode = \"open\"\n")
	ws := t.TempDir()
	writeFile(t, filepath.Join(ws, "agentbox.toml"),
		"version = 1\n[security]\nmin_isolation = \"vm\"\n[network]\nmode = \"proxy\"\n")

	res, err := load(t, LoadOptions{WorkspaceRoot: ws, UserConfigDir: user})
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range res.Warnings {
		if strings.Contains(w, "lowered") {
			t.Errorf("tightening must not warn, got: %q", w)
		}
	}
}

// A flag is typed by the person at the prompt, so it is allowed to loosen
// anything -- and it also clears the complaint about the workspace, because
// the workspace value is no longer what is in effect.
func TestFlagLooseningIsNotWarnedAbout(t *testing.T) {
	user := t.TempDir()
	writeFile(t, filepath.Join(user, "config.toml"), "[network]\nmode = \"off\"\n")
	ws := t.TempDir()
	writeFile(t, filepath.Join(ws, "agentbox.toml"), "version = 1\n[network]\nmode = \"proxy\"\n")

	res, err := load(t, LoadOptions{WorkspaceRoot: ws, UserConfigDir: user})
	if err != nil {
		t.Fatal(err)
	}
	if err := res.ApplyFlags(map[string]any{"network": map[string]any{"mode": "open"}}); err != nil {
		t.Fatal(err)
	}
	for _, w := range res.Warnings {
		if strings.Contains(w, "network.mode") {
			t.Errorf("an explicit flag must not be warned about as a workspace weakening: %q", w)
		}
	}
}

// With no defaults layer, a workspace value the user never had an opinion
// about is not a *reduction* of anything -- there is nothing below it to
// compare against, so the weakening machinery correctly stays quiet.
//
// What replaces it for the two settings whose consequences are least visible
// is disclosure: they are named on every invocation whichever layer set them.
// A repository can still hand its contributors an open network or a nested
// engine; it cannot hand them one quietly.
func TestDangerousSettingsAreDisclosedWhicheverLayerSetThem(t *testing.T) {
	ws := t.TempDir()
	writeFile(t, filepath.Join(ws, "agentbox.toml"),
		"version = 1\n[security]\nmin_isolation = \"vm\"\n[security.vm]\nnested_docker = true\n"+
			"[security.container]\ncap_add = [\"NET_RAW\"]\n")
	res, err := load(t, LoadOptions{WorkspaceRoot: ws})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"security.vm.nested_docker", "cap_add"} {
		found := false
		for _, w := range res.Warnings {
			if strings.Contains(w, want) {
				found = true
			}
		}
		if !found {
			t.Errorf("%s must be disclosed on every invocation; warnings: %v", want, res.Warnings)
		}
	}
}

func TestNestedDockerAlwaysWarns(t *testing.T) {
	ws := t.TempDir()
	writeFile(t, filepath.Join(ws, "agentbox.toml"),
		"version = 1\n[security]\nmin_isolation = \"vm\"\n[security.vm]\nnested_docker = true\n")
	res, err := load(t, LoadOptions{WorkspaceRoot: ws})
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range res.Warnings {
		if strings.Contains(w, "security.vm.nested_docker") {
			return
		}
	}
	t.Errorf("a workspace enabling the nested engine (--cap-add ALL) against the false default must warn; warnings: %v",
		res.Warnings)
}

// cap_add non-empty warns.
func TestCapAddWarns(t *testing.T) {
	ws := t.TempDir()
	writeFile(t, filepath.Join(ws, "agentbox.toml"),
		"version = 1\n[security.container]\ncap_add = [\"NET_RAW\"]\n")
	res, err := load(t, LoadOptions{WorkspaceRoot: ws})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, w := range res.Warnings {
		if strings.Contains(w, "cap_add") {
			found = true
		}
	}
	if !found {
		t.Error("non-empty cap_add must produce a warning")
	}
}

func TestEnumValidation(t *testing.T) {
	ws := t.TempDir()
	writeFile(t, filepath.Join(ws, "agentbox.toml"),
		"version = 1\n[network]\nmode = \"blended\"\n")
	if _, err := load(t, LoadOptions{WorkspaceRoot: ws}); err == nil {
		t.Fatal("invalid enum value must fail")
	}
}

func TestParseSize(t *testing.T) {
	for in, want := range map[string]int64{
		"8g": 8 << 30, "512m": 512 << 20, "1k": 1 << 10, "48G": 48 << 30,
	} {
		got, err := ParseSize(in)
		if err != nil || got != want {
			t.Errorf("ParseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
}

// The [variables.passthrough] block is published in the documentation, in the
// man page and in what `agentbox init` writes. The `variables.*` wildcard used
// to swallow it and validate the table against a string, so a project copying
// the documented block could not run agentbox at all -- and
// variables.passthrough.names, the key it configures, was unreachable.
func TestVariablesPassthroughIsUsable(t *testing.T) {
	ws := t.TempDir()
	writeFile(t, filepath.Join(ws, "agentbox.toml"), completeConfig()+`
[image]
ref = "ghcr.io/me/box:1"

[variables]
FOO = "bar"

[variables.passthrough]
names = ["HOME", "SSH_AUTH_SOCK"]
`)
	res, err := load(t, LoadOptions{WorkspaceRoot: ws, UserConfigDir: t.TempDir()})
	if err != nil {
		t.Fatalf("the documented [variables.passthrough] block must load: %v", err)
	}
	if got := strings.Join(res.Config.Passthrough, ","); got != "HOME,SSH_AUTH_SOCK" {
		t.Errorf("passthrough names = %q, want %q", got, "HOME,SSH_AUTH_SOCK")
	}
	// The open key set still works beside it, and the table is not one of them.
	if res.Config.Variables["FOO"] != "bar" {
		t.Errorf("[variables] entries = %v, want FOO=bar", res.Config.Variables)
	}
	if _, leaked := res.Config.Variables["passthrough"]; leaked {
		t.Error("the passthrough table must not become an environment variable")
	}
}

// A scalar written where the table belongs would otherwise match the wildcard,
// validate as a variable, and be dropped by Decode -- a silently ignored key.
func TestPassthroughScalarIsAnErrorNamingTheTable(t *testing.T) {
	ws := t.TempDir()
	writeFile(t, filepath.Join(ws, "agentbox.toml"),
		"version = 1\n[variables]\npassthrough = \"HOME\"\n")
	_, err := load(t, LoadOptions{WorkspaceRoot: ws, UserConfigDir: t.TempDir()})
	if err == nil {
		t.Fatal("a scalar at variables.passthrough must be an error, not a dropped variable")
	}
	if !strings.Contains(err.Error(), "names") {
		t.Errorf("the error must name the fix, got: %v", err)
	}
}

// Arrays append, so `config --origin` has to name every layer that put
// something in. Crediting only the last one told the user a repository granted
// an allowlist half of which came from their own config -- and the old code
// did the reverse of that as well, appending a layer that contributed nothing
// to the chain.
func TestArrayOriginNamesEveryContributor(t *testing.T) {
	user := t.TempDir()
	writeFile(t, filepath.Join(user, "config.toml"), "[network]\nallow = [\"a.example\"]\n")
	ws := t.TempDir()
	writeFile(t, filepath.Join(ws, "agentbox.toml"),
		"version = 1\n[network]\nallow = [\"b.example\"]\n")
	res, err := load(t, LoadOptions{WorkspaceRoot: ws, UserConfigDir: user})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(res.Config.Network.Allow, ","); got != "a.example,b.example" {
		t.Fatalf("merged allow = %q", got)
	}
	origin := res.Merged.Origin["network.allow"]
	if !strings.Contains(origin, LayerUser) {
		t.Errorf("origin %q hides that the user's own config contributed a.example", origin)
	}
	if !strings.Contains(origin, LayerWorkspace) {
		t.Errorf("origin %q does not name the workspace, which contributed b.example", origin)
	}

	// A layer that contributes nothing must not be named. Otherwise --origin
	// claims a repository participated in an allowlist it never touched.
	ws2 := t.TempDir()
	writeFile(t, filepath.Join(ws2, "agentbox.toml"),
		"version = 1\n[network]\nallow = []\n")
	res2, err := load(t, LoadOptions{WorkspaceRoot: ws2, UserConfigDir: user})
	if err != nil {
		t.Fatal(err)
	}
	if o := res2.Merged.Origin["network.allow"]; strings.Contains(o, LayerWorkspace) {
		t.Errorf("origin %q credits the workspace for an array it left alone", o)
	}

	// A key only the workspace sets is attributed to the workspace alone.
	ws3 := t.TempDir()
	writeFile(t, filepath.Join(ws3, "agentbox.toml"),
		"version = 1\n[network]\ndeny = [\"bad.example\"]\n")
	res3, err := load(t, LoadOptions{WorkspaceRoot: ws3, UserConfigDir: user})
	if err != nil {
		t.Fatal(err)
	}
	if o := res3.Merged.Origin["network.deny"]; strings.Contains(o, LayerUser) {
		t.Errorf("origin %q credits the user for an array they never wrote", o)
	}
}

// audit = false removes the record of what a box reached and what it was
// refused. That is a reduction of an enforced property, so it is said out loud
// on every invocation and ranked as a weakening when a workspace does it.
func TestAuditOffIsDisclosed(t *testing.T) {
	ws := t.TempDir()
	writeFile(t, filepath.Join(ws, "agentbox.toml"),
		"version = 1\n[network]\nmode = \"proxy\"\naudit = false\n")
	res, err := load(t, LoadOptions{WorkspaceRoot: ws, UserConfigDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if !hasWarningContaining(res.Warnings, "network.audit = false") {
		t.Errorf("audit = false was not disclosed: %q", res.Warnings)
	}

	user := t.TempDir()
	writeFile(t, filepath.Join(user, "config.toml"), "[network]\naudit = true\n")
	res2, err := load(t, LoadOptions{WorkspaceRoot: ws, UserConfigDir: user})
	if err != nil {
		t.Fatal(err)
	}
	if !hasWarningContaining(res2.Warnings, "lowered this from true to false") {
		t.Errorf("a workspace turning off the user's audit trail must warn: %q", res2.Warnings)
	}
}

// An unconfined seccomp profile is a documented universal refusal: it makes
// the rest of the container tier decorative, so it is an error rather than a
// warning, whichever layer asked for it. The key still exists so a project can
// supply a stricter profile of its own.
func TestUnconfinedSeccompIsRefused(t *testing.T) {
	for _, layer := range []string{"workspace", "user"} {
		ws, user := t.TempDir(), t.TempDir()
		body := "[security.container]\nseccomp = \"unconfined\"\n"
		if layer == "workspace" {
			writeFile(t, filepath.Join(ws, "agentbox.toml"), "version = 1\n"+body)
			writeFile(t, filepath.Join(user, "config.toml"), "")
		} else {
			writeFile(t, filepath.Join(ws, "agentbox.toml"), "version = 1\n")
			writeFile(t, filepath.Join(user, "config.toml"), body)
		}
		_, err := load(t, LoadOptions{WorkspaceRoot: ws, UserConfigDir: user})
		if err == nil {
			t.Errorf("%s layer: an unconfined seccomp profile was accepted", layer)
			continue
		}
		if !strings.Contains(err.Error(), "seccomp") {
			t.Errorf("%s layer: the refusal must name the key: %v", layer, err)
		}
	}
	// A profile the project ships is not refused: the key exists to tighten.
	ws := t.TempDir()
	writeFile(t, filepath.Join(ws, "agentbox.toml"),
		"version = 1\n[security.container]\nseccomp = \"profiles/box.json\"\n")
	if _, err := load(t, LoadOptions{WorkspaceRoot: ws, UserConfigDir: t.TempDir()}); err != nil {
		t.Errorf("a project-supplied profile path must be accepted: %v", err)
	}
}

func hasWarningContaining(warnings []string, want string) bool {
	for _, w := range warnings {
		if strings.Contains(w, want) {
			return true
		}
	}
	return false
}

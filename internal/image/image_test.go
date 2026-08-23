package image

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sblmnl/agentbox/internal/config"
)

func cfg() *config.Config { return &config.Config{} }

func TestRefVerbatim(t *testing.T) {
	c := cfg()
	c.Image.Ref = "ghcr.io/me/box:2026-06"
	res, err := Resolve(c)
	if err != nil {
		t.Fatal(err)
	}
	if res.Ref != "ghcr.io/me/box:2026-06" || res.Source != "config-ref" {
		t.Errorf("resolution: %+v", res)
	}
	if res.LocalBuild() {
		t.Error("a pinned ref is never built by agentbox")
	}
	if len(res.Warnings) != 0 {
		t.Errorf("a pinned ref alone must resolve without warnings: %q", res.Warnings)
	}
}

// A project that says nothing about its image gets an error, not a box built
// from something agentbox picked. This is the refusal path, so it is asserted
// on directly.
func TestNoImageIsAnError(t *testing.T) {
	_, err := Resolve(cfg())
	if err == nil {
		t.Fatal("a project with neither [image].ref nor [image].dockerfile must be refused")
	}
	if _, ok := err.(ErrNoImage); !ok {
		t.Fatalf("want ErrNoImage, got %T", err)
	}
	// The refusal has to carry the way out, both of them, by name.
	for _, want := range []string{"dockerfile", "ref", "agentbox init"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not mention %q:\n%s", want, err)
		}
	}
}

func TestDockerfileSourceBuildsUserFileByContent(t *testing.T) {
	c := cfg()
	dir := t.TempDir()
	path := filepath.Join(dir, "agentbox.dockerfile")
	if err := os.WriteFile(path, []byte("FROM ubuntu:26.04\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c.Image.Dockerfile = path

	res, err := Resolve(c)
	if err != nil {
		t.Fatal(err)
	}
	if res.Source != "dockerfile" || !res.LocalBuild() {
		t.Errorf("resolution: %+v", res)
	}
	want := "agentbox/box:" + DockerfileDigest([]byte("FROM ubuntu:26.04\n"))
	if res.Ref != want {
		t.Errorf("ref = %q, want %q (content-addressed)", res.Ref, want)
	}
	if len(res.Warnings) != 0 {
		t.Errorf("a project's own Dockerfile must resolve without warnings: %q", res.Warnings)
	}

	// Editing the file changes the tag so a rebuild is triggered.
	if err := os.WriteFile(path, []byte("FROM ubuntu:26.04\nRUN true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res2, err := Resolve(c)
	if err != nil {
		t.Fatal(err)
	}
	if res2.Ref == want {
		t.Error("editing the Dockerfile must change the resolved tag")
	}
}

func TestDockerfileMissingWarnsButStaysStable(t *testing.T) {
	c := cfg()
	c.Image.Dockerfile = filepath.Join(t.TempDir(), "nope.dockerfile")
	res, err := Resolve(c)
	if err != nil {
		t.Fatal(err)
	}
	if res.Source != "dockerfile" || res.Ref == "" {
		t.Errorf("a missing Dockerfile must still yield a stable dockerfile resolution: %+v", res)
	}
	if len(res.Warnings) == 0 {
		t.Error("a missing Dockerfile must warn")
	}
	res2, _ := Resolve(c)
	if res2.Ref != res.Ref {
		t.Error("the path-based fallback tag must be stable")
	}
}

func TestRefWinsOverDockerfile(t *testing.T) {
	c := cfg()
	c.Image.Ref = "ghcr.io/me/box:1"
	c.Image.Dockerfile = "/tmp/whatever"
	res, err := Resolve(c)
	if err != nil {
		t.Fatal(err)
	}
	if res.Source != "config-ref" {
		t.Errorf("ref must take precedence: %+v", res)
	}
	var found bool
	for _, wmsg := range res.Warnings {
		if strings.Contains(wmsg, "dockerfile is ignored") {
			found = true
		}
	}
	if !found {
		t.Error("setting both ref and dockerfile must warn that the dockerfile is ignored")
	}
}

func TestScaffoldRequirements(t *testing.T) {
	df := Scaffold()

	for _, want := range []string{
		"FROM " + ScaffoldBase,
		"useradd -m -u",            // non-root user at the invoking uid
		"userdel",                  // reclaiming an existing uid (ubuntu at 1000)
		"AGENTBOX_GUEST_ROOT=deny", // sudo varies by build arg, not by image
		"apt-get purge -y sudo",    // no sudo under container
		"chmod a-s",                // strip setuid/setgid
		"safe.directory",           // git safe.directory *
		"USER agent",
		"WORKDIR /home/agent",
	} {
		if !strings.Contains(df, want) {
			t.Errorf("scaffolded Dockerfile missing %q", want)
		}
	}
	for _, forbid := range []string{"API_KEY", "ANTHROPIC_API_KEY", "GH_TOKEN"} {
		if strings.Contains(df, forbid) {
			t.Errorf("scaffolded Dockerfile must not embed credentials (%s)", forbid)
		}
	}
	if Scaffold() != df {
		t.Error("scaffold generation must be deterministic")
	}
	// It states what agentbox needs of any image, in the words the docs cite.
	if !strings.Contains(uncomment(df), BoxImageContract) {
		t.Error("the scaffolded Dockerfile must carry the box image contract verbatim")
	}
	for _, want := range []string{"[image].dockerfile", "--recreate --rebuild"} {
		if !strings.Contains(df, want) {
			t.Errorf("scaffolded Dockerfile does not explain %q", want)
		}
	}
}

// The scaffold installs a shell and nothing else. Every toolchain and every
// agent agentbox used to install assumed a base image, a package manager and an
// upstream layout that the next project changes; what a box contains is stated
// by the project, in the file it owns, so nothing here may grow an installer
// back.
func TestScaffoldInstallsNoToolchainOrAgent(t *testing.T) {
	df := Scaffold()
	for _, forbid := range []string{
		"nodesource", "deb.nodesource.com", "nodejs",
		"astral.sh", "uv python install",
		"dotnet-sdk", "packages.microsoft.com",
		"dl.google.com/go", "/usr/local/go",
		"rustup", "cargo",
		"claude-code", "downloads.claude.ai",
	} {
		if strings.Contains(df, forbid) {
			t.Errorf("the scaffolded baseline installs %q; that is the project's decision, not agentbox's", forbid)
		}
	}
}

// sudo is the one setuid binary that survives the strip, and only where the
// tier grants guest root. A stripped sudo is installed, on PATH and inert -- a
// box that cannot reach root and cannot say why.
//
// It is restored after the strip rather than excluded from it because on
// Ubuntu `sudo` is a symlink through /etc/alternatives to a differently-named
// binary: an exclusion by the path `command -v` reports does not match the
// file `find` visits, which is how this passed a text test and shipped a box
// with an inert sudo.
func TestSetuidStripRestoresSudoOnlyUnderGuestRoot(t *testing.T) {
	df := Scaffold()

	strip := strings.Index(df, "chmod a-s")
	if strip < 0 {
		t.Fatal("the scaffolded baseline must strip setuid/setgid bits")
	}
	if restore := strings.Index(df, "chmod u+s"); restore < strip {
		t.Error("sudo's bit must be restored after the strip, not excluded from it")
	}
	if !strings.Contains(df, `bin=$(readlink -f "$(command -v sudo)")`) {
		t.Error("the restore must resolve the alternatives symlink to the file find visits")
	}
	if !strings.Contains(df, `su agent -s /bin/sh -c 'sudo -n true'`) {
		t.Error("the build must prove sudo still works as the unprivileged user, not assume it")
	}
	// The strip runs last: an install layer added after it would keep its bits.
	for _, earlier := range []string{"useradd -m -u", "apt-get purge -y sudo", "safe.directory"} {
		if i := strings.Index(df, earlier); i > strip {
			t.Errorf("%q is generated after the setuid strip, so its setuid bits survive", earlier)
		}
	}
}

// uncomment strips the "# " the scaffold's header carries, so prose embedded
// in it can be compared against its source constant.
func uncomment(df string) string {
	var out []string
	for _, line := range strings.Split(df, "\n") {
		out = append(out, strings.TrimPrefix(strings.TrimPrefix(line, "#"), " "))
	}
	return strings.Join(out, "\n")
}

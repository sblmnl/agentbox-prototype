package netpol

import (
	"strings"
	"testing"
)

func TestAllowlistEvaluation(t *testing.T) {
	p, err := Resolve("proxy",
		[]string{"api.github.com", "registry.internal.example.com", ".corp.example.org"},
		[]string{"github.com"}, true)
	if err != nil {
		t.Fatal(err)
	}
	// deny is evaluated first and wins.
	if p.Allowed("github.com") {
		t.Error("denied domain must lose")
	}
	if !p.Allowed("api.github.com") || !p.Allowed("registry.internal.example.com") {
		t.Error("explicit allow must work")
	}
	// leading '.' matches the domain and its subdomains.
	if !p.Allowed("corp.example.org") || !p.Allowed("deep.sub.corp.example.org") {
		t.Error("leading-dot entry must match domain and subdomains")
	}
	// a bare entry matches exactly, not subdomains.
	if p.Allowed("evil.registry.internal.example.com") {
		t.Error("bare entry must not match subdomains")
	}
	// default deny.
	if p.Allowed("exfil.example.net") {
		t.Error("unlisted domain must be denied")
	}
}

// Nothing is allowed that the project did not write down. An allowlist that
// arrived from anywhere other than [network].allow -- a curated bundle, a
// default, an entry implied by some other setting -- is egress nobody reviewed,
// so an empty configuration must produce an empty policy.
func TestNothingIsAllowedImplicitly(t *testing.T) {
	p, err := Resolve("proxy", nil, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Allow) != 0 {
		t.Errorf("an empty [network].allow must allow nothing, got %q", p.Allow)
	}
	for _, host := range []string{"api.anthropic.com", "github.com", "registry.npmjs.org", "archive.ubuntu.com"} {
		if p.Allowed(host) {
			t.Errorf("%q is reachable without the project allowing it", host)
		}
	}
	// And the generated proxy config must not name a domain either.
	conf, err := p.SquidConfig(3128, "1h", "5m")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(conf, "acl allowed dstdomain") {
		t.Errorf("empty policy generated an allow ACL:\n%s", conf)
	}
	if !strings.Contains(conf, "http_access deny all") {
		t.Error("the terminal deny must be present even with an empty allowlist")
	}
}

func TestIPAndCIDREntriesError(t *testing.T) {
	if _, err := Resolve("proxy", []string{"10.0.0.1"}, nil, true); err == nil {
		t.Error("IP literal must error, not be dropped")
	}
	if _, err := Resolve("proxy", []string{"10.0.0.0/8"}, nil, true); err == nil {
		t.Error("CIDR must error, not be dropped")
	}
}

func TestSquidConfigAndProxyEnv(t *testing.T) {
	p, err := Resolve("proxy", []string{"pypi.org"}, []string{"bad.example.com"}, true)
	if err != nil {
		t.Fatal(err)
	}
	conf, err := p.SquidConfig(3128, "1h", "5m")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"http_access deny all",      // explicit terminal deny
		"cache deny all",            // no caching
		"forwarded_for delete",      // client-identifying headers stripped
		"pypi.org",                  // allow entries present
		"bad.example.com",           // deny entries present
		"read_timeout 3600 seconds", // long enough for streamed responses
		"access_log stdio:",         // audit = true keeps the request log
		// An allowed domain is allowed for HTTPS, not for anything that
		// happens to be listening on another port behind it.
		"http_access deny CONNECT !SSL_ports",
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("squid config missing %q:\n%s", want, conf)
		}
	}
	// deny rules appear before allow rules (deny wins).
	if strings.Index(conf, "bad.example.com") > strings.Index(conf, "http_access allow allowed") {
		t.Error("deny rules must precede allow rules")
	}
	// The CONNECT port restriction must precede the allow rule too: squid is
	// first-match-wins, so an allow above it makes it dead.
	if strings.Index(conf, "http_access deny CONNECT !SSL_ports") > strings.Index(conf, "http_access allow allowed") {
		t.Error("the CONNECT port restriction must precede the allow rule, or it never fires")
	}

	env := ProxyEnv("http://proxy:3128")
	for _, k := range []string{"http_proxy", "HTTP_PROXY", "https_proxy", "HTTPS_PROXY", "no_proxy", "NO_PROXY"} {
		if env[k] == "" {
			t.Errorf("proxy env missing %s (both casings)", k)
		}
	}
}

// The schema accepts compound durations, so the generator has to render one.
// Swapping the trailing suffix turned "1h30m" into "read_timeout 1h30 minutes",
// which squid refuses to parse -- and a sidecar that exits FATAL before it
// binds presents as a network fault rather than a dead proxy.
func TestSquidDurationsRenderEveryAcceptedForm(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"1h", "3600 seconds"},
		{"5m", "300 seconds"},
		{"90s", "90 seconds"},
		{"1h30m", "5400 seconds"},
		{"2h15m30s", "8130 seconds"},
		{"0", "0 seconds"},
	} {
		got, err := squidDuration("network.proxy.read_timeout", tc.in)
		if err != nil {
			t.Errorf("%q: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("%q rendered as %q, want %q", tc.in, got, tc.want)
		}
	}
	// A value that cannot be rendered stops the box being created rather than
	// travelling into a squid.conf squid will reject.
	if _, err := squidDuration("network.proxy.read_timeout", "later"); err == nil {
		t.Error("an unparseable duration must error, not be rendered as something")
	}
	if _, err := squidDuration("network.proxy.read_timeout", ""); err == nil {
		t.Error("an unset duration must error: agentbox has no default for it")
	}
}

// audit = false is a real setting, not a decoration: it must change the
// generated configuration, and the generated configuration must say so.
func TestAuditOffRemovesTheRequestLog(t *testing.T) {
	p, err := Resolve("proxy", []string{"pypi.org"}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	conf, err := p.SquidConfig(3128, "1h", "5m")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(conf, "access_log stdio:") {
		t.Errorf("audit = false still logs every request:\n%s", conf)
	}
	if !strings.Contains(conf, "access_log none") {
		t.Errorf("audit = false must disable the log explicitly:\n%s", conf)
	}
	// Turning the log off must not turn the policy off.
	if !strings.Contains(conf, "http_access deny all") {
		t.Error("the terminal deny must survive audit = false")
	}
}

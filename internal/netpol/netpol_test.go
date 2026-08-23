package netpol

import (
	"strings"
	"testing"
)

func TestAllowlistEvaluation(t *testing.T) {
	p, err := Resolve("proxy",
		[]string{"api.github.com", "registry.internal.example.com", ".corp.example.org"},
		[]string{"github.com"})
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
	p, err := Resolve("proxy", nil, nil)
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
	conf := p.SquidConfig(3128, "1h", "5m")
	if strings.Contains(conf, "acl allowed dstdomain") {
		t.Errorf("empty policy generated an allow ACL:\n%s", conf)
	}
	if !strings.Contains(conf, "http_access deny all") {
		t.Error("the terminal deny must be present even with an empty allowlist")
	}
}

func TestIPAndCIDREntriesError(t *testing.T) {
	if _, err := Resolve("proxy", []string{"10.0.0.1"}, nil); err == nil {
		t.Error("IP literal must error, not be dropped")
	}
	if _, err := Resolve("proxy", []string{"10.0.0.0/8"}, nil); err == nil {
		t.Error("CIDR must error, not be dropped")
	}
}

func TestSquidConfigAndProxyEnv(t *testing.T) {
	p, err := Resolve("proxy", []string{"pypi.org"}, []string{"bad.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	conf := p.SquidConfig(3128, "1h", "5m")
	for _, want := range []string{
		"http_access deny all", // explicit terminal deny
		"cache deny all",       // no caching
		"forwarded_for delete", // client-identifying headers stripped
		"pypi.org",             // allow entries present
		"bad.example.com",      // deny entries present
		"read_timeout 1 hours", // long enough for streamed responses
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("squid config missing %q:\n%s", want, conf)
		}
	}
	// deny rules appear before allow rules (deny wins).
	if strings.Index(conf, "bad.example.com") > strings.Index(conf, "http_access allow") {
		t.Error("deny rules must precede allow rules")
	}

	env := ProxyEnv("http://proxy:3128")
	for _, k := range []string{"http_proxy", "HTTP_PROXY", "https_proxy", "HTTPS_PROXY", "no_proxy", "NO_PROXY"} {
		if env[k] == "" {
			t.Errorf("proxy env missing %s (both casings)", k)
		}
	}
}

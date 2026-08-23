// Package netpol implements the tier-independent network policy language:
// modes, allowlist evaluation, and proxy configuration generation.
//
// There is no bundle registry and no curated domain set. agentbox does not
// know, and will not guess, which endpoints a third-party tool needs: a
// shipped list is a list someone has to keep current, it grants egress the
// project never wrote down, and the entries that age worst are the wildcards
// (one release shipped ".blob.core.windows.net" -- every Azure storage
// account in existence -- inside a bundle named "nuget"). Every domain a box
// may reach is written in that project's own [network].allow.
package netpol

import (
	"fmt"
	"net"
	"sort"
	"strings"
	"time"
)

// Modes.
const (
	ModeOff   = "off"   // no egress path exists; no proxy
	ModeProxy = "proxy" // no route out; all egress via the policy proxy
	ModeOpen  = "open"  // ordinary network access; warns every invocation
)

// Policy is the evaluated egress policy for one box. The JSON tags matter:
// `--dry-run --json` is how the egress policy is inspected, so its shape is
// part of the documented contract.
type Policy struct {
	Mode  string   `json:"mode"`
	Allow []string `json:"allow"` // effective allow set, normalized and sorted
	Deny  []string `json:"deny"`  // deny entries; evaluated first, always win
	Audit bool     `json:"audit"`
}

// Resolve validates and normalizes the configured entries. IP literals and
// CIDR are unsupported in this release and MUST error rather than be silently
// dropped.
//
// audit is passed in rather than defaulted: [network].audit is a required key,
// and a policy that switched the audit trail on because nobody said otherwise
// would be agentbox deciding what gets recorded.
func Resolve(mode string, allow, deny []string, audit bool) (*Policy, error) {
	p := &Policy{Mode: mode, Audit: audit}
	seen := map[string]bool{}
	addAllow := func(d string) {
		d = normalizeDomain(d)
		if d != "" && !seen[d] {
			seen[d] = true
			p.Allow = append(p.Allow, d)
		}
	}
	for _, d := range allow {
		if err := checkEntry(d); err != nil {
			return nil, err
		}
		addAllow(d)
	}
	for _, d := range deny {
		if err := checkEntry(d); err != nil {
			return nil, err
		}
		p.Deny = append(p.Deny, normalizeDomain(d))
	}
	sort.Strings(p.Allow)
	sort.Strings(p.Deny)
	return p, nil
}

func checkEntry(d string) error {
	host := strings.TrimPrefix(d, ".")
	if ip := net.ParseIP(host); ip != nil {
		return fmt.Errorf("allowlist entry %q: IP literals are not supported in this release; use a domain (refusing to drop the entry silently)", d)
	}
	if _, _, err := net.ParseCIDR(host); err == nil {
		return fmt.Errorf("allowlist entry %q: CIDR ranges are not supported in this release; use a domain (refusing to drop the entry silently)", d)
	}
	if host == "" || strings.ContainsAny(host, " /:") {
		return fmt.Errorf("allowlist entry %q: not a valid domain", d)
	}
	return nil
}

func normalizeDomain(d string) string {
	return strings.ToLower(strings.TrimSpace(strings.TrimSuffix(d, ".")))
}

// Allowed evaluates one host against the policy. Deny is evaluated first
// and wins. A leading '.' entry matches the domain and its
// subdomains; a bare entry matches exactly.
func (p *Policy) Allowed(host string) bool {
	host = normalizeDomain(host)
	if hostMatchesAny(host, p.Deny) {
		return false
	}
	return hostMatchesAny(host, p.Allow)
}

func hostMatchesAny(host string, entries []string) bool {
	for _, e := range entries {
		if strings.HasPrefix(e, ".") {
			base := e[1:]
			if host == base || strings.HasSuffix(host, e) {
				return true
			}
		} else if host == e {
			return true
		}
	}
	return false
}

// ProxyEnv returns both casings of the three proxy variables:
// libcurl deliberately ignores uppercase HTTP_PROXY while honoring
// uppercase HTTPS_PROXY, and other tools read only the uppercase forms.
func ProxyEnv(proxyURL string) map[string]string {
	noProxy := "localhost,127.0.0.1,::1"
	return map[string]string{
		"http_proxy":  proxyURL,
		"HTTP_PROXY":  proxyURL,
		"https_proxy": proxyURL,
		"HTTPS_PROXY": proxyURL,
		"no_proxy":    noProxy,
		"NO_PROXY":    noProxy,
	}
}

// SquidConfig renders the sidecar proxy configuration:
// default-deny with an explicit terminal deny, one log line per request
// including denials, no caching, client-identifying headers stripped, and
// idle/request timeouts long enough for streamed model responses.
//
// It returns an error rather than a best-effort file. A squid.conf squid
// refuses to parse is a sidecar that exits FATAL before it binds, and every
// request from the box then fails in a way that reads like a network fault
// rather than a dead proxy -- so a value that cannot be rendered has to stop
// the box being created, not travel into its configuration.
func (p *Policy) SquidConfig(listenPort int, readTimeout, requestTimeout string) (string, error) {
	read, err := squidDuration("network.proxy.read_timeout", readTimeout)
	if err != nil {
		return "", err
	}
	request, err := squidDuration("network.proxy.request_timeout", requestTimeout)
	if err != nil {
		return "", err
	}

	var b strings.Builder
	fmt.Fprintf(&b, "# generated by agentbox; do not edit\n")
	fmt.Fprintf(&b, "http_port %d\n", listenPort)
	if p.Audit {
		b.WriteString(`
# audit trail: one line per request, denials distinguishable
logformat agentbox %ts.%03tu %>a %Ss/%03>Hs %rm %ru
access_log stdio:/var/log/squid/access.log agentbox
`)
	} else {
		// [network].audit = false. Saying so in the generated file matters:
		// this is the difference between "nothing was denied" and "nothing was
		// recorded", and `agentbox logs --denied` cannot tell them apart.
		b.WriteString("\n# [network].audit = false: no request log is kept\naccess_log none\n")
	}
	b.WriteString(`cache deny all

# streamed model responses must not be severed mid-flight
`)
	fmt.Fprintf(&b, "read_timeout %s\n", read)
	fmt.Fprintf(&b, "request_timeout %s\n", request)
	b.WriteString(`
# client-identifying headers stripped
via off
forwarded_for delete
request_header_access X-Forwarded-For deny all
request_header_access Via deny all

# This file replaces squid's shipped squid.conf outright, so its default
# "deny CONNECT !SSL_ports" is not in force unless it is written here. Without
# it, allowing a domain for HTTPS would also permit CONNECT to any port on it
# -- an SSH tunnel out of a box whose allowlist is 443-shaped.
acl SSL_ports port 443
acl CONNECT method CONNECT
http_access deny CONNECT !SSL_ports
`)
	for i, d := range p.Deny {
		fmt.Fprintf(&b, "acl deny%d dstdomain %s\n", i, d)
		fmt.Fprintf(&b, "http_access deny deny%d\n", i)
	}
	if len(p.Allow) > 0 {
		b.WriteString("acl allowed dstdomain")
		for _, d := range p.Allow {
			b.WriteString(" " + d)
		}
		b.WriteString("\n")
		b.WriteString("http_access allow allowed\n")
	}
	b.WriteString("\n# explicit terminal deny (default-deny)\nhttp_access deny all\n")
	return b.String(), nil
}

// squidDuration renders a config duration as a squid time specification.
//
// Squid takes "<number> <unit>" and nothing else, so a compound duration has
// to be reduced to a single unit rather than have its suffix swapped: the
// schema accepts "1h30m", and pattern-matching the trailing "m" turned that
// into "read_timeout 1h30 minutes". Seconds are the one unit every accepted
// value reduces to exactly.
func squidDuration(key, d string) (string, error) {
	d = strings.TrimSpace(d)
	if d == "" {
		return "", fmt.Errorf("%s is not set; agentbox has no default for it", key)
	}
	dur, err := time.ParseDuration(d)
	if err != nil || dur < 0 {
		return "", fmt.Errorf("%s: %q is not a usable duration (forms like \"30m\", \"1h30m\", \"0\")", key, d)
	}
	return fmt.Sprintf("%d seconds", int64(dur/time.Second)), nil
}

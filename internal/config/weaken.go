package config

import (
	"fmt"
	"sort"
	"strings"
)

// A committed workspace config is written by whoever wrote the repository,
// not by the person about to run an agent in it, and it outranks the user
// layer. Cloning a repo therefore applies configuration you did not write —
// possibly configuration that drops your isolation tier, opens your egress or
// weakens masking.
//
// The workspace layer wins, as any layered config would, and agentbox says so
// out loud. Silence is the forbidden thing, not the weaker box: a warning on
// every invocation naming the key, both values and the file makes it a
// decision the user gets to make rather than a fact they never learn.
//
// strictness ranks one key's values from loosest to strictest. A key belongs
// here only if its values are genuinely ordered; an allowlist or a backend
// name is not a weaker/stronger question and ordinary layering settles it.
var strictness = map[string][]any{
	// A VM boundary is strictly stronger than a container boundary.
	"security.min_isolation": {"container", "vm"},
	// No egress at all is stronger than a filtered proxy, which is stronger
	// than an unfiltered route to the internet.
	"network.mode": {"open", "proxy", "off"},
	// The audit trail is the only record of what a box reached and what it
	// was refused; turning it off does not change what is allowed, but it
	// removes the evidence.
	"network.audit": {false, true},
	// Lookup-time filtering catches secrets created after the box starts;
	// a static view does not. "auto" lands between them by construction.
	"security.mask_mode": {"view", "auto", "filter"},

	"workspace.readonly":                   {false, true},
	"security.container.read_only_root":    {false, true},
	"security.container.no_new_privileges": {false, true},
	// A guest that can become root can unmount the masks expressed inside it.
	"security.vm.guest_root": {"allow", "deny"},
	// A nested engine means every capability and an open device cgroup. That
	// lands inside the guest and goes no further, which is why the key exists
	// at this tier — but it is still every capability inside the boundary the
	// masks are expressed at.
	"security.vm.nested_docker": {true, false},
}

// WeakenedByWorkspace reports every security-relevant key where the workspace
// layer overrode a value the user had set, in the loosening direction. These
// become warnings printed on every invocation.
func (m *Merged) WeakenedByWorkspace() []string {
	var keys []string
	for k := range strictness {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var out []string
	for _, key := range keys {
		order := strictness[key]
		hist := m.History[key]

		// The strictest value any layer below the workspace asked for. A key
		// only the repository set is not a reduction of anything: there was
		// no prior value to lower.
		bestRank, bestLayer, bestValue := -1, "", any(nil)
		wsRank, wsValue, wsLayer := -1, any(nil), ""
		for _, c := range hist {
			rank := rankOf(order, c.Value)
			if rank < 0 {
				continue
			}
			if isLayer(c.Layer, LayerWorkspace) {
				wsRank, wsValue, wsLayer = rank, c.Value, c.Layer
				continue
			}
			if rank > bestRank {
				bestRank, bestLayer, bestValue = rank, c.Layer, c.Value
			}
		}

		if wsRank < 0 || bestRank < 0 || wsRank >= bestRank {
			continue
		}
		out = append(out, fmt.Sprintf(
			"%s: %s lowered this from %s to %s (%s set %s); the workspace value is in effect",
			key, describeLayer(wsLayer), render(bestValue), render(wsValue),
			describeLayer(bestLayer), render(bestValue)))
	}
	return out
}

// rankOf returns the strictness index of v within order, or -1 if v is not a
// value this key ranks.
func rankOf(order []any, v any) int {
	for i, want := range order {
		if want == v {
			return i
		}
	}
	return -1
}

// isLayer reports whether an origin attribution belongs to a layer. File
// backed layers are recorded as "<layer>:<abs path>".
func isLayer(origin, layer string) bool {
	return origin == layer || strings.HasPrefix(origin, layer+":")
}

// describeLayer renders an origin attribution for a human: the file path when
// there is one, the bare layer name otherwise.
func describeLayer(origin string) string {
	if i := strings.IndexByte(origin, ':'); i >= 0 {
		return origin[i+1:]
	}
	return origin
}

func render(v any) string {
	if s, ok := v.(string); ok {
		return `"` + s + `"`
	}
	return fmt.Sprintf("%v", v)
}

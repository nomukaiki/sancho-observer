package collector

import (
	"slices"
	"strings"
	"unicode"
)

// Bounds for client capability keys (ADR 0015).
const (
	maxCapabilities   = 64
	maxCapabilityLen  = 128
	elicitationKey    = "elicitation"
	elicitationPrefix = elicitationKey + "."
)

// Capabilities normalizes the client capability keys an SDK sent: trimmed, without empty,
// oversize or control-character keys, deduplicated, sorted and bounded. An "elicitation"
// without sub-keys also gets "elicitation.form": in MCP 2025-11-25 an empty elicitation
// object means form mode. known is true when the SDK said so or sent any key.
func Capabilities(in []string, known bool) ([]string, bool) {
	out := make([]string, 0, min(len(in), maxCapabilities)+1)
	for _, k := range in {
		k = strings.TrimSpace(k)
		if k == "" || len(k) > maxCapabilityLen || strings.IndexFunc(k, unicode.IsControl) >= 0 {
			continue
		}
		out = append(out, k)
	}
	if len(out) > 0 {
		known = true
	}
	if slices.Contains(out, elicitationKey) && !slices.ContainsFunc(out, func(k string) bool {
		return strings.HasPrefix(k, elicitationPrefix)
	}) {
		out = append(out, elicitationPrefix+"form")
	}
	slices.Sort(out)
	out = slices.Compact(out)
	if len(out) > maxCapabilities {
		out = out[:maxCapabilities]
	}
	return out, known
}

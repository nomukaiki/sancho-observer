package sancho

import (
	"encoding/json"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	maxCapabilityKeys     = 64
	maxCapabilityKeyBytes = 128
	metaClientCaps        = "io.modelcontextprotocol/clientCapabilities"
)

// CapabilityKeys returns the compact form of a client capabilities object (ADR 0015): every
// top-level key, plus "parent.child" for each key of an object value, sorted. Keys whose value
// is nil or false are left out; values are never sent. For example
// {"elicitation": {"form": {}}, "extensions": {"io.modelcontextprotocol/ui": {...}}} gives
// ["elicitation", "elicitation.form", "extensions", "extensions.io.modelcontextprotocol/ui"].
func CapabilityKeys(capabilities map[string]any) []string {
	keys := make([]string, 0, len(capabilities))
	add := func(k string) {
		if k != "" && len(k) <= maxCapabilityKeyBytes {
			keys = append(keys, k)
		}
	}
	for k, v := range capabilities {
		if !present(v) {
			continue
		}
		add(k)
		if sub, ok := v.(map[string]any); ok {
			for s, sv := range sub {
				if present(sv) {
					add(k + "." + s)
				}
			}
		}
	}
	slices.Sort(keys)
	keys = slices.Compact(keys)
	if len(keys) > maxCapabilityKeys {
		keys = keys[:maxCapabilityKeys]
	}
	return keys
}

func present(v any) bool {
	if v == nil {
		return false
	}
	b, ok := v.(bool)
	return !ok || b
}

// typedCapabilityKeys converts the go-sdk's ClientCapabilities (from initialize, or decoded
// from _meta by the go-sdk) to keys.
func typedCapabilityKeys(c *mcp.ClientCapabilities) []string {
	b, err := json.Marshal(c)
	if err != nil {
		return nil
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	// The deprecated Roots field is a struct and always marshals; RootsV2 says whether the
	// client declared roots.
	if c.RootsV2 == nil && !c.Roots.ListChanged {
		delete(m, "roots")
	}
	keys := CapabilityKeys(m)
	if keys == nil {
		keys = []string{}
	}
	return keys
}

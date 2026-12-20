package redact

import (
	"encoding/json"
	"strings"
)

// RestoreText replaces valid placeholders in s with their real values from
// vault. When innerJSONEscaped is true, restored values are JSON-escaped (without
// surrounding quotes) so they remain valid inside JSON-encoded tool argument
// strings.
func RestoreText(vault *Vault, s string, innerJSONEscaped bool) (string, map[string]int, int) {
	if vault == nil || !vault.HasEntries() || !strings.Contains(s, "{{") {
		return s, nil, 0
	}
	var (
		b          strings.Builder
		put        map[string]int
		unresolved int
		last       int
		changed    bool
	)
	for i := 0; i < len(s); {
		start, end := nextPlaceholder(s, i)
		if start < 0 {
			break
		}
		p := s[start:end]
		val, ok := vault.Lookup(p)
		if !ok {
			unresolved++
			i = end
			continue
		}
		if !changed {
			b.Grow(len(s) + 32)
			changed = true
		}
		b.WriteString(s[last:start])
		replacement := val
		if innerJSONEscaped {
			replacement = escapeJSONInner(val)
		}
		b.WriteString(replacement)
		if put == nil {
			put = make(map[string]int)
		}
		put[p]++
		last = end
		i = end
	}
	if !changed {
		return s, put, unresolved
	}
	b.WriteString(s[last:])
	return b.String(), put, unresolved
}

func escapeJSONInner(s string) string {
	b, err := json.Marshal(s)
	if err != nil || len(b) < 2 {
		return s
	}
	return string(b[1 : len(b)-1])
}

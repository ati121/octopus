package redact

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"strings"
	"sync"
	"sync/atomic"
)

// placeholderAlphabet is a 32-char lowercase alphabet without 0, 1, i, l.
// Because '1' is absent, the documentation example {{NAME_ab12cd34}} can never
// be mistaken for a real placeholder.
const (
	placeholderAlphabet = "abcdefghjkmnopqrstuvwxyz23456789"
	placeholderHashLen  = 8
	maxVaultEntries     = 16384
	minKnownLen         = 8
)

var placeholderEncoding = base32.NewEncoding(placeholderAlphabet).WithPadding(base32.NoPadding)

type knownEntry struct {
	value       string
	placeholder string
	kind        string
	cat         string
}

// Vault holds mappings for a single outbound attempt or log in memory only.
type Vault struct {
	mu         sync.RWMutex
	key        []byte
	values     map[string]string // placeholder -> real value
	order      []string          // insertion order for bounded eviction
	known      map[string][]knownEntry
	knownBits  [64]uint64
	hasEntries atomic.Bool
}

// NewVault creates a Vault with the provided HMAC key (or a random 32-byte key
// when key is empty).
func NewVault(key []byte) *Vault {
	v := &Vault{
		values: make(map[string]string),
		known:  make(map[string][]knownEntry),
	}
	v.SetKey(key)
	return v
}

// SetKey updates the HMAC key used to derive deterministic placeholders.
func (v *Vault) SetKey(key []byte) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(key) == 0 {
		buf := make([]byte, 32)
		_, _ = rand.Read(buf)
		v.key = buf
		return
	}
	cp := make([]byte, len(key))
	copy(cp, key)
	v.key = cp
}

// Reset clears all in-memory secret mappings while keeping the HMAC key.
func (v *Vault) Reset() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.values = make(map[string]string)
	v.order = nil
	v.known = make(map[string][]knownEntry)
	clear(v.knownBits[:])
	v.hasEntries.Store(false)
}

// HasEntries reports whether any placeholder has been registered in memory.
func (v *Vault) HasEntries() bool {
	if v == nil {
		return false
	}
	return v.hasEntries.Load()
}

// Placeholder computes a deterministic placeholder for (kind, value) and,
// unless dryRun is true, records the mapping in memory for response restoration
// and recognition in subsequent fields.
func (v *Vault) Placeholder(kind, cat, value string, dryRun bool) string {
	kind = NormalizeKind(kind)
	if v == nil {
		return "{{" + kind + "_aaaaaaaa}}"
	}

	v.mu.RLock()
	p := derivePlaceholder(v.key, kind, value)
	if dryRun {
		v.mu.RUnlock()
		return p
	}
	if existing, ok := v.values[p]; ok && existing == value {
		v.mu.RUnlock()
		return p
	}
	v.mu.RUnlock()

	v.mu.Lock()
	defer v.mu.Unlock()
	p = derivePlaceholder(v.key, kind, value)
	// Handle the astronomically unlikely hash collision between two distinct values.
	for attempt := 1; attempt <= 8; attempt++ {
		existing, ok := v.values[p]
		if !ok || existing == value {
			break
		}
		p = derivePlaceholder(v.key, kind, value+"\x00"+string(rune('0'+attempt)))
	}
	if _, exists := v.values[p]; !exists {
		if len(v.order) >= maxVaultEntries {
			evict := maxVaultEntries / 8
			for i := 0; i < evict && i < len(v.order); i++ {
				delete(v.values, v.order[i])
			}
			v.order = append([]string(nil), v.order[evict:]...)
			v.rebuildKnownLocked()
		}
		v.values[p] = value
		v.order = append(v.order, p)
		v.hasEntries.Store(true)
	}
	v.addKnownLocked(p, kind, cat, value)
	return p
}

// Lookup returns the original value for placeholder p if known in memory.
func (v *Vault) Lookup(p string) (string, bool) {
	if v == nil || !v.hasEntries.Load() {
		return "", false
	}
	v.mu.RLock()
	val, ok := v.values[p]
	v.mu.RUnlock()
	return val, ok
}

func derivePlaceholder(key []byte, kind, value string) string {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(kind))
	_, _ = mac.Write([]byte{0})
	_, _ = mac.Write([]byte(value))
	sum := mac.Sum(nil)
	encoded := placeholderEncoding.EncodeToString(sum[:5])
	return "{{" + kind + "_" + encoded[:placeholderHashLen] + "}}"
}

func gram4(s string, i int) uint32 {
	g := uint32(s[i]) | uint32(s[i+1])<<8 | uint32(s[i+2])<<16 | uint32(s[i+3])<<24
	return (g * 2654435761) >> 20 // 12 bits for the per-request filter
}

func (v *Vault) addKnownLocked(p, kind, cat, value string) {
	if kind == "TERM" || len(value) < minKnownLen {
		return
	}
	head := value[:minKnownLen]
	for i, existing := range v.known[head] {
		if existing.value == value {
			if p < existing.placeholder {
				v.known[head][i] = knownEntry{value: value, placeholder: p, kind: kind, cat: cat}
			}
			return
		}
	}
	v.known[head] = append(v.known[head], knownEntry{value: value, placeholder: p, kind: kind, cat: cat})
	g := gram4(value, 0)
	v.knownBits[g/64] |= 1 << (g % 64)
}

func (v *Vault) rebuildKnownLocked() {
	v.known = make(map[string][]knownEntry)
	clear(v.knownBits[:])
	for p, val := range v.values {
		kind := placeholderKind(p)
		if kind == "" {
			continue
		}
		v.addKnownLocked(p, kind, kindDefaultCat(kind), val)
	}
}

func (v *Vault) knownMatches(s string, opts Options) []span {
	if v == nil || !v.hasEntries.Load() || len(s) < minKnownLen {
		return nil
	}
	v.mu.RLock()
	defer v.mu.RUnlock()
	if len(v.known) == 0 {
		return nil
	}
	var out []span
	limit := len(s) - minKnownLen
	for i := 0; i <= limit; i++ {
		g := gram4(s, i)
		if v.knownBits[g/64]&(1<<(g%64)) == 0 {
			continue
		}
		candidates := v.known[s[i:i+minKnownLen]]
		if len(candidates) == 0 {
			continue
		}
		for _, cand := range candidates {
			end := i + len(cand.value)
			if end > len(s) || s[i:end] != cand.value {
				continue
			}
			if !opts.covers(cand.cat) {
				continue
			}
			out = append(out, span{
				start: i,
				end:   end,
				kind:  cand.kind,
				cat:   cand.cat,
			})
		}
	}
	return out
}

// HasPlaceholder reports whether s contains at least one syntactically valid
// Octopus redaction placeholder.
func HasPlaceholder(s string) bool {
	start, _ := nextPlaceholder(s, 0)
	return start >= 0
}

func nextPlaceholder(s string, i int) (int, int) {
	for i < len(s) {
		rel := strings.Index(s[i:], "{{")
		if rel < 0 {
			break
		}
		start := i + rel
		if end := matchPlaceholderAt(s, start); end > start {
			return start, end
		}
		i = start + 1
	}
	return -1, -1
}

// matchPlaceholderAt returns the exclusive end index if s[start:] begins with
// a valid {{KIND_xxxxxxxx}} placeholder, or -1 otherwise.
func matchPlaceholderAt(s string, start int) int {
	if start+2 >= len(s) || s[start] != '{' || s[start+1] != '{' {
		return -1
	}
	closeIdx := strings.Index(s[start+2:min(len(s), start+37)], "}}")
	if closeIdx < 0 {
		return -1
	}
	end := start + 2 + closeIdx + 2
	inner := s[start+2 : start+2+closeIdx]
	sep := strings.LastIndexByte(inner, '_')
	if sep <= 0 {
		return -1
	}
	kind := inner[:sep]
	hash := inner[sep+1:]
	if len(hash) != placeholderHashLen || !ValidKindName(kind) {
		return -1
	}
	for i := 0; i < len(hash); i++ {
		if strings.IndexByte(placeholderAlphabet, hash[i]) < 0 {
			return -1
		}
	}
	return end
}

func placeholderKind(p string) string {
	if len(p) < 14 || !strings.HasPrefix(p, "{{") || !strings.HasSuffix(p, "}}") {
		return ""
	}
	inner := p[2 : len(p)-2]
	sep := strings.LastIndexByte(inner, '_')
	if sep <= 0 {
		return ""
	}
	return inner[:sep]
}

// partialPlaceholderTail returns the starting index of a trailing substring of
// s that could be the prefix of a {{KIND_xxxxxxxx}} placeholder split across
// streaming deltas, or len(s) if no holdback is needed.
func partialPlaceholderTail(s string) int {
	if len(s) == 0 {
		return 0
	}
	// Maximum placeholder length: "{{" (2) + max kind (24) + "_" (1) + hash (8) + "}}" (2) = 37
	const maxLen = 37
	searchFrom := len(s) - maxLen
	if searchFrom < 0 {
		searchFrom = 0
	}
	for i := searchFrom; i < len(s); i++ {
		if s[i] != '{' {
			continue
		}
		if isPlaceholderPrefix(s[i:]) {
			return i
		}
	}
	return len(s)
}

func isPlaceholderPrefix(tail string) bool {
	n := len(tail)
	if n == 0 || tail[0] != '{' {
		return false
	}
	if n == 1 {
		return true // "{"
	}
	if tail[1] != '{' {
		return false
	}
	if n == 2 {
		return true // "{{"
	}
	body := tail[2:]
	if body[0] < 'A' || body[0] > 'Z' {
		return false
	}
	// State machine: KIND (A-Z0-9_, len <= 24) + '_' + hash (alphabet, len <= 8) + optional '}'
	i := 0
	for i < len(body) {
		c := body[i]
		if (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' {
			i++
			continue
		}
		break
	}
	if i == len(body) && i <= 24 {
		return true
	}
	// We must have seen '_' right before lowercase hash characters.
	// Note that digits '2'-'9' can appear in both KIND and hash, so locate the last '_'.
	sep := strings.LastIndexByte(body[:i], '_')
	if sep <= 0 || sep > 24 {
		return false
	}
	hashPart := body[sep+1:]
	j := 0
	for j < len(hashPart) && j < placeholderHashLen {
		if strings.IndexByte(placeholderAlphabet, hashPart[j]) < 0 {
			break
		}
		j++
	}
	if j == len(hashPart) {
		return true
	}
	// Only a trailing single '}' after full 8-char hash is still an incomplete placeholder.
	return j == placeholderHashLen && len(hashPart) == placeholderHashLen+1 && hashPart[j] == '}'
}

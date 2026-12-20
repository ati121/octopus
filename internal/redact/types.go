// Package redact implements deterministic in-memory privacy redaction for
// outbound LLM requests and streaming/non-streaming response restoration.
// Design and rule categories reference yetone/magpie (MIT license).
package redact

import (
	"errors"
	"fmt"
	"strings"
)

const (
	ActionMask  = "mask"
	ActionWarn  = "warn"
	ActionBlock = "block"
)

// ErrRedactionFailed signals an internal redaction engine failure. Callers must
// fail closed (503) and never forward the unmasked request upstream.
var ErrRedactionFailed = errors.New("redaction failed")

// Category describes an individual toggleable personal-data category.
type Category struct {
	ID    string   `json:"id"`
	Kinds []string `json:"kinds"`
	On    bool     `json:"default_on"`
}

// Categories lists all fine-grained personal-data categories controllable under
// Options.Personal. Core personal data (EMAIL, PHONE, ID_CARD, BANK_CARD) is
// always active whenever Options.Personal is true.
var Categories = []Category{
	{ID: "ssn", Kinds: []string{"SSN"}, On: true},
	{ID: "passport", Kinds: []string{"PASSPORT"}, On: true},
	{ID: "iban", Kinds: []string{"IBAN"}, On: true},
	{ID: "birthday", Kinds: []string{"BIRTHDAY"}, On: true},
	{ID: "mac", Kinds: []string{"MAC"}, On: true},
	{ID: "serial", Kinds: []string{"SERIAL"}, On: true},
	{ID: "uscc", Kinds: []string{"USCC"}, On: false},
	{ID: "home", Kinds: []string{"USERNAME"}, On: false},
	{ID: "userhost", Kinds: []string{"USERNAME", "HOSTNAME"}, On: false},
	{ID: "ip", Kinds: []string{"IP"}, On: false},
	{ID: "bucket", Kinds: []string{"BUCKET"}, On: false},
}

var categoryDefaults = func() map[string]bool {
	m := make(map[string]bool, len(Categories))
	for _, c := range Categories {
		m[c.ID] = c.On
	}
	return m
}()

// CustomRule defines a user-supplied regex redaction rule.
type CustomRule struct {
	Name    string `json:"name,omitempty"`
	Kind    string `json:"kind"`
	Pattern string `json:"pattern"`
}

// Options controls what values are matched and how hits are handled.
type Options struct {
	Secrets      bool
	Personal     bool
	Kinds        map[string]bool
	Words        []string
	WordsAnyCase bool
	WordsWhole   bool
	Rules        []CustomRule
	Allow        []string
	Actions      map[string]string
	DryRun       bool
	forLog       bool
}

// ForLog masks even warn-only matches and does not exempt protocol fields.
func (o Options) ForLog() Options {
	o.Actions = nil
	o.forLog = true
	return o
}

// Active reports whether Options enables at least one matcher.
func (o Options) Active() bool {
	return o.Secrets || o.Personal || len(o.Words) > 0 || len(o.Rules) > 0
}

func (o Options) covers(cat string) bool {
	switch cat {
	case "":
		return o.Secrets
	case catPersonal:
		return o.Personal
	}
	if !o.Personal {
		return false
	}
	if on, ok := o.Kinds[cat]; ok {
		return on
	}
	return categoryDefaults[cat]
}

func (o Options) actionFor(kind string) string {
	if len(o.Actions) == 0 {
		return ActionMask
	}
	if a, ok := o.Actions[kind]; ok {
		switch strings.ToLower(strings.TrimSpace(a)) {
		case ActionWarn:
			return ActionWarn
		case ActionBlock:
			return ActionBlock
		}
	}
	return ActionMask
}

// Hit records a matched sensitive value without retaining the plaintext value.
type Hit struct {
	Kind        string `json:"kind"`
	Action      string `json:"action"`
	Placeholder string `json:"placeholder,omitempty"`
	Len         int    `json:"len"`
	Count       int    `json:"count"`
}

// BlockedError is returned when a matched value has action == ActionBlock.
// It never contains the matched plaintext value.
type BlockedError struct {
	Hit Hit
}

func (e *BlockedError) Error() string {
	return fmt.Sprintf("request blocked by privacy redaction policy: kind=%s (%d chars)", e.Hit.Kind, e.Hit.Len)
}

// IsBlocked reports whether err is a redaction policy block.
func IsBlocked(err error) (*BlockedError, bool) {
	var be *BlockedError
	if errors.As(err, &be) && be != nil {
		return be, true
	}
	return nil, false
}

// IsFailClosed reports whether err must abort the request without failing over
// to another channel (either a policy block or an internal redaction error).
func IsFailClosed(err error) bool {
	if err == nil {
		return false
	}
	if _, ok := IsBlocked(err); ok {
		return true
	}
	return errors.Is(err, ErrRedactionFailed)
}

// NormalizeKind normalizes a custom rule kind into a placeholder-safe uppercase
// identifier (A-Z, 0-9, _). Empty or invalid input falls back to "CUSTOM".
func NormalizeKind(raw string) string {
	s := strings.ToUpper(strings.TrimSpace(raw))
	if s == "" {
		return "CUSTOM"
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_':
			b.WriteByte(c)
		case c == ' ' || c == '-' || c == '.':
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	for strings.Contains(out, "__") {
		out = strings.ReplaceAll(out, "__", "_")
	}
	if out == "" || out[0] < 'A' || out[0] > 'Z' {
		return "CUSTOM"
	}
	if len(out) > 24 {
		out = strings.TrimRight(out[:24], "_")
	}
	if out == "" {
		return "CUSTOM"
	}
	return out
}

// ValidKindName reports whether k is a valid placeholder kind identifier.
func ValidKindName(k string) bool {
	if len(k) == 0 || len(k) > 24 {
		return false
	}
	if k[0] < 'A' || k[0] > 'Z' {
		return false
	}
	for i := 1; i < len(k); i++ {
		c := k[i]
		if !((c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
			return false
		}
	}
	return true
}

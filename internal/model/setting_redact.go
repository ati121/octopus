package model

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/bestruirui/octopus/internal/redact"
)

const (
	maxRedactWords    = 500
	maxRedactWordLen  = 256
	maxRedactAllow    = 200
	maxRedactAllowLen = 256
	maxRedactRules    = 100
	maxRedactPattern  = 512
)

var validRedactCategoryIDs = func() map[string]bool {
	m := make(map[string]bool, len(redact.Categories))
	for _, c := range redact.Categories {
		m[c.ID] = true
	}
	return m
}()

func validateRedactKinds(raw string) error {
	var m map[string]bool
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return fmt.Errorf("redact_kinds must be a JSON object of boolean flags: %w", err)
	}
	for k := range m {
		if !validRedactCategoryIDs[k] {
			return fmt.Errorf("unknown redact category %q", k)
		}
	}
	return nil
}

func validateRedactStringList(raw string, field string, maxItems, maxLen int) error {
	var list []string
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return fmt.Errorf("%s must be a JSON string array: %w", field, err)
	}
	if len(list) > maxItems {
		return fmt.Errorf("%s exceeds maximum of %d items", field, maxItems)
	}
	for _, item := range list {
		trimmed := strings.TrimSpace(item)
		if len(trimmed) > maxLen {
			return fmt.Errorf("%s item exceeds maximum length of %d bytes", field, maxLen)
		}
	}
	return nil
}

func validateRedactRules(raw string) error {
	var rules []redact.CustomRule
	if err := json.Unmarshal([]byte(raw), &rules); err != nil {
		return fmt.Errorf("redact_rules must be a JSON array: %w", err)
	}
	if len(rules) > maxRedactRules {
		return fmt.Errorf("redact_rules exceeds maximum of %d rules", maxRedactRules)
	}
	for i, r := range rules {
		if strings.TrimSpace(r.Pattern) == "" {
			return fmt.Errorf("redact_rules[%d] pattern must not be empty", i)
		}
		if len(r.Pattern) > maxRedactPattern {
			return fmt.Errorf("redact_rules[%d] pattern exceeds %d bytes", i, maxRedactPattern)
		}
		if err := redact.ValidateCustomRule(r); err != nil {
			return fmt.Errorf("redact_rules[%d] invalid regex: %w", i, err)
		}
	}
	return nil
}

func validateRedactActions(raw string) error {
	var actions map[string]string
	if err := json.Unmarshal([]byte(raw), &actions); err != nil {
		return fmt.Errorf("redact_actions must be a JSON object: %w", err)
	}
	for kind, action := range actions {
		kind = strings.TrimSpace(kind)
		if !redact.ValidKindName(kind) {
			return fmt.Errorf("invalid redact kind %q", kind)
		}
		switch strings.ToLower(strings.TrimSpace(action)) {
		case "", redact.ActionMask, redact.ActionWarn, redact.ActionBlock:
		default:
			return fmt.Errorf("invalid redact action %q for kind %q", action, kind)
		}
	}
	return nil
}

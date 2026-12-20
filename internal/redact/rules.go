package redact

import (
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"
)

const catPersonal = "personal"

const (
	alnumCh = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	tokenCh = alnumCh + "_-"
	digitCh = "0123456789"
)

type span struct {
	start int
	end   int
	kind  string
	cat   string
}

type rule struct {
	kind     string
	cat      string
	re       *regexp.Regexp
	markers  []string // literal case-sensitive pre-filter (any match triggers)
	fold     []string // lowercase pre-filter (any match triggers)
	bound    string   // characters disallowed immediately adjacent to match
	ok       func(string) bool
	at       func(s string, a, b int) bool
	anyGroup bool
	groups   []string
	groupOK  []func(string) bool
}

// Match the same labels in text assignments and decoded JSON fields.
const secretLabel = `(?:\b(?:db_|database_|redis_|mysql_|postgres_|pg_|smtp_|mail_|jwt_|app_|auth_|oauth_|client_|signing_|encryption_|master_|admin_|root_|access_|refresh_|api_|webhook_|bearer_)?(?:password|passwd|pwd|secret|secret_key|api_key|apikey|access_token|refresh_token|auth_token|private_key|passphrase|credential|client_secret|bearer_token)|密码|密碼|密钥|密鑰)`

var secretField = regexp.MustCompile(`(?i)^` + secretLabel + `$`)

var builtinRules = []rule{
	// ================= Secrets =================
	// PEM private key blocks
	{
		kind:    "PRIVATE_KEY",
		re:      regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]{20,}?-----END [A-Z0-9 ]*PRIVATE KEY-----`),
		markers: []string{"PRIVATE KEY-----"},
	},
	// OpenAI / Anthropic / OpenRouter / Octopus API keys
	{
		kind:    "API_KEY",
		re:      regexp.MustCompile(`sk-(?:ant-api\d{2}-|proj-|svcacct-|or-v1-|octopus-)?[A-Za-z0-9_-]{20,}`),
		markers: []string{"sk-"},
		bound:   tokenCh,
	},
	// Relay keys like oc_sk_...
	{
		kind:    "API_KEY",
		re:      regexp.MustCompile(`oc_sk_[A-Za-z0-9_-]{16,}`),
		markers: []string{"oc_sk_"},
		bound:   tokenCh,
	},
	// GitHub tokens
	{
		kind:    "API_KEY",
		re:      regexp.MustCompile(`(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{22,})`),
		markers: []string{"ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_"},
		bound:   tokenCh,
	},
	// GitLab tokens
	{
		kind:    "API_KEY",
		re:      regexp.MustCompile(`gl(?:pat|dt|rt)-[A-Za-z0-9_-]{16,}`),
		markers: []string{"glpat-", "gldt-", "glrt-"},
		bound:   tokenCh,
	},
	// Google / Gemini API keys
	{
		kind:    "API_KEY",
		re:      regexp.MustCompile(`AIza[0-9A-Za-z_-]{35}`),
		markers: []string{"AIza"},
		bound:   tokenCh,
	},
	// AWS access key IDs
	{
		kind:    "API_KEY",
		re:      regexp.MustCompile(`(?:AKIA|ASIA)[0-9A-Z]{16}`),
		markers: []string{"AKIA", "ASIA"},
		bound:   alnumCh,
	},
	// Slack tokens
	{
		kind:    "API_KEY",
		re:      regexp.MustCompile(`xox[abprs]-[0-9A-Za-z-]{16,}`),
		markers: []string{"xox"},
		bound:   tokenCh,
	},
	// Stripe / HuggingFace / Groq / xAI / npm / PyPI / DigitalOcean / SendGrid / Cloudflare
	{
		kind:    "API_KEY",
		re:      regexp.MustCompile(`(?:(?:sk|rk)_live_[0-9A-Za-z]{20,}|hf_[A-Za-z0-9]{20,}|gsk_[A-Za-z0-9]{20,}|xai-[A-Za-z0-9_-]{20,}|npm_[A-Za-z0-9]{20,}|pypi-[A-Za-z0-9_-]{24,}|do[por]_v1_[a-f0-9]{32,}|SG\.[A-Za-z0-9_-]{16,}\.[A-Za-z0-9_-]{16,}|cf(?:ut|at|k|oat)_[A-Za-z0-9_-]{20,})`),
		markers: []string{"_live_", "hf_", "gsk_", "xai-", "npm_", "pypi-", "_v1_", "SG.", "cfut_", "cfat_", "cfk_", "cfoat_"},
		bound:   tokenCh,
	},
	// Telegram bot tokens
	{
		kind:    "TOKEN",
		re:      regexp.MustCompile(`\d{8,10}:AA[A-Za-z0-9_-]{33}`),
		markers: []string{":AA"},
		bound:   tokenCh,
	},
	// JWT tokens
	{
		kind:    "TOKEN",
		re:      regexp.MustCompile(`eyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`),
		markers: []string{"eyJ"},
		bound:   tokenCh,
	},
	// Crypto wallet private keys with explicit prefixes
	{
		kind:    "PRIVATE_KEY",
		re:      regexp.MustCompile(`(?:suiprivkey1[a-z0-9]{50,}|ed25519-priv-0x[a-fA-F0-9]{64}|nsec1[a-z0-9]{50,}|AGE-SECRET-KEY-1[A-Z0-9]{50,})`),
		markers: []string{"suiprivkey1", "ed25519-priv-0x", "nsec1", "AGE-SECRET-KEY-1"},
		bound:   tokenCh,
	},
	// Labeled 0x 64-hex private keys (never matches standalone tx hashes or sha256 sums)
	{
		kind:  "PRIVATE_KEY",
		re:    regexp.MustCompile(`(?i)(?:private[_-]?key|--private-key|私钥|私鑰)[\s"'=:#：]{1,6}(0x[a-fA-F0-9]{64})`),
		fold:  []string{"private", "私钥", "私鑰"},
		bound: alnumCh,
	},
	// Connection string passwords: scheme://user:<pwd>@host
	{
		kind:    "PASSWORD",
		re:      regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]{1,15}://[^/\s:@]{1,64}:([^/\s@]{4,128})@[^\s/]+`),
		markers: []string{"://"},
		ok:      secretValueOK,
	},
	// Config / .env secret assignments: KEY=value or "key": "value"
	{
		kind: "SECRET",
		re:   regexp.MustCompile(`(?i)` + secretLabel + `["']?[ \t]*(?:[:=：][ \t]*)["']?([^\s"',;}\])` + "`" + `]{6,256})`),
		fold: []string{"pass", "pwd", "secret", "api_key", "apikey", "token", "private_key", "credential", "密码", "密碼", "密钥", "密鑰"},
		ok:   secretValueOK,
	},

	// ================= Core Personal Data =================
	// Email addresses
	{
		kind:    "EMAIL",
		cat:     catPersonal,
		re:      regexp.MustCompile(`[A-Za-z0-9._%+-]{1,64}@[A-Za-z0-9.-]{1,253}\.[A-Za-z]{2,24}`),
		markers: []string{"@"},
		bound:   alnumCh + "._%+-",
		ok:      emailOK,
	},
	// Mainland China mobile numbers
	{
		kind:  "PHONE",
		cat:   catPersonal,
		re:    regexp.MustCompile(`1[3-9]\d{9}`),
		bound: digitCh,
		at:    cnPhoneAt,
	},
	// Mainland China 18-digit Resident ID
	{
		kind:  "ID_CARD",
		cat:   catPersonal,
		re:    regexp.MustCompile(`[1-8]\d{5}(?:19|20)\d{2}(?:0[1-9]|1[0-2])(?:0[1-9]|[12]\d|3[01])\d{3}[0-9Xx]`),
		bound: alnumCh,
		ok:    cnIDCardOK,
	},
	// Bank card numbers (Luhn + known IIN)
	{
		kind:  "BANK_CARD",
		cat:   catPersonal,
		re:    regexp.MustCompile(`(?:\d{4}[ -]){3}\d{3,4}(?:[ -]\d{1,3})?|\d{13,19}`),
		bound: digitCh,
		ok:    luhnOK,
	},

	// ================= Fine-Grained Personal Categories =================
	// US SSN
	{
		kind:    "SSN",
		cat:     "ssn",
		re:      regexp.MustCompile(`\d{3}-\d{2}-\d{4}`),
		markers: []string{"-"},
		bound:   alnumCh + "-",
		ok:      ssnOK,
	},
	{
		kind:  "SSN",
		cat:   "ssn",
		re:    regexp.MustCompile(`(?i)\b(?:ssn|social[ \t]+security(?:[ \t]+(?:number|no\.?|#))?)["']?[ \t]*(?:[:=#：][ \t]*)["']?(\d{9}|\d{3} \d{2} \d{4})`),
		fold:  []string{"ssn", "social"},
		bound: digitCh,
		ok:    ssnOK,
	},
	// Passport (labeled)
	{
		kind:     "PASSPORT",
		cat:      "passport",
		anyGroup: true,
		re:       regexp.MustCompile(`(?i)\bpassport(?:[ \t]*(?:no\.?|number|num|#))?["']?[ \t]*(?:[:=#：][ \t]*)["']?([A-Z0-9]{6,9})|(?:护照|護照|パスポート)(?:号|号码|號碼|番号)?[ \t]*(?:[:=：][ \t]*)?["']?([A-Z0-9]{6,9})`),
		fold:     []string{"passport", "护照", "護照", "パスポート"},
		bound:    alnumCh,
	},
	// IBAN
	{
		kind:  "IBAN",
		cat:   "iban",
		re:    regexp.MustCompile(`[A-Z]{2}\d{2}(?:[A-Z0-9]{11,30}|(?: [A-Z0-9]{4}){2,7}(?: [A-Z0-9]{1,3})?)`),
		bound: alnumCh,
		ok:    ibanOK,
	},
	// Birthday (labeled)
	{
		kind:  "BIRTHDAY",
		cat:   "birthday",
		re:    regexp.MustCompile(`(?i)(?:\b(?:birthday|birth[_ ]?date|dob)|生日|出生日期)["']?[ \t]*(?:[:=#：][ \t]*)["']?((?:19|20)\d{2}[-/.年](?:0?[1-9]|1[0-2])[-/.月](?:0?[1-9]|[12]\d|3[01])日?)`),
		fold:  []string{"birth", "dob", "生日", "出生日期"},
		bound: digitCh,
	},
	// MAC address
	{
		kind:    "MAC",
		cat:     "mac",
		re:      regexp.MustCompile(`(?:[0-9A-Fa-f]{2}[:-]){5}[0-9A-Fa-f]{2}`),
		markers: []string{":", "-"},
		bound:   alnumCh + ":-",
		ok:      macOK,
	},
	// Serial number (labeled)
	{
		kind:  "SERIAL",
		cat:   "serial",
		re:    regexp.MustCompile(`(?i)(?:\b(?:s/n|serial(?:[ \t]+(?:no\.?|number|num|#))?)|序列号|序號)["']?[ \t]*(?:[:=#：][ \t]*)["']?([A-Z0-9][A-Z0-9-]{6,24})`),
		fold:  []string{"s/n", "serial", "序列号", "序號"},
		bound: tokenCh,
	},
	// China Unified Social Credit Code
	{
		kind:  "USCC",
		cat:   "uscc",
		re:    regexp.MustCompile(`[159Y][0-9A-HJ-NPQRTUWXY]{17}`),
		bound: alnumCh,
		ok:    usccOK,
	},
	// Home directory username
	{
		kind:     "USERNAME",
		cat:      "home",
		anyGroup: true,
		re:       regexp.MustCompile(`(?:/(?:Users|home)/([^\s/\\:*?"'<>|,;()\[\]{}` + "`" + `$%]{2,48})(?:/|\b)|[A-Za-z]:\\Users\\([^\s/\\:*?"'<>|,;()\[\]{}` + "`" + `$%]{2,48})(?:\\|\b))`),
		markers:  []string{"/Users/", "/home/", `\Users\`},
		ok:       homeUserOK,
	},
	// user@host (SSH / shell prompts, avoiding email domains already handled)
	{
		kind:    "USERNAME",
		cat:     "userhost",
		re:      regexp.MustCompile(`(?i)(?:ssh[ \t]+(?:-[^\s]+[ \t]+)*)?([a-z_][a-z0-9_.-]{1,31})@([a-z0-9][a-z0-9-]{0,62}(?:\.[a-z0-9-]{1,63})*)`),
		markers: []string{"@"},
		bound:   alnumCh + "._-",
		groups:  []string{"USERNAME", "HOSTNAME"},
		groupOK: []func(string) bool{
			homeUserOK,
			func(h string) bool {
				// Avoid matching standard public email domains under userhost.
				return !strings.Contains(h, ".") || strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".internal") || strings.HasSuffix(h, ".lan")
			},
		},
	},
	// Public IPv4 address
	{
		kind:    "IP",
		cat:     "ip",
		re:      regexp.MustCompile(`(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)(?:\.(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)){3}`),
		markers: []string{"."},
		bound:   digitCh + ".",
		at:      publicIPAt,
	},
	// Cloud storage bucket names
	{
		kind:     "BUCKET",
		cat:      "bucket",
		anyGroup: true,
		re:       regexp.MustCompile(`(?:(?:s3|gs|oss|cos)://([a-z0-9][a-z0-9._-]{2,61}[a-z0-9])|([a-z0-9][a-z0-9-]{2,61}[a-z0-9])\.s3(?:\.[a-z0-9-]+)?\.amazonaws\.com)`),
		markers:  []string{"://", ".amazonaws.com"},
		ok:       bucketOK,
	},
}

func kindDefaultCat(kind string) string {
	switch kind {
	case "EMAIL", "PHONE", "ID_CARD", "BANK_CARD":
		return catPersonal
	case "SSN":
		return "ssn"
	case "PASSPORT":
		return "passport"
	case "IBAN":
		return "iban"
	case "BIRTHDAY":
		return "birthday"
	case "MAC":
		return "mac"
	case "SERIAL":
		return "serial"
	case "USCC":
		return "uscc"
	case "USERNAME":
		return "home"
	case "HOSTNAME":
		return "userhost"
	case "IP":
		return "ip"
	case "BUCKET":
		return "bucket"
	default:
		return ""
	}
}

var (
	customRuleCacheMu sync.RWMutex
	customRuleCache   = make(map[string]*regexp.Regexp)
)

func compileCustomPattern(pattern string) (*regexp.Regexp, error) {
	customRuleCacheMu.RLock()
	re, ok := customRuleCache[pattern]
	customRuleCacheMu.RUnlock()
	if ok {
		return re, nil
	}
	compiled, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	customRuleCacheMu.Lock()
	if len(customRuleCache) > 256 {
		customRuleCache = make(map[string]*regexp.Regexp)
	}
	customRuleCache[pattern] = compiled
	customRuleCacheMu.Unlock()
	return compiled, nil
}

// ValidateCustomRule checks that a user-defined rule has a valid RE2 pattern.
func ValidateCustomRule(r CustomRule) error {
	if strings.TrimSpace(r.Pattern) == "" {
		return ErrRedactionFailed
	}
	if len(r.Pattern) > 512 {
		return ErrRedactionFailed
	}
	_, err := regexp.Compile(r.Pattern)
	return err
}

// MaskText scans a plain text string and applies redaction according to opts.
// It returns the masked string, all hits (including warn/block hits), and a
// *BlockedError if any hit has ActionBlock.
func MaskText(vault *Vault, s string, opts Options) (string, []Hit, error) {
	return maskString(vault, "", s, opts)
}

func maskString(vault *Vault, key, s string, opts Options) (string, []Hit, error) {
	if s == "" || !opts.Active() {
		return s, nil, nil
	}
	spans := collectSpans(vault, key, s, opts)
	if len(spans) == 0 {
		return s, nil, nil
	}
	return applySpans(vault, s, spans, opts)
}

func collectSpans(vault *Vault, key, s string, opts Options) []span {
	var spans []span
	var lowerOnce string
	lower := func() string {
		if lowerOnce == "" {
			lowerOnce = strings.ToLower(s)
		}
		return lowerOnce
	}

	// 1. Built-in rules
	for i := range builtinRules {
		r := &builtinRules[i]
		if !opts.covers(r.cat) {
			continue
		}
		if len(r.markers) > 0 && !containsAny(s, r.markers) {
			continue
		}
		if len(r.fold) > 0 && !containsAny(lower(), r.fold) {
			continue
		}
		spans = appendRuleSpans(spans, s, r)
	}
	if opts.Secrets && key != "" && secretField.MatchString(key) && secretValueOK(s) {
		spans = append(spans, span{end: len(s), kind: "SECRET"})
	}

	// 2. Custom regex rules (active whenever Rules are provided)
	for _, cr := range opts.Rules {
		if strings.TrimSpace(cr.Pattern) == "" {
			continue
		}
		re, err := compileCustomPattern(cr.Pattern)
		if err != nil {
			continue
		}
		kind := NormalizeKind(cr.Kind)
		r := &rule{kind: kind, re: re}
		spans = appendRuleSpans(spans, s, r)
	}

	// 3. Custom words
	if len(opts.Words) > 0 {
		spans = appendWordSpans(spans, s, opts)
	}

	// 4. Previously masked values in this request.
	if !opts.DryRun && vault != nil {
		if known := vault.knownMatches(s, opts); len(known) > 0 {
			spans = append(spans, known...)
		}
	}

	if len(spans) == 0 {
		return nil
	}

	// Ignore even partial matches inside existing placeholders. Keep matching
	// the surrounding text when a broad rule spans one or more placeholders.
	var protected []span
	for i := 0; i < len(s); {
		a, b := nextPlaceholder(s, i)
		if a < 0 {
			break
		}
		protected = append(protected, span{start: a, end: b})
		i = b
	}
	allowSet := buildAllowSet(opts.Allow)
	filtered := make([]span, 0, len(spans))
	for _, sp := range spans {
		if sp.start < 0 || sp.end <= sp.start || sp.end > len(s) {
			continue
		}
		val := s[sp.start:sp.end]
		if len(allowSet) > 0 && allowSet[strings.ToLower(val)] {
			continue
		}
		i := sort.Search(len(protected), func(i int) bool { return protected[i].end > sp.start })
		for ; i < len(protected) && protected[i].start < sp.end; i++ {
			if sp.start < protected[i].start {
				left := sp
				left.end = protected[i].start
				filtered = append(filtered, left)
			}
			sp.start = protected[i].end
		}
		if sp.start < sp.end {
			filtered = append(filtered, sp)
		}
	}
	if len(filtered) == 0 {
		return nil
	}

	// Merge overlapping sensitive ranges so neither end is exposed. A warning
	// never hides a mask or block, or extends the range being masked.
	sort.SliceStable(filtered, func(i, j int) bool {
		if filtered[i].start != filtered[j].start {
			return filtered[i].start < filtered[j].start
		}
		return filtered[i].end > filtered[j].end
	})
	merged := filtered[:0]
	for _, sp := range filtered {
		if len(merged) == 0 || sp.start >= merged[len(merged)-1].end {
			merged = append(merged, sp)
			continue
		}
		prev := &merged[len(merged)-1]
		if opts.actionFor(sp.kind) == ActionWarn {
			continue
		}
		if opts.actionFor(prev.kind) == ActionWarn {
			*prev = sp
			continue
		}
		if opts.actionFor(sp.kind) == ActionBlock && opts.actionFor(prev.kind) != ActionBlock {
			prev.kind, prev.cat = sp.kind, sp.cat
		}
		prev.end = max(prev.end, sp.end)
	}
	return merged
}

func appendRuleSpans(dst []span, s string, r *rule) []span {
	matches := r.re.FindAllStringSubmatchIndex(s, -1)
	for _, m := range matches {
		if len(r.groups) > 0 {
			for gi, gKind := range r.groups {
				idx := (gi + 1) * 2
				if idx+1 >= len(m) || m[idx] < 0 {
					continue
				}
				a, b := m[idx], m[idx+1]
				if r.bound != "" && !boundOK(s, a, b, r.bound) {
					continue
				}
				if gi < len(r.groupOK) && r.groupOK[gi] != nil && !r.groupOK[gi](s[a:b]) {
					continue
				}
				dst = append(dst, span{start: a, end: b, kind: gKind, cat: r.cat})
			}
			continue
		}

		a, b := m[0], m[1]
		if r.anyGroup {
			found := false
			for gi := 2; gi+1 < len(m); gi += 2 {
				if m[gi] >= 0 {
					a, b = m[gi], m[gi+1]
					found = true
					break
				}
			}
			if !found {
				continue
			}
		} else if len(m) >= 4 && m[2] >= 0 {
			a, b = m[2], m[3]
		}

		if r.bound != "" && !boundOK(s, a, b, r.bound) {
			continue
		}
		if r.ok != nil && !r.ok(s[a:b]) {
			continue
		}
		if r.at != nil && !r.at(s, a, b) {
			continue
		}
		dst = append(dst, span{start: a, end: b, kind: r.kind, cat: r.cat})
	}
	return dst
}

func appendWordSpans(dst []span, s string, opts Options) []span {
	for _, w := range opts.Words {
		w = strings.TrimSpace(w)
		if w == "" {
			continue
		}
		if opts.WordsAnyCase {
			// RE2 returns offsets into the original UTF-8 string even when a
			// case-insensitive match has a different byte length (e.g. K/K).
			re, err := compileCustomPattern("(?i)" + regexp.QuoteMeta(w))
			if err != nil {
				continue
			}
			for _, m := range re.FindAllStringIndex(s, -1) {
				if !opts.WordsWhole || wholeWordOK(s, m[0], m[1]) {
					dst = append(dst, span{start: m[0], end: m[1], kind: "TERM"})
				}
			}
			continue
		}
		for pos := 0; pos <= len(s)-len(w); {
			rel := strings.Index(s[pos:], w)
			if rel < 0 {
				break
			}
			a := pos + rel
			b := a + len(w)
			if !opts.WordsWhole || wholeWordOK(s, a, b) {
				dst = append(dst, span{start: a, end: b, kind: "TERM"})
			}
			pos = b
		}
	}
	return dst
}

func wholeWordOK(s string, a, b int) bool {
	if a > 0 {
		prev, _ := utf8.DecodeLastRuneInString(s[:a])
		first, _ := utf8.DecodeRuneInString(s[a:b])
		if isWordChar(prev) && isWordChar(first) {
			return false
		}
	}
	if b < len(s) {
		last, _ := utf8.DecodeLastRuneInString(s[a:b])
		next, _ := utf8.DecodeRuneInString(s[b:])
		if isWordChar(last) && isWordChar(next) {
			return false
		}
	}
	return true
}

func boundOK(s string, a, b int, disallowed string) bool {
	if a > 0 && strings.IndexByte(disallowed, s[a-1]) >= 0 {
		return false
	}
	if b < len(s) && strings.IndexByte(disallowed, s[b]) >= 0 {
		return false
	}
	return true
}

func containsAny(s string, needles []string) bool {
	for _, n := range needles {
		if strings.Contains(s, n) {
			return true
		}
	}
	return false
}

func buildAllowSet(allow []string) map[string]bool {
	if len(allow) == 0 {
		return nil
	}
	m := make(map[string]bool, len(allow))
	for _, v := range allow {
		v = strings.TrimSpace(v)
		if v != "" {
			m[strings.ToLower(v)] = true
		}
	}
	return m
}

func applySpans(vault *Vault, s string, spans []span, opts Options) (string, []Hit, error) {
	var b strings.Builder
	b.Grow(len(s) + len(spans)*16)

	var hits []Hit
	var blockHit *Hit
	last := 0
	changed := false

	for _, sp := range spans {
		val := s[sp.start:sp.end]
		action := opts.actionFor(sp.kind)
		runeLen := utf8.RuneCountInString(val)

		b.WriteString(s[last:sp.start])
		switch action {
		case ActionWarn:
			b.WriteString(val)
			hits = append(hits, Hit{
				Kind:   sp.kind,
				Action: ActionWarn,
				Len:    runeLen,
				Count:  1,
			})
		case ActionBlock:
			p := vault.Placeholder(sp.kind, sp.cat, val, true)
			b.WriteString(p)
			changed = true
			h := Hit{
				Kind:        sp.kind,
				Action:      ActionBlock,
				Placeholder: p,
				Len:         runeLen,
				Count:       1,
			}
			hits = append(hits, h)
			if blockHit == nil {
				cp := h
				blockHit = &cp
			}
		default:
			p := vault.Placeholder(sp.kind, sp.cat, val, opts.DryRun)
			b.WriteString(p)
			changed = true
			hits = append(hits, Hit{
				Kind:        sp.kind,
				Action:      ActionMask,
				Placeholder: p,
				Len:         runeLen,
				Count:       1,
			})
		}
		last = sp.end
	}
	b.WriteString(s[last:])

	out := s
	if changed {
		out = b.String()
	}
	if blockHit != nil {
		return out, hits, &BlockedError{Hit: *blockHit}
	}
	return out, hits, nil
}

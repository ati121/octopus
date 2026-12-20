package redact

import (
	"math/big"
	"net/netip"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/publicsuffix"
)

func luhnOK(s string) bool {
	digits := stripNonDigits(s)
	if len(digits) < 13 || len(digits) > 19 {
		return false
	}
	// Reject repeated identical digits (e.g. 0000000000000000).
	allSame := true
	for i := 1; i < len(digits); i++ {
		if digits[i] != digits[0] {
			allSame = false
			break
		}
	}
	if allSame {
		return false
	}
	// Require known major bank card IIN prefix (Visa 4, MC 51-55/2221-2720, Amex 34/37,
	// UnionPay 62, Discover 6011/65, JCB 35).
	if !knownCardIIN(digits) {
		return false
	}
	sum := 0
	double := false
	for i := len(digits) - 1; i >= 0; i-- {
		d := int(digits[i] - '0')
		if double {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
		double = !double
	}
	return sum%10 == 0
}

func knownCardIIN(d string) bool {
	if len(d) < 4 {
		return false
	}
	switch {
	case d[0] == '4':
		return len(d) == 13 || len(d) == 16 || len(d) == 19
	case strings.HasPrefix(d, "62"):
		return len(d) >= 16 && len(d) <= 19
	case strings.HasPrefix(d, "34") || strings.HasPrefix(d, "37"):
		return len(d) == 15
	case strings.HasPrefix(d, "35"):
		return len(d) == 16
	case strings.HasPrefix(d, "6011") || strings.HasPrefix(d, "65"):
		return len(d) == 16
	}
	p2, _ := strconv.Atoi(d[:2])
	if p2 >= 51 && p2 <= 55 {
		return len(d) == 16
	}
	p4, _ := strconv.Atoi(d[:4])
	if p4 >= 2221 && p4 <= 2720 {
		return len(d) == 16
	}
	return false
}

func stripNonDigits(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

// cnIDCardOK validates an 18-digit Mainland China Resident ID number (GB 11643).
func cnIDCardOK(s string) bool {
	if len(s) != 18 {
		return false
	}
	prov, err := strconv.Atoi(s[:2])
	if err != nil || prov < 11 || prov > 82 {
		return false
	}
	year, err1 := strconv.Atoi(s[6:10])
	month, err2 := strconv.Atoi(s[10:12])
	day, err3 := strconv.Atoi(s[12:14])
	if err1 != nil || err2 != nil || err3 != nil {
		return false
	}
	if year < 1900 || year > 2099 || month < 1 || month > 12 || day < 1 || day > 31 {
		return false
	}
	weights := [17]int{7, 9, 10, 5, 8, 4, 2, 1, 6, 3, 7, 9, 10, 5, 8, 4, 2}
	checkChars := "10X98765432"
	sum := 0
	for i := 0; i < 17; i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
		sum += int(s[i]-'0') * weights[i]
	}
	last := s[17]
	if last == 'x' {
		last = 'X'
	}
	return last == checkChars[sum%11]
}

// usccOK validates an 18-character China Unified Social Credit Code (GB 32100).
func usccOK(s string) bool {
	if len(s) != 18 {
		return false
	}
	const charset = "0123456789ABCDEFGHJKLMNPQRTUWXY"
	weights := [17]int{1, 3, 9, 27, 19, 26, 16, 17, 20, 29, 25, 13, 8, 24, 10, 30, 28}
	// First char is registration department (1,5,9,Y), second is org category.
	if strings.IndexByte("159Y", s[0]) < 0 {
		return false
	}
	sum := 0
	for i := 0; i < 17; i++ {
		idx := strings.IndexByte(charset, s[i])
		if idx < 0 {
			return false
		}
		sum += idx * weights[i]
	}
	c18 := (31 - (sum % 31)) % 31
	return s[17] == charset[c18]
}

func ssnOK(s string) bool {
	d := stripNonDigits(s)
	if len(d) != 9 {
		return false
	}
	area, _ := strconv.Atoi(d[:3])
	group, _ := strconv.Atoi(d[3:5])
	serial, _ := strconv.Atoi(d[5:9])
	if area == 0 || area == 666 || area >= 900 || group == 0 || serial == 0 {
		return false
	}
	return true
}

func ibanOK(s string) bool {
	clean := strings.ReplaceAll(strings.ToUpper(s), " ", "")
	if len(clean) < 15 || len(clean) > 34 {
		return false
	}
	rearranged := clean[4:] + clean[:4]
	var num strings.Builder
	num.Grow(len(rearranged) * 2)
	for i := 0; i < len(rearranged); i++ {
		c := rearranged[i]
		switch {
		case c >= '0' && c <= '9':
			num.WriteByte(c)
		case c >= 'A' && c <= 'Z':
			num.WriteString(strconv.Itoa(int(c-'A') + 10))
		default:
			return false
		}
	}
	n, ok := new(big.Int).SetString(num.String(), 10)
	if !ok {
		return false
	}
	rem := new(big.Int).Mod(n, big.NewInt(97))
	return rem.Int64() == 1
}

var exampleEmailDomains = map[string]bool{
	"example.com":     true,
	"example.org":     true,
	"example.net":     true,
	"localhost":       true,
	"domain.com":      true,
	"yourdomain.com":  true,
	"yourcompany.com": true,
	"company.com":     true,
	"test.com":        true,
}

func emailOK(s string) bool {
	at := strings.LastIndexByte(s, '@')
	if at <= 0 || at >= len(s)-3 {
		return false
	}
	local := strings.ToLower(s[:at])
	domain := strings.ToLower(s[at+1:])
	if exampleEmailDomains[domain] {
		return false
	}
	for _, suffix := range []string{".example", ".test", ".invalid", ".localhost", ".local"} {
		if strings.HasSuffix(domain, suffix) {
			return false
		}
	}
	if strings.HasPrefix(local, "noreply") || strings.HasPrefix(local, "no-reply") {
		return false
	}
	// Reject file-like endings (e.g. foo@2x.png) using the Public Suffix List.
	suffix, icann := publicsuffix.PublicSuffix(domain)
	if !icann || suffix == "" || suffix == domain {
		return false
	}
	return true
}

func cnPhoneAt(s string, a, b int) bool {
	// Skip URL path segments like /users/15012345678
	if a > 0 && s[a-1] == '/' {
		return false
	}
	// Skip currency or counts like $15012345678 or 15012345678 bytes / ms
	if a > 0 {
		if prevRune, _ := utf8.DecodeLastRuneInString(s[:a]); prevRune == '$' || prevRune == '¥' || prevRune == '€' {
			return false
		}
	}
	after := strings.ToLower(strings.TrimLeft(s[b:min(len(s), b+16)], " \t"))
	for _, unit := range []string{"bytes", "byte", "kb", "mb", "gb", "ms", "ns", "us", "px"} {
		if strings.HasPrefix(after, unit) {
			return false
		}
	}
	// Skip order/trace/request IDs immediately before the number.
	beforeStart := max(0, a-32)
	before := strings.ToLower(s[beforeStart:a])
	for _, label := range []string{"order_id", "orderid", "订单号", "trace_id", "traceid", "req_id", "request_id", "timestamp", "epoch", "nonce"} {
		if strings.Contains(before, label) {
			return false
		}
	}
	return true
}

func publicIPOK(s string) bool {
	addr, err := netip.ParseAddr(s)
	if err != nil {
		return false
	}
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
		return false
	}
	// Skip RFC 5737 / RFC 6598 documentation & CGNAT ranges.
	for _, cidr := range []string{
		"100.64.0.0/10",
		"192.0.2.0/24",
		"198.51.100.0/24",
		"203.0.113.0/24",
		"2001:db8::/32",
	} {
		if p, err := netip.ParsePrefix(cidr); err == nil && p.Contains(addr) {
			return false
		}
	}
	return true
}

func publicIPAt(s string, a, b int) bool {
	if !publicIPOK(s[a:b]) {
		return false
	}
	// Avoid version numbers like "version 1.2.3.4" or "Chrome/120.0.0.1"
	before := strings.ToLower(s[max(0, a-24):a])
	for _, marker := range []string{"version", "ver ", "v=", "chrome/", "safari/", "firefox/", "edge/", "android/"} {
		if strings.Contains(before, marker) {
			return false
		}
	}
	if a > 0 && (s[a-1] == 'v' || s[a-1] == 'V') {
		return false
	}
	return true
}

func macOK(s string) bool {
	lower := strings.ToLower(s)
	return lower != "00:00:00:00:00:00" && lower != "ff:ff:ff:ff:ff:ff" &&
		lower != "00-00-00-00-00-00" && lower != "ff-ff-ff-ff-ff-ff"
}

func bucketOK(s string) bool {
	lower := strings.ToLower(s)
	if len(lower) < 4 {
		return false
	}
	for _, example := range []string{"my-bucket", "example-bucket", "test-bucket", "your-bucket", "sample-bucket", "bucket-name"} {
		if lower == example {
			return false
		}
	}
	return true
}

func homeUserOK(s string) bool {
	lower := strings.ToLower(s)
	switch lower {
	case "root", "admin", "administrator", "user", "default", "public", "shared", "runner", "ubuntu", "ec2-user", "vscode", "node", "app", "guest":
		return false
	}
	return len(s) >= 2 && !strings.HasPrefix(s, "$") && !strings.HasPrefix(s, "%")
}

// secretValueOK filters out obvious non-secret placeholders from generic
// assignment rules like PASSWORD=... or API_KEY=...
func secretValueOK(v string) bool {
	if len(v) < 6 {
		return false
	}
	if HasPlaceholder(v) || strings.HasPrefix(v, "{{") {
		return false
	}
	// Environment variable references or template placeholders.
	if strings.HasPrefix(v, "$") || strings.HasPrefix(v, "%") ||
		(strings.HasPrefix(v, "<") && strings.HasSuffix(v, ">")) ||
		(strings.HasPrefix(v, "{") && strings.HasSuffix(v, "}")) {
		return false
	}
	lower := strings.ToLower(v)
	switch lower {
	case "true", "false", "null", "none", "nil", "empty", "undefined",
		"secret", "password", "passwd", "token", "apikey", "api_key", "api-key",
		"changeme", "replace_me", "your_api_key", "your-api-key", "your_token",
		"your_password", "example", "placeholder", "redacted", "dummy", "xxxxxx", "********":
		return false
	}
	for _, prefix := range []string{"your_", "your-", "example_", "example-", "test_", "dummy_", "fake_"} {
		if strings.HasPrefix(lower, prefix) {
			return false
		}
	}
	// Must contain at least one letter or digit and not be all identical chars.
	hasAlnum := false
	allSame := true
	first := v[0]
	for i := 0; i < len(v); i++ {
		if v[i] != first {
			allSame = false
		}
		if (v[i] >= 'a' && v[i] <= 'z') || (v[i] >= 'A' && v[i] <= 'Z') || (v[i] >= '0' && v[i] <= '9') {
			hasAlnum = true
		}
	}
	return hasAlnum && !allSame
}

func isWordChar(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
}

// Package redact removes known secret values from arbitrary error text.
//
// Error text can carry the secret in several escape compositions: raw,
// conninfo single-quote-escaped (\'), backslash-doubled (\\), JSON-encoded
// (\\ before a quote, or \u003c/\u003e/\u0026), XML-escaped (&amp;/&lt;/...),
// and URL-encoded (both upper and lower hex). Every character of each secret
// matches with any number of preceding backslashes in a single regex pass,
// longer secrets are processed first to prevent partial truncation leaks, and
// regex compile failures fall back to literal replacement (never fail-open).
package redact

import (
	"encoding/json"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

const marker = "[REDACTED]"

var xmlReplacer = strings.NewReplacer(
	"&", "&amp;",
	"<", "&lt;",
	">", "&gt;",
	`"`, "&quot;",
	"'", "&#39;",
)

// Secrets redacts every occurrence of the given secret values (and their
// common URL/JSON/XML/backslash-escaped representations) from s.
func Secrets(secrets []string, s string) string {
	if s == "" || len(secrets) == 0 {
		return s
	}
	// Expand variants, deduplicate, and sort longest-first so a shorter
	// secret that is a substring of a longer secret never splits the longer
	// secret and leaks its remainder.
	seen := make(map[string]struct{}, len(secrets)*4)
	ordered := make([]string, 0, len(secrets)*4)
	add := func(v string) {
		if v == "" {
			return
		}
		if _, ok := seen[v]; ok {
			return
		}
		seen[v] = struct{}{}
		ordered = append(ordered, v)
	}
	for _, sec := range secrets {
		if sec == "" {
			continue
		}
		add(sec)
		// URL-encoded forms: QueryEscape, %20-QueryEscape, PathEscape,
		// url.UserPassword form, and lowercase hex variants.
		qe := url.QueryEscape(sec)
		for _, enc := range []string{
			qe,
			strings.ReplaceAll(qe, "+", "%20"),
			url.PathEscape(sec),
			userPasswordEncoded(sec),
		} {
			add(enc)
			add(lowerPercentHex(enc))
		}
		// JSON string encoding (handles \u003c, \u003e, \u0026, \", \\).
		if jb, err := json.Marshal(sec); err == nil && len(jb) >= 2 {
			add(string(jb[1 : len(jb)-1]))
		}
		// XML entity encoding (common in S3 error bodies).
		add(xmlReplacer.Replace(sec))
	}
	sort.Slice(ordered, func(i, j int) bool {
		if len(ordered[i]) != len(ordered[j]) {
			return len(ordered[i]) > len(ordered[j])
		}
		return ordered[i] < ordered[j]
	})

	for _, sec := range ordered {
		var pattern strings.Builder
		for _, r := range sec {
			pattern.WriteString(`\\*`) // any escaping before/between chars
			pattern.WriteString(regexp.QuoteMeta(string(r)))
		}
		re, err := regexp.Compile(pattern.String())
		if err != nil {
			// Never fail-open on huge secrets exceeding RE2 limits.
			s = strings.ReplaceAll(s, sec, marker)
			continue
		}
		s = re.ReplaceAllLiteralString(s, marker)
	}
	return s
}

// TruncateRunes truncates s to at most maxRunes Unicode code points without
// splitting multi-byte UTF-8 sequences, appending "…" when truncated.
func TruncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	n := 0
	for i := range s {
		if n == maxRunes {
			return s[:i] + "…"
		}
		n++
	}
	return s
}

func userPasswordEncoded(sec string) string {
	u := url.URL{Scheme: "postgres", User: url.UserPassword("u", sec), Host: "h"}
	full := u.String()
	const prefix = "postgres://u:"
	if !strings.HasPrefix(full, prefix) {
		return ""
	}
	rest := full[len(prefix):]
	idx := strings.LastIndex(rest, "@h")
	if idx < 0 {
		return ""
	}
	return rest[:idx]
}

func lowerPercentHex(s string) string {
	if !strings.ContainsRune(s, '%') {
		return s
	}
	b := []byte(s)
	for i := 0; i+2 < len(b); i++ {
		if b[i] == '%' && isUpperHex(b[i+1]) || (b[i] == '%' && isUpperHex(b[i+2])) {
			if isUpperHex(b[i+1]) {
				b[i+1] += 'a' - 'A'
			}
			if isUpperHex(b[i+2]) {
				b[i+2] += 'a' - 'A'
			}
		}
	}
	return string(b)
}

func isUpperHex(c byte) bool {
	return c >= 'A' && c <= 'F'
}

package redact

import (
	"strings"
	"testing"
	"time"
)

// TestSecretsMatrix mirrors the review's 5 secrets x 7 representations
// matrix (round-10 review: 31/35 -> the 4 failures were composed escapes
// with 3+ consecutive backslashes after JSON encoding).
func TestSecretsMatrix(t *testing.T) {
	secretsList := []string{
		`plain-secret`,
		`with'quote`,
		`with\backslash`,
		`both\'mixed`,
		`triple\\\stack`,
	}
	reprs := map[string]func(string) string{
		"raw":            func(s string) string { return s },
		"quoteEscaped":   func(s string) string { return strings.ReplaceAll(s, "'", `\'`) },
		"backslashDbl":   func(s string) string { return strings.ReplaceAll(s, `\`, `\\`) },
		"combined":       func(s string) string { return strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), "'", `\'`) },
		"json":           func(s string) string { return strings.ReplaceAll(s, `\`, `\\`) },
		"jsonOfQuoteEsc": func(s string) string { return strings.ReplaceAll(strings.ReplaceAll(s, "'", `\'`), `\`, `\\`) },
		"tripleBackslash": func(s string) string {
			return strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\\\`), "'", `\\'`)
		},
	}
	for _, sec := range secretsList {
		for name, fn := range reprs {
			form := fn(sec)
			got := Secrets([]string{sec}, "before "+form+" after")
			if strings.Contains(got, sec) || strings.Contains(got, form) {
				t.Errorf("%s / %s: secret survived: %q", sec, name, got)
			}
		}
	}
}

// TestMarkerTerminates (round-8 review R8-P1-01): marker-identical or
// marker-substring secrets must not loop.
func TestMarkerTerminates(t *testing.T) {
	done := make(chan string, 1)
	go func() {
		done <- Secrets([]string{"[REDACTED]"}, "value [REDACTED] value")
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("loop with marker-identical secret")
	}
	done2 := make(chan string, 1)
	go func() {
		done2 <- Secrets([]string{"REDACTED"}, "value REDACTED value")
	}()
	select {
	case <-done2:
	case <-time.After(5 * time.Second):
		t.Fatal("loop with marker-substring secret")
	}
}

func TestSecretsLongestFirstAndEncodings(t *testing.T) {
	// Shorter substring listed first must not split the longer secret and leak its suffix.
	got := Secrets([]string{"short", "short-and-very-secret"}, "err: short-and-very-secret")
	if strings.Contains(got, "and-very-secret") {
		t.Fatalf("longer secret suffix leaked: %q", got)
	}
	// URL userinfo encoding (with sub-delims like '!' preserved), lowercase hex,
	// JSON unicode escapes, and XML entities.
	sec := "p!@s<s&w"
	uForm := userPasswordEncoded(sec)
	for name, sample := range map[string]string{
		"userpass-upper": "url=postgres://u:" + uForm + "@h/db",
		"userpass-lower": "url=postgres://u:" + lowerPercentHex(uForm) + "@h/db",
		"query-upper":    "url=p%21%40s%3Cs%26w",
		"query-lower":    "url=p%21%40s%3cs%26w",
		"json-escaped":   `{"pw":"p!@s\u003cs\u0026w"}`,
		"xml-escaped":    `<Msg>p!@s&lt;s&amp;w</Msg>`,
	} {
		out := Secrets([]string{sec}, sample)
		if strings.Contains(out, "p!") || strings.Contains(out, "%40") || strings.Contains(out, `\u003c`) || strings.Contains(out, `&lt;`) {
			t.Errorf("%s: secret variant survived: %q", name, out)
		}
	}
}

func TestTruncateRunes(t *testing.T) {
	s := "数据库连接失败：密码错误"
	got := TruncateRunes(s, 5)
	if got != "数据库连接…" {
		t.Fatalf("TruncateRunes = %q, want 数据库连接…", got)
	}
	if TruncateRunes("abc", 3) != "abc" {
		t.Fatalf("unexpected truncation on exact fit")
	}
}

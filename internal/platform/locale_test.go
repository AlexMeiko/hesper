package platform

import (
	"runtime"
	"strings"
	"testing"
	"unicode/utf16"
)

func TestNormalizeLocaleTag(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "zh_CN utf8", in: "zh_CN.UTF-8", want: "zh-CN"},
		{name: "zh_TW utf8", in: "zh_TW.utf8", want: "zh-TW"},
		{name: "zh_Hans_CN", in: "zh_Hans_CN.UTF-8", want: "zh-Hans-CN"},
		{name: "en_US utf8", in: "en_US.UTF-8", want: "en-US"},
		{name: "en_GB modifier", in: "en_GB.UTF-8@euro", want: "en-GB"},
		{name: "fr_FR iso", in: "fr_FR.ISO-8859-1", want: "fr-FR"},
		{name: "ja_JP", in: "ja_JP.UTF-8", want: "ja-JP"},
		{name: "bcp47 passthrough", in: "zh-CN", want: "zh-CN"},
		{name: "ignore C", in: "C", want: ""},
		{name: "ignore C.UTF-8", in: "C.UTF-8", want: ""},
		{name: "ignore POSIX", in: "POSIX", want: ""},
		{name: "ignore empty", in: "   ", want: ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := normalizeLocaleTag(tc.in); got != tc.want {
				t.Fatalf("normalizeLocaleTag(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestDetectLocaleFromEnvPriority(t *testing.T) {
	makeEnv := func(kv map[string]string) func(string) string {
		return func(k string) string { return kv[k] }
	}

	t.Run("LC_ALL wins over LC_MESSAGES LANG LANGUAGE", func(t *testing.T) {
		got := detectLocaleFromEnv(makeEnv(map[string]string{
			"LC_ALL":      "zh_CN.UTF-8",
			"LC_MESSAGES": "en_US.UTF-8",
			"LANG":        "fr_FR.UTF-8",
			"LANGUAGE":    "ja_JP:en_US",
		}))
		if got != "zh-CN" {
			t.Fatalf("got %q, want %q", got, "zh-CN")
		}
	})

	t.Run("LC_ALL C.UTF-8 falls through to LC_MESSAGES", func(t *testing.T) {
		got := detectLocaleFromEnv(makeEnv(map[string]string{
			"LC_ALL":      "C.UTF-8",
			"LC_MESSAGES": "en_GB.UTF-8",
			"LANG":        "zh_CN.UTF-8",
		}))
		if got != "en-GB" {
			t.Fatalf("got %q, want %q", got, "en-GB")
		}
	})

	t.Run("LANG used when LC_ALL and LC_MESSAGES empty or POSIX", func(t *testing.T) {
		got := detectLocaleFromEnv(makeEnv(map[string]string{
			"LC_ALL":      "POSIX",
			"LC_MESSAGES": "",
			"LANG":        "zh_TW.UTF-8",
		}))
		if got != "zh-TW" {
			t.Fatalf("got %q, want %q", got, "zh-TW")
		}
	})

	t.Run("LANGUAGE colon list skips C and selects first valid tag", func(t *testing.T) {
		got := detectLocaleFromEnv(makeEnv(map[string]string{
			"LANG":     "C",
			"LANGUAGE": "C:POSIX:zh_CN:en_US",
		}))
		if got != "zh-CN" {
			t.Fatalf("got %q, want %q", got, "zh-CN")
		}
	})

	t.Run("all C or empty returns empty string", func(t *testing.T) {
		got := detectLocaleFromEnv(makeEnv(map[string]string{
			"LC_ALL":   "C.UTF-8",
			"LANG":     "POSIX",
			"LANGUAGE": "C:POSIX",
		}))
		if got != "" {
			t.Fatalf("got %q, want empty", got)
		}
	})
}

func encodeMultiSZ(items ...string) []uint16 {
	var out []uint16
	for _, item := range items {
		out = append(out, utf16.Encode([]rune(item))...)
		out = append(out, 0)
	}
	out = append(out, 0)
	return out
}

func TestParseFirstPreferredUILanguage(t *testing.T) {
	tests := []struct {
		name string
		buf  []uint16
		want string
	}{
		{
			name: "single language",
			buf:  encodeMultiSZ("zh-CN"),
			want: "zh-CN",
		},
		{
			name: "multiple preferred UI languages returns first",
			buf:  encodeMultiSZ("zh-Hans-CN", "en-US"),
			want: "zh-Hans-CN",
		},
		{
			name: "skips non-linguistic C entry to next UI language",
			buf:  encodeMultiSZ("C", "en-GB", "zh-CN"),
			want: "en-GB",
		},
		{
			name: "normalizes underscore and encoding suffix",
			buf:  encodeMultiSZ("en_US.UTF-8", "zh-CN"),
			want: "en-US",
		},
		{
			name: "double-nul empty buffer",
			buf:  []uint16{0, 0},
			want: "",
		},
		{
			name: "empty slice",
			buf:  nil,
			want: "",
		},
		{
			name: "without trailing nul still parses cleanly",
			buf:  utf16.Encode([]rune("fr-FR")),
			want: "fr-FR",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseFirstPreferredUILanguage(tc.buf); got != tc.want {
				t.Fatalf("parseFirstPreferredUILanguage() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDetectSystemLocaleRuntime(t *testing.T) {
	got := DetectSystemLocale()
	if strings.Contains(got, "_") || strings.Contains(got, ".") {
		t.Fatalf("DetectSystemLocale() returned unnormalized tag %q", got)
	}
	if strings.EqualFold(got, "c") || strings.EqualFold(got, "posix") {
		t.Fatalf("DetectSystemLocale() returned non-linguistic locale %q", got)
	}
	if runtime.GOOS == "windows" && got == "" {
		t.Fatalf("expected non-empty Windows user default locale from GetUserDefaultLocaleName")
	}
}

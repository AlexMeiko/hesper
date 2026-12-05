package platform

import (
	"strings"
	"unicode/utf16"
)

func detectLocaleFromEnv(getenv func(string) string) string {
	for _, key := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
		if loc := normalizeLocaleTag(getenv(key)); loc != "" {
			return loc
		}
	}
	if language := strings.TrimSpace(getenv("LANGUAGE")); language != "" {
		for _, entry := range strings.Split(language, ":") {
			if loc := normalizeLocaleTag(entry); loc != "" {
				return loc
			}
		}
	}
	return ""
}

// parseFirstPreferredUILanguage parses a Windows multi-sz UTF-16 buffer (PZZWSTR)
// returned by GetUserPreferredUILanguages and returns the first valid normalized locale tag.
func parseFirstPreferredUILanguage(buf []uint16) string {
	start := 0
	for start < len(buf) {
		end := start
		for end < len(buf) && buf[end] != 0 {
			end++
		}
		if end == start {
			break
		}
		if loc := normalizeLocaleTag(string(utf16.Decode(buf[start:end]))); loc != "" {
			return loc
		}
		start = end + 1
	}
	return ""
}

func normalizeLocaleTag(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if idx := strings.IndexAny(s, ".@"); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "_", "-")
	rawParts := strings.Split(s, "-")
	parts := make([]string, 0, len(rawParts))
	for _, p := range rawParts {
		p = strings.TrimSpace(p)
		if p != "" {
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	primary := strings.ToLower(parts[0])
	if primary == "c" || primary == "posix" || primary == "und" {
		return ""
	}
	parts[0] = primary
	for i := 1; i < len(parts); i++ {
		switch len(parts[i]) {
		case 4:
			parts[i] = strings.ToUpper(parts[i][:1]) + strings.ToLower(parts[i][1:])
		case 2, 3:
			parts[i] = strings.ToUpper(parts[i])
		}
	}
	return strings.Join(parts, "-")
}

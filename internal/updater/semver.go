package updater

import (
	"fmt"
	"strconv"
	"strings"
)

// SemVer represents a parsed Semantic Version 2.0.0 value.
type SemVer struct {
	Major      uint64
	Minor      uint64
	Patch      uint64
	Prerelease []string
	Build      string
}

// ParseSemVer parses a strict SemVer 2.0.0 string with an optional single leading "v".
// Examples: "v0.5.0", "0.5.0-dev", "0.5.0-rc.1+abc123".
func ParseSemVer(raw string) (SemVer, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return SemVer{}, fmt.Errorf("empty version string")
	}
	s = strings.TrimPrefix(s, "v")
	if s == "" {
		return SemVer{}, fmt.Errorf("invalid version %q", raw)
	}

	var build string
	if idx := strings.IndexByte(s, '+'); idx >= 0 {
		build = s[idx+1:]
		s = s[:idx]
		if err := validateBuildMetadata(build); err != nil {
			return SemVer{}, fmt.Errorf("invalid build metadata in %q: %w", raw, err)
		}
	}

	var prerelease []string
	if idx := strings.IndexByte(s, '-'); idx >= 0 {
		preStr := s[idx+1:]
		s = s[:idx]
		parts, err := parsePrerelease(preStr)
		if err != nil {
			return SemVer{}, fmt.Errorf("invalid prerelease in %q: %w", raw, err)
		}
		prerelease = parts
	}

	coreParts := strings.Split(s, ".")
	if len(coreParts) != 3 {
		return SemVer{}, fmt.Errorf("invalid semver core %q: expected MAJOR.MINOR.PATCH", raw)
	}

	major, err := parseNumericCorePart(coreParts[0])
	if err != nil {
		return SemVer{}, fmt.Errorf("invalid major version in %q: %w", raw, err)
	}
	minor, err := parseNumericCorePart(coreParts[1])
	if err != nil {
		return SemVer{}, fmt.Errorf("invalid minor version in %q: %w", raw, err)
	}
	patch, err := parseNumericCorePart(coreParts[2])
	if err != nil {
		return SemVer{}, fmt.Errorf("invalid patch version in %q: %w", raw, err)
	}

	return SemVer{
		Major:      major,
		Minor:      minor,
		Patch:      patch,
		Prerelease: prerelease,
		Build:      build,
	}, nil
}

// Compare compares two SemVer 2.0.0 values according to SemVer 2.0.0 precedence rules.
// Returns -1 if v < other, 0 if v == other (ignoring build metadata), and +1 if v > other.
func (v SemVer) Compare(other SemVer) int {
	if c := compareUint64(v.Major, other.Major); c != 0 {
		return c
	}
	if c := compareUint64(v.Minor, other.Minor); c != 0 {
		return c
	}
	if c := compareUint64(v.Patch, other.Patch); c != 0 {
		return c
	}

	vHasPre := len(v.Prerelease) > 0
	oHasPre := len(other.Prerelease) > 0
	if !vHasPre && !oHasPre {
		return 0
	}
	if !vHasPre {
		return 1
	}
	if !oHasPre {
		return -1
	}

	n := len(v.Prerelease)
	if len(other.Prerelease) < n {
		n = len(other.Prerelease)
	}
	for i := 0; i < n; i++ {
		if c := comparePrereleaseIdent(v.Prerelease[i], other.Prerelease[i]); c != 0 {
			return c
		}
	}
	if len(v.Prerelease) < len(other.Prerelease) {
		return -1
	}
	if len(v.Prerelease) > len(other.Prerelease) {
		return 1
	}
	return 0
}

// Canonical returns MAJOR.MINOR.PATCH with optional -prerelease, without leading "v" or "+build".
func (v SemVer) Canonical() string {
	base := fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch)
	if len(v.Prerelease) > 0 {
		base += "-" + strings.Join(v.Prerelease, ".")
	}
	return base
}

// String returns the full canonical SemVer string including "+build" if present.
func (v SemVer) String() string {
	base := v.Canonical()
	if v.Build != "" {
		return base + "+" + v.Build
	}
	return base
}

func parseNumericCorePart(part string) (uint64, error) {
	if part == "" {
		return 0, fmt.Errorf("empty numeric component")
	}
	if len(part) > 1 && part[0] == '0' {
		return 0, fmt.Errorf("leading zero not allowed in %q", part)
	}
	if !isAllASCIIDigits(part) {
		return 0, fmt.Errorf("non-digit character in %q", part)
	}
	val, err := strconv.ParseUint(part, 10, 64)
	if err != nil {
		return 0, err
	}
	return val, nil
}

func parsePrerelease(raw string) ([]string, error) {
	if raw == "" {
		return nil, fmt.Errorf("empty prerelease")
	}
	parts := strings.Split(raw, ".")
	for _, p := range parts {
		if p == "" {
			return nil, fmt.Errorf("empty prerelease identifier")
		}
		if !isValidSemVerIdent(p) {
			return nil, fmt.Errorf("invalid character in prerelease identifier %q", p)
		}
		if isAllASCIIDigits(p) && len(p) > 1 && p[0] == '0' {
			return nil, fmt.Errorf("leading zero not allowed in numeric prerelease identifier %q", p)
		}
	}
	return parts, nil
}

func validateBuildMetadata(raw string) error {
	if raw == "" {
		return fmt.Errorf("empty build metadata")
	}
	parts := strings.Split(raw, ".")
	for _, p := range parts {
		if p == "" {
			return fmt.Errorf("empty build metadata identifier")
		}
		if !isValidSemVerIdent(p) {
			return fmt.Errorf("invalid character in build metadata identifier %q", p)
		}
	}
	return nil
}

func isValidSemVerIdent(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '-' {
			continue
		}
		return false
	}
	return true
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func comparePrereleaseIdent(a, b string) int {
	aNum := isAllASCIIDigits(a)
	bNum := isAllASCIIDigits(b)
	switch {
	case aNum && bNum:
		// Leading zeros are disallowed by ParseSemVer, so length + lexical comparison is exact.
		if len(a) < len(b) {
			return -1
		}
		if len(a) > len(b) {
			return 1
		}
		return strings.Compare(a, b)
	case aNum && !bNum:
		return -1
	case !aNum && bNum:
		return 1
	default:
		return strings.Compare(a, b)
	}
}

func compareUint64(a, b uint64) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

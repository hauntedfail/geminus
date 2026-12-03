// Package updates is how a geminus finds, checks and installs a newer
// release of itself, and what it shares with the server that hands releases
// out (cmd/geminus-latest-channel): versions, the signed manifest of a
// release, and signed requests. See plans/geminus/updates-design.md.
package updates

import (
	"regexp"
	"strconv"
	"strings"
)

// Version is the X.Y.Z at the front of a version string. Exact is true for a
// stable release ("0.8.0"). Beta is >0 for a beta prerelease ("0.8.0-beta.1").
// When both Exact is false and Beta is 0, the string carries an unversioned
// build suffix ("0.4.0-dev", "1.0.0+local").
type Version struct {
	Major, Minor, Patch int
	Beta                int
	Exact               bool
}

// Release channels supported by the update server and client.
const (
	ChannelLatest = "latest"
	ChannelBeta   = "beta"
)

// maxDigits bounds each number so it always fits an int.
const maxDigits = 9

// ParseChannel normalizes a user-supplied channel name to ChannelLatest or ChannelBeta.
func ParseChannel(s string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case ChannelLatest, "stable", "main", "mainstream":
		return ChannelLatest, true
	case ChannelBeta:
		return ChannelBeta, true
	default:
		return "", false
	}
}

// ParseVersion reads "X.Y.Z" with an optional suffix after "-" or "+".
func ParseVersion(s string) (Version, bool) {
	core, exact := s, true
	suffix := ""
	if i := strings.IndexAny(s, "-+"); i >= 0 {
		core, suffix, exact = s[:i], s[i:], false
	}
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return Version{}, false
	}
	var n [3]int
	for i, p := range parts {
		if p == "" || len(p) > maxDigits || len(p) > 1 && p[0] == '0' || strings.Trim(p, "0123456789") != "" {
			return Version{}, false
		}
		n[i], _ = strconv.Atoi(p)
	}
	beta := 0
	if strings.HasPrefix(suffix, "-beta.") {
		num := strings.TrimPrefix(suffix, "-beta.")
		if num != "" && len(num) <= maxDigits && num[0] != '0' && strings.Trim(num, "0123456789") == "" {
			beta, _ = strconv.Atoi(num)
		}
	}
	return Version{Major: n[0], Minor: n[1], Patch: n[2], Beta: beta, Exact: exact}, true
}

// Less reports whether v is older than o. With the same X.Y.Z numbers,
// unversioned builds ("-dev", "+local") sort before beta prereleases
// ("-beta.1" < "-beta.2"), which sort before the stable release ("X.Y.Z").
func (v Version) Less(o Version) bool {
	switch {
	case v.Major != o.Major:
		return v.Major < o.Major
	case v.Minor != o.Minor:
		return v.Minor < o.Minor
	case v.Patch != o.Patch:
		return v.Patch < o.Patch
	}
	if v.Exact != o.Exact {
		return !v.Exact && o.Exact
	}
	if v.Exact {
		return false
	}
	if v.Beta != o.Beta {
		return v.Beta < o.Beta
	}
	return false
}

// IsStableRelease reports whether s is a stable release version: X.Y.Z.
func IsStableRelease(s string) bool {
	v, ok := ParseVersion(s)
	return ok && v.Exact
}

// IsBetaRelease reports whether s is a beta prerelease version: X.Y.Z-beta.N.
func IsBetaRelease(s string) bool {
	v, ok := ParseVersion(s)
	return ok && !v.Exact && v.Beta > 0
}

// IsRelease reports whether s is a version the server hands out: stable X.Y.Z
// or beta prerelease X.Y.Z-beta.N.
func IsRelease(s string) bool {
	v, ok := ParseVersion(s)
	return ok && (v.Exact || v.Beta > 0)
}

// ChannelOf returns ChannelBeta for beta prereleases, ChannelLatest for stable
// releases, and "" for non-release versions.
func ChannelOf(s string) string {
	switch {
	case IsBetaRelease(s):
		return ChannelBeta
	case IsStableRelease(s):
		return ChannelLatest
	default:
		return ""
	}
}

// Older reports whether version a is older than b; false if either is not a
// version.
func Older(a, b string) bool {
	va, okA := ParseVersion(a)
	vb, okB := ParseVersion(b)
	return okA && okB && va.Less(vb)
}

// Newer reports whether release is a version this program, at version
// current, should move to. A program that cannot say which version it is
// takes any release.
func Newer(current, release string) bool {
	r, ok := ParseVersion(release)
	if !ok {
		return false
	}
	c, ok := ParseVersion(current)
	return !ok || c.Less(r)
}

var targetPattern = regexp.MustCompile(`^[a-z0-9]+-[a-z0-9]+$`)

// Target names the program for one operating system and processor.
func Target(goos, goarch string) string { return goos + "-" + goarch }

// ValidTarget reports whether s has the form of a target.
func ValidTarget(s string) bool { return targetPattern.MatchString(s) }

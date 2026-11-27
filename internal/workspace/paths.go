package workspace

import (
	"slices"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
)

// CheckPaths returns the changed paths that are not permitted. A path is
// permitted iff it matches no deny glob and (allow is empty or it matches an
// allow glob). Globs are doublestar patterns matched against slash-separated
// paths; a pattern ending in "/" covers that directory and everything below
// it. A path that is empty, absolute, contains a ".." element or is ".git" or
// below it is always a violation. A malformed glob fails closed: as a deny
// glob it matches everything, as an allow glob nothing. The result is sorted.
func CheckPaths(changed, allow, deny []string) (violations []string) {
	for _, p := range changed {
		if unsafePath(p) || matchAny(deny, p, true) || (len(allow) > 0 && !matchAny(allow, p, false)) {
			violations = append(violations, p)
		}
	}
	slices.Sort(violations)
	return slices.Compact(violations)
}

func unsafePath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") {
		return true
	}
	parts := strings.Split(p, "/")
	return strings.EqualFold(parts[0], ".git") || slices.Contains(parts, "..")
}

func matchAny(globs []string, p string, onBad bool) bool {
	for _, g := range globs {
		if strings.HasSuffix(g, "/") {
			g += "**"
		}
		ok, err := doublestar.Match(g, p)
		if err != nil {
			ok = onBad
		}
		if ok {
			return true
		}
	}
	return false
}

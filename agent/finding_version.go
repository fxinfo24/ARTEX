package agent

import (
	"fmt"
	"strconv"
	"strings"
)

// A component is only "outdated" when the release that fixes the cited issues is
// newer than the version actually observed. Two worker findings got this backwards:
// one reported PHP 8.5.13 as vulnerable to CVEs whose affected range is "< 8.5.13",
// another reported WordPress 7.1.5 as an outdated component because of the 37 fixes
// *that release ships*. Both would have reached the client as medium/high findings.
//
// The check is deliberately structural rather than clever: the reporter has to name
// the observed version and the fixed version, and the fixed version has to be newer.
// It does not verify the advisory data — nothing here can — it only refuses a claim
// whose own numbers contradict it.

// normalizeVulnClass makes "Outdated Component", "outdated_component" and
// "outdated-component" one thing.
func normalizeVulnClass(vulnClass string) string {
	norm := strings.ToLower(strings.TrimSpace(vulnClass))
	norm = strings.ReplaceAll(norm, "_", " ")
	norm = strings.ReplaceAll(norm, "-", " ")
	return strings.Join(strings.Fields(norm), " ")
}

// isOutdatedComponentClass reports whether a vulnclass asserts a version-based
// component vulnerability, which is the class where the comparison decides validity.
func isOutdatedComponentClass(vulnClass string) bool {
	return strings.HasPrefix(normalizeVulnClass(vulnClass), "outdated")
}

// parseVersion turns "8.5.13", "7.1.5-rc2" or "1.2" into comparable numbers. A
// non-numeric leading component makes the version unusable, and the caller says so
// instead of guessing.
func parseVersion(v string) ([]int, bool) {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(strings.TrimPrefix(v, "v"), "V")
	if v == "" {
		return nil, false
	}
	// Drop a prerelease/build suffix: "7.1.5-rc2" compares as 7.1.5.
	if i := strings.IndexAny(v, "-+~"); i >= 0 {
		v = v[:i]
	}
	parts := strings.Split(v, ".")
	out := make([]int, 0, len(parts))
	for _, p := range parts {
		// Tolerate "13beta" style tails by taking the leading digits.
		end := 0
		for end < len(p) && p[end] >= '0' && p[end] <= '9' {
			end++
		}
		if end == 0 {
			return nil, false
		}
		n, err := strconv.Atoi(p[:end])
		if err != nil {
			return nil, false
		}
		out = append(out, n)
	}
	return out, true
}

// compareVersions returns -1, 0 or 1, treating missing trailing components as zero
// so 1.2 == 1.2.0.
func compareVersions(a, b string) (int, error) {
	av, ok := parseVersion(a)
	if !ok {
		return 0, fmt.Errorf("observed version %q is not a dotted numeric version", a)
	}
	bv, ok := parseVersion(b)
	if !ok {
		return 0, fmt.Errorf("fixed version %q is not a dotted numeric version", b)
	}
	for i := 0; i < len(av) || i < len(bv); i++ {
		var x, y int
		if i < len(av) {
			x = av[i]
		}
		if i < len(bv) {
			y = bv[i]
		}
		switch {
		case x < y:
			return -1, nil
		case x > y:
			return 1, nil
		}
	}
	return 0, nil
}

// validateVersionClaim rejects an outdated-component claim whose own versions show
// the observed release already contains the cited fixes.
func validateVersionClaim(vulnClass, observed, fixed string) error {
	if !isOutdatedComponentClass(vulnClass) {
		return nil
	}
	observed, fixed = strings.TrimSpace(observed), strings.TrimSpace(fixed)
	if observed == "" || fixed == "" {
		return fmt.Errorf("vulnclass %q is a version claim: pass observed_version (the version on the target, e.g. \"8.5.13\") and fixed_version (the release that fixes the cited issues, e.g. \"8.6.0\"). Without both, the finding cannot show the component is outdated", vulnClass)
	}
	cmp, err := compareVersions(observed, fixed)
	if err != nil {
		return err
	}
	if cmp >= 0 {
		return fmt.Errorf("version claim refused: observed_version %s already includes the fixes from %s (fixed_version must be newer than observed_version for an outdated-component finding). If the fixes were backported to the observed release, cite the release that actually fixed them, or report the real defect instead of the version", observed, fixed)
	}
	return nil
}

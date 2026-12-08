package agent

import "testing"

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"8.5.13", "8.6.0", -1},
		{"8.6.0", "8.5.13", 1},
		{"7.1.5", "7.1.5", 0},
		{"1.2", "1.2.0", 0},
		{"v8.5.13", "8.5.14", -1},
		{"7.1.5-rc2", "7.1.5", 0},
		{"10.0.0", "9.9.9", 1},
	}
	for _, c := range cases {
		got, err := compareVersions(c.a, c.b)
		if err != nil {
			t.Fatalf("compareVersions(%q, %q): %v", c.a, c.b, err)
		}
		if got != c.want {
			t.Fatalf("compareVersions(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

// The two real failures this guard exists for: PHP 8.5.13 reported as vulnerable to
// CVEs whose fixed release is 8.5.13, and WordPress 7.1.5 reported as outdated
// because of the fixes 7.1.5 itself ships. Both must be refused.
func TestVersionClaimRefusesFixesAlreadyInTheObservedRelease(t *testing.T) {
	cases := []struct{ name, class, observed, fixed string }{
		{"php same release", "Outdated Component", "8.5.13", "8.5.13"},
		{"wordpress same release", "outdated_component (known-vulnerable version)", "7.1.5", "7.1.5"},
		{"observed newer than fix", "Outdated Component", "8.6.0", "8.5.13"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := validateVersionClaim(c.class, c.observed, c.fixed); err == nil {
				t.Fatalf("claim accepted: observed %s / fixed %s", c.observed, c.fixed)
			}
		})
	}
}

// Non-vacuity: a genuinely outdated component passes, so the guard is not refusing
// every version claim.
func TestVersionClaimAcceptsAGenuinelyOutdatedComponent(t *testing.T) {
	if err := validateVersionClaim("Outdated Component", "7.0.9", "7.1.5"); err != nil {
		t.Fatalf("outdated component refused: %v", err)
	}
}

// A version finding with no versions stated cannot show anything: refuse it with an
// instruction rather than accepting an unverifiable claim.
func TestVersionClaimRequiresBothVersions(t *testing.T) {
	for _, c := range [][2]string{{"", ""}, {"8.5.13", ""}, {"", "8.6.0"}, {"  ", "  "}} {
		if err := validateVersionClaim("Outdated Component", c[0], c[1]); err == nil {
			t.Fatalf("accepted observed=%q fixed=%q", c[0], c[1])
		}
	}
}

// Other vulnclasses are untouched: a required version pair on every finding would
// block the findings that have nothing to do with a component version.
func TestVersionClaimIgnoresOtherClasses(t *testing.T) {
	if err := validateVersionClaim("xss", "", ""); err != nil {
		t.Fatalf("xss finding refused: %v", err)
	}
	if err := validateVersionClaim("user_enumeration", "1.0", "1.0"); err != nil {
		t.Fatalf("user_enumeration refused: %v", err)
	}
}

// The tool boundary must return the refusal as an error result, not register the
// finding. No task context is needed: the check runs before that.
func TestReportFindingRefusesBackwardsVersionClaim(t *testing.T) {
	ts := NewToolSet(nil, "")
	body := `{"vulnclass":"Outdated Component","name":"PHP 8.5.13 outdated","severity":"medium",` +
		`"summary":"PHP 8.5.13 has CVEs patched in 8.5.13","evidence":"advisory","observed_version":"8.5.13","fixed_version":"8.5.13"}`
	res, err := ts.addFinding().Call(t.Context(), []byte(body), nil)
	if err != nil {
		t.Fatalf("transport error: %v", err)
	}
	if !res.IsError {
		t.Fatalf("backwards version claim was accepted: %q", res.Flatten())
	}
	if got := res.Flatten(); !containsAll(got, "version claim refused", "8.5.13") {
		t.Fatalf("error does not explain the refusal: %q", got)
	}
}

func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		found := false
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

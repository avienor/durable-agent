package auth

import (
	"regexp"
	"testing"
)

// The example from RFC 7636 Appendix B.
func TestChallengeForRFCExample(t *testing.T) {
	got := challengeFor("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk")
	want := "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
	if got != want {
		t.Errorf("challengeFor() = %q, want %q", got, want)
	}
}

// A verifier must be 43–128 unreserved characters (RFC 7636 §4.1).
var verifierPattern = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)

func TestNewVerifier(t *testing.T) {
	a, b := newVerifier(), newVerifier()
	for _, v := range []string{a, b} {
		if !verifierPattern.MatchString(v) {
			t.Errorf("newVerifier() = %q, not a valid verifier", v)
		}
	}
	if a == b {
		t.Errorf("newVerifier() returned %q twice", a)
	}
}

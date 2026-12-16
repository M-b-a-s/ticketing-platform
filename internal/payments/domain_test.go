package payments

import (
	"regexp"
	"testing"
)

func TestReferencesAreSafeAndUnique(t *testing.T) {
	safe := regexp.MustCompile(`^tkt-[a-z2-7]{20}$`)
	seen := map[string]bool{}
	for i := 0; i < 5000; i++ {
		ref := NewReference()
		if !safe.MatchString(ref) {
			t.Fatalf("unexpected reference format: %q", ref)
		}
		if seen[ref] {
			t.Fatalf("duplicate reference after %d calls: %q", i, ref)
		}
		seen[ref] = true
	}
}

package jobs

import "testing"

func TestSanitizeSecretLeavesShortOnesInOrdinaryWords(t *testing.T) {
	for _, tc := range []struct{ secret, text, want string }{
		{"", "nothing to hide", "nothing to hide"},
		{"pa", "wrong password for the repository path", "wrong password for the repository path"},
		{"abc", "abcabc", "abcabc"},
		{"abcd", "is abcd, abcdabcd", "is [REDACTED], [REDACTED][REDACTED]"},
	} {
		if got := sanitizeSecret(tc.text, tc.secret); got != tc.want {
			t.Errorf("%q hidden in %q: %q", tc.secret, tc.text, got)
		}
	}
}

package main

import "testing"

func TestLevenshtein(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"same", "same", 0},
		{"", "abc", 3},
		{"DATABASE_URL", "DATABSE_URL", 1}, // one char dropped
		{"STRIPE_KEY", "STRIPE_KEY2", 1},
		{"kitten", "sitting", 3},
	}
	for _, c := range cases {
		if got := levenshtein(c.a, c.b); got != c.want {
			t.Errorf("levenshtein(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestFindTypoSuggestionsIgnoresUnrelatedNames(t *testing.T) {
	missing := []string{"DATABASE_URL", "STRIPE_SECRET_KEY"}
	existing := []string{"DATABSE_URL", "JWT_SECRET"}
	got := findTypoSuggestions(missing, existing)
	if len(got) != 1 || got[0].Name != "DATABASE_URL" || got[0].LikelyMeant != "DATABSE_URL" {
		t.Fatalf("expected only DATABASE_URL/DATABSE_URL pair, got: %+v", got)
	}
}

func TestFindTypoSuggestionsShortNamesRequireExact(t *testing.T) {
	// short names (<=6 chars) should not be flagged as typos of each other
	// to avoid noisy false positives (PORT vs PORT2 etc. are too common).
	got := findTypoSuggestions([]string{"PORT"}, []string{"HOST"})
	if len(got) != 0 {
		t.Fatalf("expected no typo suggestion for short unrelated names, got: %+v", got)
	}
}

package main

import "sort"

// levenshtein computes the edit distance between two strings. Small inputs
// (env var names are rarely more than ~40 chars), so the classic O(n*m)
// dynamic-programming table is plenty fast.
func levenshtein(a, b string) int {
	if a == b {
		return 0
	}
	ra, rb := []rune(a), []rune(b)
	la, lb := len(ra), len(rb)
	if la == 0 {
		return lb
	}
	if lb == 0 {
		return la
	}
	prev := make([]int, lb+1)
	curr := make([]int, lb+1)
	for j := 0; j <= lb; j++ {
		prev[j] = j
	}
	for i := 1; i <= la; i++ {
		curr[0] = i
		for j := 1; j <= lb; j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			del := prev[j] + 1
			ins := curr[j-1] + 1
			sub := prev[j-1] + cost
			m := del
			if ins < m {
				m = ins
			}
			if sub < m {
				m = sub
			}
			curr[j] = m
		}
		prev, curr = curr, prev
	}
	return prev[lb]
}

// typoMaxDistance returns how many edits apart two names may be and still
// be considered a likely typo of each other. Longer names tolerate one more
// edit (e.g. DATABASE_URL vs DATABSE_URL is a transposition, distance 1;
// STRIPE_SECRET_KEY vs STRIPE_SECRETE_KEY is distance 1 too) while very
// short names must match almost exactly to avoid noisy false positives.
func typoMaxDistance(a, b string) int {
	n := len(a)
	if len(b) > n {
		n = len(b)
	}
	switch {
	case n <= 6:
		return 0 // too short/risky to guess; require exact (handled elsewhere)
	case n <= 14:
		return 1
	default:
		return 2
	}
}

// typoPair is one suspected typo: a name that's missing on one side next to
// a very similar name that exists on the other side.
type typoPair struct {
	Name        string `json:"name"`         // used in code / set locally, but not an exact match
	LikelyMeant string `json:"likely_meant"` // the close existing name it probably should be
	Distance    int    `json:"distance"`
}

// findTypoSuggestions compares every "missing" name against every
// "existing" name and reports pairs that are suspiciously close — almost
// always a typo rather than two genuinely different variables. This catches
// a real-world class of bug plain exact-match drift checking misses
// entirely: DATABASE_URL in code vs DATABSE_URL in .env.example are both
// reported as separate problems today, when really it's one typo.
func findTypoSuggestions(missing []string, existing []string) []typoPair {
	var out []typoPair
	for _, m := range missing {
		best := ""
		bestDist := -1
		for _, e := range existing {
			if e == m {
				continue
			}
			maxDist := typoMaxDistance(m, e)
			if maxDist == 0 {
				continue
			}
			d := levenshtein(m, e)
			if d <= maxDist && (bestDist == -1 || d < bestDist) {
				best, bestDist = e, d
			}
		}
		if best != "" {
			out = append(out, typoPair{Name: m, LikelyMeant: best, Distance: bestDist})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

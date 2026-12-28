package kata

import (
	"regexp"
	"slices"
	"strings"
)

// ParseRefs extracts kata issue references from a commit message and returns
// bare short_ids. Two qualified forms are recognized: the literal marker
// "kata#<id>" (a convention, not a project name) and "<projectName>#<id>" for
// the bound project. A renamed project has two names: its current one and the
// one still committed in .kata.toml. All of them denote a kata in this
// workspace, so they normalize to just "<id>" (e.g. "kata#abc4" and
// "roborev#abc4" in a roborev-bound repo both yield "abc4"). Matches are
// deduplicated and returned in first-seen order.
// Bare unqualified ids are not scraped, and foreign "<other>#<id>" refs are not
// matched. Ids use Crockford base32 (kata's ULID-suffix alphabet, excluding
// i/l/o/u), so prose like "kata#look" does not trigger a bogus lookup.
func ParseRefs(commitMsg string, projectNames ...string) []string {
	prefixes := []string{"kata"}
	for _, name := range projectNames {
		if name != "" && !slices.Contains(prefixes, name) {
			prefixes = append(prefixes, name)
		}
	}
	quoted := make([]string, len(prefixes))
	for i, p := range prefixes {
		quoted[i] = regexp.QuoteMeta(p)
	}
	// A slash, dot, or hyphen can join the prefix to an owner or a longer project name.
	re := regexp.MustCompile(`(?i)(?:^|[^\w/.-])(?:` + strings.Join(quoted, "|") + `)#([0-9a-hjkmnp-tv-z]{4,26})\b`)

	var out []string
	seen := make(map[string]bool)
	for _, m := range re.FindAllStringSubmatch(commitMsg, -1) {
		id := strings.ToLower(m[1])
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

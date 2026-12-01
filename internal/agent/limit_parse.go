package agent

import (
	"regexp"
	"strings"
	"time"
)

// minCooldown keeps a tiny parsed duration from producing a busy retry loop.
const minCooldown = 1 * time.Minute

// ParseResetDuration extracts a Go-format duration from a "reset after
// <dur>" substring in errMsg (case-insensitive). Returns 0 if no such
// substring is present or the duration is unparseable. Positive values below
// minCooldown are raised to minCooldown; longer values are preserved.
func ParseResetDuration(errMsg string) time.Duration {
	lower := strings.ToLower(errMsg)
	_, after, ok := strings.Cut(lower, "reset after ")
	if !ok {
		return 0
	}
	// Slice lower (not errMsg): a few runes (e.g. "İ" U+0130 → "i")
	// shorten under strings.ToLower, so byte indices computed against
	// lower can land in the middle of a UTF-8 sequence in errMsg.
	// time.ParseDuration accepts the lowercase unit suffixes anyway.
	rest := after
	token := rest
	if sp := strings.IndexAny(rest, " \t\n,;)"); sp > 0 {
		token = rest[:sp]
	}
	token = strings.TrimRight(token, ".,;:)]}")
	d, err := time.ParseDuration(token)
	if err != nil || d <= 0 {
		return 0
	}
	if d < minCooldown {
		return minCooldown
	}
	return d
}

// resetDateTimePattern matches the dated form Codex usage-limit errors
// use, such as "oct 14th, 2026 3:31 am", after lowercasing.
var resetDateTimePattern = regexp.MustCompile(
	`^([a-z]{3}) (\d{1,2})(?:st|nd|rd|th), (\d{4}) (\d{1,2}:\d{2} [ap]m)`,
)

var resetTimePattern = regexp.MustCompile(`(?i)(?:resets(?: at)?|try again at)[ \t]+((?:[a-z]{3}[ \t]+\d{1,2},[ \t]*)?\d{1,2}(?::\d{2})?[ \t]*(?:am|pm)?)(?:[ \t]*\(([^)\r\n]+)\))?`)

// ParseResetTime extracts an absolute reset time from messages like
// "resets at 5:42 PM", "resets 5:42pm", "try again at 17:42", or
// "try again at Oct 14th, 2026 3:31 AM". Interprets the parsed time in
// a named timezone when present, or the local timezone otherwise. Returns
// zero if the phrase, time, or timezone is unrecognized, or a dated reset
// with a year is not in the future.
//
// If the parsed clock time is at or before now-on-the-same-day, the
// returned time rolls forward to the same wall-clock time on the next
// local calendar day so callers that compute "time until reset" never
// get a negative duration. Rollover is DST-safe via time.Date day
// arithmetic; on a 23-hour or 25-hour day, Go normalizes the offset
// so the returned wall-clock time matches the user's local clock.
func ParseResetTime(errMsg string) time.Time {
	return parseResetTimeAt(errMsg, time.Now())
}

// parseResetTimeAt is ParseResetTime with an injectable clock for tests.
func parseResetTimeAt(errMsg string, now time.Time) time.Time {
	lower := strings.ToLower(errMsg)
	var idx int
	switch {
	case strings.Contains(lower, "resets at "):
		idx = strings.Index(lower, "resets at ") + len("resets at ")
	case strings.Contains(lower, "resets "):
		idx = strings.Index(lower, "resets ") + len("resets ")
	case strings.Contains(lower, "try again at "):
		idx = strings.Index(lower, "try again at ") + len("try again at ")
	default:
		return time.Time{}
	}
	// Slice lower (not errMsg) so a rune that shortens under ToLower
	// can't shift byte offsets out of alignment with errMsg. The
	// token feeds time.Parse with lowercase formats below.
	rest := lower[idx:]
	if m := resetDateTimePattern.FindStringSubmatch(rest); m != nil {
		return parseResetDateTime(m[1]+" "+m[2]+" "+m[3]+" "+m[4], now)
	}
	// Match against the original text so named time zones keep their case.
	m := resetTimePattern.FindStringSubmatch(errMsg)
	if m == nil {
		return time.Time{}
	}
	end := resetTimePattern.FindStringIndex(errMsg)[1]
	suffix := errMsg[end:]
	if lineEnd := strings.IndexAny(suffix, "\r\n"); lineEnd >= 0 {
		suffix = suffix[:lineEnd]
	}
	if suffix := strings.TrimSpace(suffix); suffix != "" && ((suffix[0] >= 'a' && suffix[0] <= 'z') || (suffix[0] >= 'A' && suffix[0] <= 'Z')) {
		return time.Time{}
	}
	loc := now.Location()
	if m[2] != "" {
		zone, err := time.LoadLocation(m[2])
		if err != nil {
			return time.Time{}
		}
		loc = zone
	}
	now = now.In(loc)
	token := strings.ToLower(strings.TrimSpace(m[1]))
	month, day := now.Month(), now.Day()
	dated := false
	if parts := strings.SplitN(token, ",", 2); len(parts) == 2 {
		d, err := time.Parse("Jan 2", strings.TrimSpace(parts[0]))
		if err != nil {
			return time.Time{}
		}
		month, day, token, dated = d.Month(), d.Day(), strings.TrimSpace(parts[1]), true
	}
	var clock time.Time
	var err error
	for _, format := range []string{"3pm", "3 pm", "3:04pm", "3:04 pm", "15:04"} {
		clock, err = time.Parse(format, token)
		if err == nil {
			break
		}
	}
	if err != nil {
		return time.Time{}
	}
	candidate := time.Date(now.Year(), month, day, clock.Hour(), clock.Minute(), 0, 0, loc)
	if !candidate.After(now) {
		if dated {
			if month == now.Month() && day == now.Day() {
				return time.Time{}
			}
			candidate = time.Date(now.Year()+1, month, day, clock.Hour(), clock.Minute(), 0, 0, loc)
		} else {
			candidate = time.Date(now.Year(), month, day+1, clock.Hour(), clock.Minute(), 0, 0, loc)
		}
	}
	return candidate
}

// parseResetDateTime parses a lowercased "oct 14 2026 3:31 am" value in
// now's location, returning the zero time unless it is after now.
func parseResetDateTime(value string, now time.Time) time.Time {
	t, err := time.ParseInLocation("Jan 2 2006 3:04 pm", value, now.Location())
	if err != nil || !t.After(now) {
		return time.Time{}
	}
	return t
}

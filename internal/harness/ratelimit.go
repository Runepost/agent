package harness

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Rate-limit detection is the most fragile part: each harness words its limit
// message differently. Keep every pattern here and test against real output.

var (
	claudeLimit   = regexp.MustCompile(`(?i)(usage limit reached|you'?ve hit your (usage )?limit|usage limit|limit reached|rate limit)`)
	copilotLimit  = regexp.MustCompile(`(?i)(rate limit|quota (exceeded|exhausted)|too many requests|premium request)`)
	opencodeLimit = regexp.MustCompile(`(?i)(rate.?limit|usage limit|quota (exceeded|exhausted)|too many requests|\b429\b)`)

	epochRe      = regexp.MustCompile(`\|(\d{10})\b`)
	retryAfterRe = regexp.MustCompile(`(?i)retry[- ]after[: ]+(\d+)\s*(s|sec|seconds|m|min|minutes)?`)
	resetsRe     = regexp.MustCompile(`(?i)resets?(?: at)?\s+(\d{1,2})(?::(\d{2}))?\s*(am|pm)`)
)

// DetectRateLimit reports whether a failed harness run hit a usage limit and,
// when the output says so, when it lifts. It only trusts a non-zero exit, so
// an agent merely discussing rate limits is not mistaken for one.
func DetectRateLimit(harness, output string, exitCode int, now time.Time) (bool, time.Time) {
	if exitCode == 0 {
		return false, time.Time{}
	}
	var re *regexp.Regexp
	switch harness {
	case "claude":
		re = claudeLimit
	case "copilot":
		re = copilotLimit
	case "opencode":
		re = opencodeLimit
	default:
		return false, time.Time{}
	}
	if !re.MatchString(output) {
		return false, time.Time{}
	}
	return true, resetTime(output, now)
}

func resetTime(out string, now time.Time) time.Time {
	if m := epochRe.FindStringSubmatch(out); m != nil {
		if sec, err := strconv.ParseInt(m[1], 10, 64); err == nil {
			if t := time.Unix(sec, 0); t.After(now) {
				return t
			}
		}
	}
	if m := retryAfterRe.FindStringSubmatch(out); m != nil {
		n, _ := strconv.Atoi(m[1])
		d := time.Duration(n) * time.Second
		if strings.HasPrefix(strings.ToLower(m[2]), "m") {
			d = time.Duration(n) * time.Minute
		}
		return now.Add(d)
	}
	if m := resetsRe.FindStringSubmatch(out); m != nil {
		h, _ := strconv.Atoi(m[1])
		min := 0
		if m[2] != "" {
			min, _ = strconv.Atoi(m[2])
		}
		h %= 12
		if strings.EqualFold(m[3], "pm") {
			h += 12
		}
		t := time.Date(now.Year(), now.Month(), now.Day(), h, min, 0, 0, now.Location())
		if !t.After(now) {
			t = t.AddDate(0, 0, 1)
		}
		return t
	}
	return time.Time{}
}

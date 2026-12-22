package learn

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxPRBodyLines    = 60
	maxPRBodyBytes    = 4096
	maxDiffHunkLines  = 40
	minCommentRunes   = 20
	hoursPerDay       = 24
	trivialPunctStrip = ".!?,;: \t\r\n"
)

var trivialPhrases = map[string]bool{
	"lgtm":                     true,
	"nit":                      true,
	"+1":                       true,
	"looks good":               true,
	"looks good to me":         true,
	"thanks":                   true,
	"thank you":                true,
	"ship it":                  true,
	"approved":                 true,
	"ack":                      true,
	"sgtm":                     true,
	"done":                     true,
	"fixed":                    true,
	"ptal":                     true,
	"looks great":              true,
	"lgtm ship it":             true,
	"looks good ship it":       true,
	"looks good to me ship it": true,
	"thanks for fixing":        true,
}

// ParseSince parses RFC3339, YYYY-MM-DD, Go durations, or Nd day shorthands
// relative to now.
func ParseSince(raw string, now time.Time) (time.Time, bool, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false, nil
	}
	if ts, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return ts.UTC(), true, nil
	}
	if ts, err := time.Parse(time.RFC3339, s); err == nil {
		return ts.UTC(), true, nil
	}
	if d, err := time.Parse(time.DateOnly, s); err == nil {
		return d.UTC(), true, nil
	}
	dur, err := parseExtendedDuration(s)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("invalid --since value %q: expected RFC3339, YYYY-MM-DD, duration, or Nd", s)
	}
	if dur < 0 {
		return time.Time{}, false, fmt.Errorf("invalid --since value %q: duration must be non-negative", s)
	}
	return now.UTC().Add(-dur), true, nil
}

func parseExtendedDuration(s string) (time.Duration, error) {
	if strings.HasSuffix(s, "d") && !strings.ContainsAny(s[:len(s)-1], "hmsu") {
		daysStr := strings.TrimSuffix(s, "d")
		days, err := strconv.ParseFloat(daysStr, 64)
		if err != nil || math.IsNaN(days) || math.IsInf(days, 0) {
			return 0, fmt.Errorf("invalid day duration %q", s)
		}
		return time.Duration(days * float64(hoursPerDay*time.Hour)), nil
	}
	return time.ParseDuration(s)
}

// TruncatePRBody caps body to at most 60 lines and 4096 bytes on a valid UTF-8 boundary.
func TruncatePRBody(body string) string {
	normalized := strings.ReplaceAll(body, "\r\n", "\n")
	if normalized == "" {
		return ""
	}
	lines := strings.Split(normalized, "\n")
	if len(lines) > maxPRBodyLines {
		normalized = strings.Join(lines[:maxPRBodyLines], "\n")
	}
	if len(normalized) > maxPRBodyBytes {
		cut := maxPRBodyBytes
		for cut > 0 && !utf8.RuneStart(normalized[cut]) {
			cut--
		}
		normalized = normalized[:cut]
	}
	return strings.TrimRight(normalized, "\n")
}

// TruncateDiffHunk retains at most the trailing 40 lines of a diff hunk.
func TruncateDiffHunk(hunk string) string {
	normalized := strings.ReplaceAll(hunk, "\r\n", "\n")
	if normalized == "" {
		return ""
	}
	lines := strings.Split(normalized, "\n")
	if len(lines) > maxDiffHunkLines {
		lines = lines[len(lines)-maxDiffHunkLines:]
	}
	return strings.Join(lines, "\n")
}

// IsBotAuthor reports whether a comment author should be filtered as automated.
func IsBotAuthor(author string, isBot bool) bool {
	if isBot {
		return true
	}
	lower := strings.ToLower(strings.TrimSpace(author))
	return strings.HasSuffix(lower, "[bot]") || strings.HasSuffix(lower, "-bot")
}

// IsTrivialComment reports whether body is shorter than 20 runes or a known trivial ack.
func IsTrivialComment(body string) bool {
	trimmed := strings.TrimSpace(body)
	if utf8.RuneCountInString(trimmed) < minCommentRunes {
		return true
	}
	normalized := strings.ToLower(strings.Trim(trimmed, trivialPunctStrip))
	normalized = strings.ReplaceAll(normalized, ",", "")
	normalized = strings.Join(strings.Fields(normalized), " ")
	return trivialPhrases[normalized]
}

// FilterPRs applies deterministic since/limit bounds, truncates PR bodies and diff hunks,
// and drops bot or trivial discussion entries.
func FilterPRs(prs []PRRecord, limit int, sinceTime time.Time, hasSince bool) (filtered []PRRecord, prsScanned, totalItems, keptItems int) {
	filtered = make([]PRRecord, 0, len(prs))
	for i := range prs {
		if limit > 0 && prsScanned >= limit {
			break
		}
		pr := &prs[i]
		if hasSince && isBeforeSince(pr.MergedAt, sinceTime) {
			continue
		}
		prsScanned++

		keptReviews, keptComments, keptThreads, seen := filterPRItems(pr)
		totalItems += seen
		kept := len(keptReviews) + len(keptComments) + len(keptThreads)
		keptItems += kept
		if kept == 0 {
			continue
		}

		filtered = append(filtered, PRRecord{
			Number:       pr.Number,
			Title:        pr.Title,
			Body:         TruncatePRBody(pr.Body),
			MergedAt:     pr.MergedAt,
			ChangedFiles: append([]string(nil), pr.ChangedFiles...),
			Reviews:      keptReviews,
			Comments:     keptComments,
			Threads:      keptThreads,
		})
	}
	return filtered, prsScanned, totalItems, keptItems
}

func filterPRItems(pr *PRRecord) (keptReviews []PRReview, keptComments []PRComment, keptThreads []PRThread, seen int) {
	keptReviews = make([]PRReview, 0, len(pr.Reviews))
	for j := range pr.Reviews {
		seen++
		rev := pr.Reviews[j]
		if IsBotAuthor(rev.Author, rev.IsBot) || IsTrivialComment(rev.Body) {
			continue
		}
		rev.Body = strings.TrimSpace(rev.Body)
		keptReviews = append(keptReviews, rev)
	}
	keptComments = make([]PRComment, 0, len(pr.Comments))
	for j := range pr.Comments {
		seen++
		c := pr.Comments[j]
		if IsBotAuthor(c.Author, c.IsBot) || IsTrivialComment(c.Body) {
			continue
		}
		c.Body = strings.TrimSpace(c.Body)
		keptComments = append(keptComments, c)
	}
	keptThreads = make([]PRThread, 0, len(pr.Threads))
	for j := range pr.Threads {
		seen++
		th := pr.Threads[j]
		if IsBotAuthor(th.Author, th.IsBot) || IsTrivialComment(th.Body) {
			continue
		}
		th.Body = strings.TrimSpace(th.Body)
		th.DiffHunk = TruncateDiffHunk(th.DiffHunk)
		keptThreads = append(keptThreads, th)
	}
	return keptReviews, keptComments, keptThreads, seen
}

func isBeforeSince(mergedAt string, sinceTime time.Time) bool {
	trimmed := strings.TrimSpace(mergedAt)
	if trimmed == "" {
		return false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, time.DateOnly} {
		if ts, err := time.Parse(layout, trimmed); err == nil {
			return ts.UTC().Before(sinceTime)
		}
	}
	return false
}

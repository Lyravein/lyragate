package upstream

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	reTextDuration = regexp.MustCompile(`(?i)(?:reset(?:s)?\s+(?:after|in)|retry\s+after|try\s+again\s+in|available\s+in)\s+([0-9]+(?:\.[0-9]+)?\s*(?:h|hr|hrs|hour|hours|m|min|mins|minute|minutes|s|sec|secs|second|seconds)(?:\s*[0-9]+(?:\.[0-9]+)?\s*(?:h|hr|hrs|hour|hours|m|min|mins|minute|minutes|s|sec|secs|second|seconds))*)`)
	reRFC3339      = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})`)
)

// ParseRetryHint extracts a reset/retry hint with locked precedence:
// 1. Retry-After HTTP header
// 2. RetryInfo in JSON error details
// 3. Text reset hint (timestamp or duration) in body
func ParseRetryHint(header http.Header, body []byte, now time.Time) (time.Duration, time.Time) {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	if d, at := parseRetryAfterHeader(header, now); d > 0 {
		return d, at
	}
	if d, at := parseRetryInfoBody(body, now); d > 0 {
		return d, at
	}
	if d, at := parseTextResetHint(body, now); d > 0 {
		return d, at
	}
	return 0, time.Time{}
}

func parseRetryAfterHeader(header http.Header, now time.Time) (time.Duration, time.Time) {
	if header == nil {
		return 0, time.Time{}
	}
	raw := strings.TrimSpace(header.Get("Retry-After"))
	if raw == "" {
		return 0, time.Time{}
	}
	if secs, err := strconv.ParseFloat(raw, 64); err == nil && secs > 0 {
		d := time.Duration(secs * float64(time.Second))
		return d, now.Add(d)
	}
	if t, err := http.ParseTime(raw); err == nil {
		t = t.UTC()
		if d := t.Sub(now); d > 0 {
			return d, t
		}
	}
	return 0, time.Time{}
}

func parseRetryInfoBody(body []byte, now time.Time) (time.Duration, time.Time) {
	if len(body) == 0 {
		return 0, time.Time{}
	}
	var root struct {
		Error *struct {
			Details []json.RawMessage `json:"details"`
		} `json:"error"`
		Details []json.RawMessage `json:"details"`
	}
	if json.Unmarshal(body, &root) != nil {
		return 0, time.Time{}
	}
	details := root.Details
	if root.Error != nil && len(root.Error.Details) > 0 {
		details = root.Error.Details
	}
	for _, raw := range details {
		var item struct {
			Type       string `json:"@type"`
			RetryDelay string `json:"retryDelay"`
		}
		if json.Unmarshal(raw, &item) != nil {
			continue
		}
		if strings.Contains(strings.ToLower(item.Type), "retryinfo") && item.RetryDelay != "" {
			if d, err := time.ParseDuration(strings.TrimSpace(item.RetryDelay)); err == nil && d > 0 {
				return d, now.Add(d)
			}
		}
	}
	return 0, time.Time{}
}

func parseTextResetHint(body []byte, now time.Time) (time.Duration, time.Time) {
	if len(body) == 0 {
		return 0, time.Time{}
	}
	// Check structured reset timestamp fields or message text first.
	var texts []string
	var root struct {
		Message   string `json:"message"`
		ResetTime string `json:"resetTime"`
		ResetAlt  string `json:"reset_time"`
		Error     *struct {
			Message string            `json:"message"`
			Details []json.RawMessage `json:"details"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &root) == nil {
		for _, ts := range []string{root.ResetTime, root.ResetAlt} {
			if d, at := parseTimestamp(ts, now); d > 0 {
				return d, at
			}
		}
		if root.Error != nil {
			for _, raw := range root.Error.Details {
				var detail struct {
					QuotaResetTimeStamp string `json:"quotaResetTimeStamp"`
					ResetTime           string `json:"resetTime"`
					Metadata            struct {
						QuotaResetDelay     string `json:"quotaResetDelay"`
						QuotaResetTimeStamp string `json:"quotaResetTimeStamp"`
					} `json:"metadata"`
				}
				if json.Unmarshal(raw, &detail) == nil {
					for _, ts := range []string{detail.QuotaResetTimeStamp, detail.ResetTime, detail.Metadata.QuotaResetTimeStamp} {
						if d, at := parseTimestamp(ts, now); d > 0 {
							return d, at
						}
					}
					if detail.Metadata.QuotaResetDelay != "" {
						if d, err := time.ParseDuration(strings.TrimSpace(detail.Metadata.QuotaResetDelay)); err == nil && d > 0 {
							return d, now.Add(d)
						}
					}
				}
			}
			if root.Error.Message != "" {
				texts = append(texts, root.Error.Message)
			}
		}
		if root.Message != "" {
			texts = append(texts, root.Message)
		}
	}
	texts = append(texts, string(body))
	for _, txt := range texts {
		if m := reTextDuration.FindStringSubmatch(txt); len(m) > 1 {
			if d := parseHumanDuration(m[1]); d > 0 {
				return d, now.Add(d)
			}
		}
		if m := reRFC3339.FindString(txt); m != "" {
			if d, at := parseTimestamp(m, now); d > 0 {
				return d, at
			}
		}
	}
	return 0, time.Time{}
}

func parseTimestamp(raw string, now time.Time) (time.Duration, time.Time) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, raw); err == nil {
			t = t.UTC()
			if d := t.Sub(now); d > 0 {
				return d, t
			}
			return 0, time.Time{}
		}
	}
	return 0, time.Time{}
}

func parseHumanDuration(raw string) time.Duration {
	normalized := strings.ToLower(strings.ReplaceAll(raw, " ", ""))
	replacer := strings.NewReplacer(
		"hours", "h", "hour", "h", "hrs", "h", "hr", "h",
		"minutes", "m", "minute", "m", "mins", "m", "min", "m",
		"seconds", "s", "second", "s", "secs", "s", "sec", "s",
	)
	normalized = replacer.Replace(normalized)
	d, err := time.ParseDuration(normalized)
	if err != nil || d <= 0 {
		return 0
	}
	return d
}

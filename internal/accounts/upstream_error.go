package accounts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
)

type UpstreamKind string

const (
	KindQuotaExhausted     UpstreamKind = "QUOTA_EXHAUSTED"
	KindValidationRequired UpstreamKind = "VALIDATION_REQUIRED"
	KindInvalidGrant       UpstreamKind = "invalid_grant"
	KindTOSViolation       UpstreamKind = "TOS_VIOLATION"
	KindSchema             UpstreamKind = "SCHEMA_ERROR"
	KindForbidden          UpstreamKind = "GENERIC_403"
	KindClientError        UpstreamKind = "CLIENT_ERROR"
	KindServer             UpstreamKind = "SERVER_ERROR"
	KindTransport          UpstreamKind = "TRANSPORT"
	KindLocalDeadline      UpstreamKind = "LOCAL_DEADLINE"
	KindAuth               UpstreamKind = "AUTH_FAILED"
)

type UpstreamError struct {
	Kind          UpstreamKind
	Status        int
	Retryable     bool
	Exhausted     bool
	RetryAfter    time.Duration
	ResetAt       time.Time
	ValidationURL string
}

func (e *UpstreamError) Error() string {
	if e == nil {
		return "upstream error"
	}
	return "upstream: " + string(e.Kind)
}

type structuredErrorObject struct {
	Status  string `json:"status"`
	Details []struct {
		Reason   string            `json:"reason"`
		Metadata map[string]string `json:"metadata"`
		Links    []struct {
			URL string `json:"url"`
		} `json:"links"`
	} `json:"details"`
}

type structuredErrorBody struct {
	Error json.RawMessage `json:"error"`
}

func classifyStructuredError(body []byte) (UpstreamKind, string) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return "", ""
	}
	if trimmed[0] == '[' {
		var arr []json.RawMessage
		if json.Unmarshal(trimmed, &arr) == nil && len(arr) == 1 {
			return classifyStructuredError(arr[0])
		}
		return "", ""
	}
	var parsed structuredErrorBody
	if json.Unmarshal(trimmed, &parsed) != nil || len(bytes.TrimSpace(parsed.Error)) == 0 {
		return "", ""
	}
	checkToken := func(raw string) UpstreamKind {
		switch strings.ToUpper(strings.TrimSpace(raw)) {
		case "QUOTA_EXHAUSTED":
			return KindQuotaExhausted
		case "VALIDATION_REQUIRED":
			return KindValidationRequired
		case "TOS_VIOLATION":
			return KindTOSViolation
		case "INVALID_GRANT":
			return KindInvalidGrant
		default:
			return ""
		}
	}
	var errStr string
	if json.Unmarshal(parsed.Error, &errStr) == nil {
		return checkToken(errStr), ""
	}
	var obj structuredErrorObject
	if json.Unmarshal(parsed.Error, &obj) != nil {
		return "", ""
	}
	var matched UpstreamKind
	var validationURL string
	if k := checkToken(obj.Status); k != "" {
		matched = k
	}
	for _, detail := range obj.Details {
		if matched == "" {
			if k := checkToken(detail.Reason); k != "" {
				matched = k
			}
		}
		if validationURL == "" {
			for _, key := range []string{"validation_url", "validationUrl", "url"} {
				if u := strings.TrimSpace(detail.Metadata[key]); u != "" {
					validationURL = u
					break
				}
			}
		}
		if validationURL == "" {
			for _, link := range detail.Links {
				if u := strings.TrimSpace(link.URL); u != "" {
					validationURL = u
					break
				}
			}
		}
	}
	if matched != KindValidationRequired {
		validationURL = ""
	}
	return matched, validationURL
}

// Classify applies the documented single-result precedence and never includes
// upstream response text in the returned error.
func Classify(status int, body []byte, callErr error, schemaOK bool) *UpstreamError {
	if status >= 200 && status < 300 {
		if callErr != nil {
			if errors.Is(callErr, context.DeadlineExceeded) {
				return &UpstreamError{Kind: KindLocalDeadline, Status: status, Retryable: true}
			}
			return &UpstreamError{Kind: KindTransport, Status: status, Retryable: true}
		}
		if !schemaOK {
			return &UpstreamError{Kind: KindSchema, Status: status}
		}
		return nil
	}

	kind, validationURL := classifyStructuredError(body)
	if status == http.StatusTooManyRequests {
		return &UpstreamError{
			Kind:      KindQuotaExhausted,
			Status:    status,
			Exhausted: kind == KindQuotaExhausted,
		}
	}
	if kind != "" {
		return &UpstreamError{
			Kind:          kind,
			Status:        status,
			Exhausted:     kind == KindQuotaExhausted,
			ValidationURL: validationURL,
		}
	}
	if status == http.StatusForbidden {
		return &UpstreamError{Kind: KindForbidden, Status: status}
	}
	if status >= 500 {
		return &UpstreamError{Kind: KindServer, Status: status, Retryable: true}
	}
	if callErr != nil {
		if errors.Is(callErr, context.DeadlineExceeded) {
			return &UpstreamError{Kind: KindLocalDeadline, Status: status, Retryable: true}
		}
		return &UpstreamError{Kind: KindTransport, Status: status, Retryable: true}
	}
	if status == http.StatusUnauthorized {
		return &UpstreamError{Kind: KindAuth, Status: status}
	}
	if status >= 400 {
		return &UpstreamError{Kind: KindClientError, Status: status, Retryable: false}
	}
	return nil
}

var _ error = (*UpstreamError)(nil)
var _ = ErrUnavailable

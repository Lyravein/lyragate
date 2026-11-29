// Package upstream provides the pinned-host Cloud Code client and classifies
// upstream failures without exposing response bodies or credentials.
package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"lyragate/internal/accounts"
	"lyragate/internal/config"
)

type Client struct {
	http             *http.Client
	base             string
	userAgent        string
	pinnedHost       string
	firstByteTimeout time.Duration
	sseIdleTimeout   time.Duration
}

func New(cfg config.Config, transport http.RoundTripper) *Client {
	if transport == nil {
		transport = http.DefaultTransport
	}
	ua := cfg.UpstreamUserAgent
	if ua == "" {
		ua = config.DefaultUpstreamUserAgent
	}
	return &Client{
		http:             &http.Client{Transport: transport},
		base:             "https://" + config.UpstreamHost,
		pinnedHost:       config.UpstreamHost,
		userAgent:        ua,
		firstByteTimeout: config.FirstByteTimeout,
		sseIdleTimeout:   config.SSEIdleTimeout,
	}
}

func (c *Client) effectiveFirstByteTimeout() time.Duration {
	if c != nil && c.firstByteTimeout > 0 {
		return c.firstByteTimeout
	}
	return config.FirstByteTimeout
}

func (c *Client) effectiveSSEIdleTimeout() time.Duration {
	if c != nil && c.sseIdleTimeout > 0 {
		return c.sseIdleTimeout
	}
	return config.SSEIdleTimeout
}

// SetTimeoutsForTest overrides first-byte and SSE idle timeouts in tests.
func (c *Client) SetTimeoutsForTest(firstByte, sseIdle time.Duration) {
	if firstByte > 0 {
		c.firstByteTimeout = firstByte
	}
	if sseIdle > 0 {
		c.sseIdleTimeout = sseIdle
	}
}

func (c *Client) Host() string { return c.pinnedHost }

// NewForTest swaps the transport while retaining the production pinned host.
func NewForTest(cfg config.Config, transport http.RoundTripper) *Client { return New(cfg, transport) }

func (c *Client) SetBaseForTest(base string) error {
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "http" || u.Host == "" {
		return errors.New("upstream: invalid test base")
	}
	c.base = strings.TrimRight(base, "/")
	return nil
}

type Envelope struct {
	Project   string          `json:"project"`
	RequestID string          `json:"requestId"`
	Model     string          `json:"model"`
	Request   json.RawMessage `json:"request"`
	UserAgent string          `json:"userAgent"`
}

type Response struct {
	Status int
	Header http.Header
	Body   []byte
}

func (c *Client) Call(ctx context.Context, endpoint string, token string, payload any, stream bool) (Response, error) {
	if c == nil || c.http == nil || token == "" || !validEndpoint(endpoint) {
		return Response{}, errors.New("upstream: invalid request")
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return Response{}, errors.New("upstream: request encoding failed")
	}
	timeout := config.NonStreamTimeout
	if stream {
		timeout = config.StreamTotalTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	reqCtx, cancelReq := context.WithCancel(ctx)
	defer cancelReq()
	var firstByteTimedOut atomic.Bool
	fbTimer := time.AfterFunc(c.effectiveFirstByteTimeout(), func() {
		firstByteTimedOut.Store(true)
		cancelReq()
	})
	defer fbTimer.Stop()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.base+endpoint, bytes.NewReader(body))
	if err != nil {
		return Response{}, errors.New("upstream: request failed")
	}
	c.applyHeaders(req, endpoint, token)
	resp, err := c.http.Do(req)
	if err != nil {
		if firstByteTimedOut.Load() {
			err = context.DeadlineExceeded
		}
		return Response{}, accounts.Classify(0, nil, err, true)
	}
	defer resp.Body.Close()
	fbReader := &firstByteReader{r: resp.Body, timer: fbTimer}
	data, err := io.ReadAll(io.LimitReader(fbReader, config.MaxAPIRequestBytes+1))
	if err != nil {
		if firstByteTimedOut.Load() {
			err = context.DeadlineExceeded
		}
		return Response{}, accounts.Classify(resp.StatusCode, nil, err, true)
	}
	if int64(len(data)) > config.MaxAPIRequestBytes {
		return Response{}, accounts.Classify(resp.StatusCode, nil, nil, false)
	}
	classErr := accounts.Classify(resp.StatusCode, data, nil, json.Valid(data))
	if classErr != nil {
		if classErr.Kind == accounts.KindQuotaExhausted {
			classErr.RetryAfter, classErr.ResetAt = ParseRetryHint(resp.Header, data, time.Now().UTC())
		}
		return Response{Status: resp.StatusCode, Header: resp.Header.Clone(), Body: data}, classErr
	}
	return Response{Status: resp.StatusCode, Header: resp.Header.Clone(), Body: data}, nil
}

func (c *Client) Validate(ctx context.Context, endpoint, token string, payload any) (Response, error) {
	return c.Call(ctx, endpoint, token, payload, false)
}

// CallStream opens a streaming POST request to upstream. On non-2xx responses,
// it reads and classifies the error body (including 429 retry hints) and
// closes the body before returning. On 2xx, the caller owns the returned
// ReadCloser.
func (c *Client) CallStream(ctx context.Context, endpoint, token string, payload any) (io.ReadCloser, http.Header, error) {
	endpoint = ensureSSEQuery(endpoint)
	if c == nil || c.http == nil || token == "" || !validEndpoint(endpoint) {
		return nil, nil, errors.New("upstream: invalid request")
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, nil, errors.New("upstream: request encoding failed")
	}
	ctx, cancel := context.WithTimeout(ctx, config.StreamTotalTimeout)
	reqCtx, cancelReq := context.WithCancel(ctx)
	var firstByteTimedOut atomic.Bool
	fbTimer := time.AfterFunc(c.effectiveFirstByteTimeout(), func() {
		firstByteTimedOut.Store(true)
		cancelReq()
	})
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.base+endpoint, bytes.NewReader(body))
	if err != nil {
		fbTimer.Stop()
		cancelReq()
		cancel()
		return nil, nil, errors.New("upstream: request failed")
	}
	c.applyHeaders(req, endpoint, token)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := c.http.Do(req)
	if err != nil {
		fbTimer.Stop()
		cancelReq()
		cancel()
		if firstByteTimedOut.Load() {
			err = context.DeadlineExceeded
		}
		return nil, nil, accounts.Classify(0, nil, err, true)
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		defer cancel()
		defer cancelReq()
		defer fbTimer.Stop()
		fbReader := &firstByteReader{r: resp.Body, timer: fbTimer}
		data, readErr := io.ReadAll(io.LimitReader(fbReader, config.MaxAPIRequestBytes+1))
		if readErr != nil {
			if firstByteTimedOut.Load() {
				readErr = context.DeadlineExceeded
			}
			return nil, nil, accounts.Classify(resp.StatusCode, nil, readErr, true)
		}
		if int64(len(data)) > config.MaxAPIRequestBytes {
			return nil, nil, accounts.Classify(resp.StatusCode, nil, nil, false)
		}
		classErr := accounts.Classify(resp.StatusCode, data, nil, json.Valid(data))
		if classErr != nil {
			if classErr.Kind == accounts.KindQuotaExhausted {
				classErr.RetryAfter, classErr.ResetAt = ParseRetryHint(resp.Header, data, time.Now().UTC())
			}
			return nil, nil, classErr
		}
		return nil, nil, accounts.Classify(resp.StatusCode, data, nil, false)
	}
	return &timedStreamReadCloser{
		rc:          resp.Body,
		cancel:      func() { fbTimer.Stop(); cancelReq(); cancel() },
		cancelReq:   cancelReq,
		fbTimer:     fbTimer,
		fbTimedOut:  &firstByteTimedOut,
		idleTimeout: c.effectiveSSEIdleTimeout(),
	}, resp.Header.Clone(), nil
}

type firstByteReader struct {
	r     io.Reader
	timer *time.Timer
	seen  bool
}

func (f *firstByteReader) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	if !f.seen && (n > 0 || err != nil) {
		f.seen = true
		if f.timer != nil {
			f.timer.Stop()
		}
	}
	return n, err
}

type timedStreamReadCloser struct {
	rc          io.ReadCloser
	cancel      context.CancelFunc
	cancelReq   context.CancelFunc
	fbTimer     *time.Timer
	fbTimedOut  *atomic.Bool
	idleTimeout time.Duration
	seenFirst   bool
}

func (t *timedStreamReadCloser) Read(p []byte) (int, error) {
	var idleTimedOut atomic.Bool
	var idleTimer *time.Timer
	if t.seenFirst && t.idleTimeout > 0 {
		idleTimer = time.AfterFunc(t.idleTimeout, func() {
			idleTimedOut.Store(true)
			t.cancelReq()
		})
	}
	n, err := t.rc.Read(p)
	if idleTimer != nil {
		idleTimer.Stop()
	}
	if !t.seenFirst && (n > 0 || err != nil) {
		t.seenFirst = true
		if t.fbTimer != nil {
			t.fbTimer.Stop()
		}
	}
	if err != nil {
		if (t.fbTimedOut != nil && t.fbTimedOut.Load()) || idleTimedOut.Load() {
			return n, context.DeadlineExceeded
		}
	}
	return n, err
}

func (t *timedStreamReadCloser) Close() error {
	err := t.rc.Close()
	t.cancel()
	return err
}

func (c *Client) URL(endpoint string) string { return c.base + endpoint }

func (c *Client) IsPinnedURL(value string) bool {
	u, err := url.Parse(value)
	return err == nil && u.Hostname() == c.pinnedHost && strings.EqualFold(u.Scheme, "https")
}

func (c *Client) applyHeaders(req *http.Request, endpoint, token string) {
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", c.userAgent)
	if isGenerateEndpoint(endpoint) {
		req.Header.Set("Client-Metadata", config.GenerateClientMetadata)
		req.Header.Set("x-request-source", config.GenerateRequestSource)
	}
}

func endpointPath(endpoint string) string {
	path, _, _ := strings.Cut(endpoint, "?")
	return path
}

func ensureSSEQuery(endpoint string) string {
	path, query, hasQuery := strings.Cut(endpoint, "?")
	if path != "/v1internal:streamGenerateContent" {
		return endpoint
	}
	if !hasQuery || query == "" {
		return path + "?alt=sse"
	}
	values, err := url.ParseQuery(query)
	if err != nil {
		return endpoint
	}
	if !values.Has("alt") {
		values.Set("alt", "sse")
		return path + "?" + values.Encode()
	}
	return endpoint
}

func isGenerateEndpoint(endpoint string) bool {
	path := endpointPath(endpoint)
	return path == "/v1internal:generateContent" || path == "/v1internal:streamGenerateContent"
}

func validEndpoint(endpoint string) bool {
	path := endpointPath(endpoint)
	return strings.HasPrefix(path, "/v1internal:")
}

// ParseAgentRequestID extracts trajectory_id and last_step_index from a
// deterministic agent/<konv>/<ts>/<traj>/<step> request ID.
func ParseAgentRequestID(requestID string) (trajectoryID string, lastStepIndex int, ok bool) {
	parts := strings.Split(requestID, "/")
	if len(parts) != 5 || parts[0] != "agent" {
		return "", 0, false
	}
	if parts[1] == "" || parts[3] == "" {
		return "", 0, false
	}
	if _, err := strconv.ParseInt(parts[2], 10, 64); err != nil {
		return "", 0, false
	}
	step, err := strconv.Atoi(parts[4])
	if err != nil || step < 1 {
		return "", 0, false
	}
	return parts[3], step - 1, true
}

func GenerateEnvelope(project, requestID, model string, request json.RawMessage, sessionID string) (Envelope, error) {
	model = strings.TrimSpace(model)
	if project == "" || requestID == "" || model == "" || sessionID == "" || !json.Valid(request) {
		return Envelope{}, fmt.Errorf("upstream: invalid envelope")
	}
	var reqObj map[string]json.RawMessage
	if err := json.Unmarshal(request, &reqObj); err != nil || reqObj == nil {
		return Envelope{}, fmt.Errorf("upstream: invalid envelope")
	}
	delete(reqObj, "model")
	sessJSON, err := json.Marshal(sessionID)
	if err != nil {
		return Envelope{}, fmt.Errorf("upstream: invalid envelope")
	}
	reqObj["sessionId"] = sessJSON
	if traj, stepIdx, ok := ParseAgentRequestID(requestID); ok {
		labels := map[string]string{
			"trajectory_id":   traj,
			"last_step_index": strconv.Itoa(stepIdx),
		}
		if existingRaw, hasLabels := reqObj["labels"]; hasLabels {
			var existing map[string]string
			if json.Unmarshal(existingRaw, &existing) == nil && existing != nil {
				for k, v := range existing {
					if _, reserved := labels[k]; !reserved {
						labels[k] = v
					}
				}
			}
		}
		labelsJSON, err := json.Marshal(labels)
		if err != nil {
			return Envelope{}, fmt.Errorf("upstream: invalid envelope")
		}
		reqObj["labels"] = labelsJSON
	}
	updatedReq, err := json.Marshal(reqObj)
	if err != nil {
		return Envelope{}, fmt.Errorf("upstream: invalid envelope")
	}
	return Envelope{Project: project, RequestID: requestID, Model: model, Request: updatedReq, UserAgent: config.EnvelopeUserAgent}, nil
}

func ValidateLoadBody() map[string]any {
	return map[string]any{"metadata": map[string]string{"ideType": "ANTIGRAVITY", "platform": "PLATFORM_UNSPECIFIED", "pluginType": "GEMINI"}}
}

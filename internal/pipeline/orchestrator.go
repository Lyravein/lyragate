package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"lyragate/internal/accounts"
	"lyragate/internal/breaker"
	"lyragate/internal/config"
	"lyragate/internal/pacing"
	"lyragate/internal/quota"
	"lyragate/internal/refresher"
	"lyragate/internal/stops"
	"lyragate/internal/translate"
	"lyragate/internal/upstream"
	"lyragate/internal/variants"
)

var (
	ErrNoActiveAccount = errors.New("pipeline: no active account available for family")
	ErrStreamDead      = errors.New("pipeline: upstream stream died before finishReason")
)

// GatewayError is a structured local or upstream-derived error returned by
// Orchestrator.Execute.
type GatewayError struct {
	HTTPStatus    int
	Message       string
	Retryable     bool
	RetryAfter    time.Duration
	ValidationURL string
	Cause         error
}

func (e *GatewayError) Error() string {
	if e == nil {
		return "gateway error"
	}
	if e.Message != "" {
		return e.Message
	}
	if e.Cause != nil {
		return e.Cause.Error()
	}
	return "gateway error"
}

func (e *GatewayError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// ExecuteResult is returned by Orchestrator.Execute for non-streaming calls.
type ExecuteResult struct {
	AccountID    string
	SessionID    string
	Body         []byte
	StreamStatus translate.Status
}

// StreamSink receives translated OpenAI SSE chunks during a streaming call.
type StreamSink interface {
	WriteChunk(data []byte) error
	WriteDone() error
	Abort(err error)
}

// Orchestrator wires stops, breaker, quota, pacing, dedup, refresher, upstream,
// variants, and translate into the full Section 6 request path.
type Orchestrator struct {
	Registry       *accounts.Registry
	Stops          *stops.Controller
	Breaker        *breaker.Controller
	Quotas         map[string]*quota.Controller // keyed by accountID
	QuotaFor       func(accountID string) *quota.Controller
	Pacing         *pacing.Gate
	Dedup          *pacing.DedupGuard
	Refresher      *refresher.Refresher
	Upstream       *upstream.Client
	Resolver       variants.Resolver
	Sessions       *SessionTracker
	Clock          func() time.Time
	Endpoint       string // defaults to /v1internal:generateContent (or streamGenerateContent)
	RegisterSecret func(secrets ...string)
	SeamlessSwitch bool
	SwitchStore    SwitchPersist
	ModelLocks     *ModelLockRegistry
	Activity       *slog.Logger

	switchMu     sync.Mutex
	switchLoaded bool
	demotedAt    map[string]map[string]time.Time
}

func (o *Orchestrator) now() time.Time {
	if o.Clock != nil {
		return o.Clock()
	}
	return time.Now().UTC()
}

// Execute runs the full Section 6 orchestration for one non-streaming or
// streaming request. When sink is non-nil and req.Stream is true, chunks are
// streamed to sink without retrying after any byte has been flushed.
func (o *Orchestrator) Execute(ctx context.Context, rawBody []byte, sink StreamSink) (ExecuteResult, error) {
	// 1. Prepare (translate + thinking variant).
	prepared, err := Prepare(rawBody, o.Resolver)
	if err != nil {
		return ExecuteResult{}, &GatewayError{HTTPStatus: http.StatusBadRequest, Message: err.Error(), Cause: err}
	}
	dedupKey, _ := pacing.CanonicalHash(rawBody)

	// Select active account for family.
	accountID, projectID, err := o.selectAccount(prepared.QuotaFamily)
	if err != nil {
		return ExecuteResult{}, err
	}

	maxAttempts := 1
	if o.SeamlessSwitch {
		maxAttempts += config.SwitchMaxRedispatch
	}
	for attempt := 0; attempt < maxAttempts; attempt++ {
		res, sw, err := o.executeAttempt(ctx, rawBody, prepared, dedupKey, accountID, projectID, attempt, sink)
		if err != nil {
			return res, err
		}
		if sw == nil {
			return res, nil
		}
		nextID, nextProject, retryAfter, switched := o.trySeamlessSwitch(prepared.QuotaFamily, accountID, sw.uerr, sw.qctl)
		if !switched {
			if sw.uerr != nil {
				return ExecuteResult{}, o.finishQuotaExhausted(dedupKey, sw.uerr, retryAfter)
			}
			if o.Dedup != nil && dedupKey != "" && sw.preflight != nil {
				if ttl := o.Dedup.PromoteQuota(dedupKey, sw.preflight.RetryAfter); ttl > sw.preflight.RetryAfter {
					sw.preflight.RetryAfter = ttl
				}
			}
			return ExecuteResult{}, sw.preflight
		}
		accountID, projectID = nextID, nextProject
	}
	return ExecuteResult{}, &GatewayError{HTTPStatus: http.StatusTooManyRequests}
}

func (o *Orchestrator) checkModelLock(accountID string, prepared *Prepared) error {
	if o.ModelLocks == nil || prepared == nil {
		return nil
	}
	if !o.ModelLocks.IsLocked(accountID, prepared.UpstreamModel) && !o.ModelLocks.IsLocked(accountID, prepared.Model) {
		return nil
	}
	if o.Activity != nil {
		o.Activity.Info(
			"model_locked_refusal",
			"account_id", accountID,
			"model", prepared.UpstreamModel,
			"family", prepared.QuotaFamily,
		)
	}
	return &GatewayError{
		HTTPStatus: http.StatusForbidden,
		Message:    fmt.Sprintf("model %s tidak tersedia di plan akun aktif (%s)", prepared.UpstreamModel, accountID),
		Retryable:  false,
	}
}

func (o *Orchestrator) executeAttempt(
	ctx context.Context,
	rawBody []byte,
	prepared *Prepared,
	dedupKey string,
	accountID string,
	projectID string,
	attempt int,
	sink StreamSink,
) (ExecuteResult, *switchCandidateError, error) {
	if err := o.checkModelLock(accountID, prepared); err != nil {
		return ExecuteResult{}, nil, err
	}
	// 2. Stops check FIRST (kill switch > global pause > account park/tos_blocked > 5xx cooldown).
	if o.Stops != nil {
		if err := o.Stops.CheckGenerate(accountID); err != nil {
			if attempt > 0 && o.Dedup != nil {
				o.Dedup.ClearNonQuota(dedupKey)
			}
			var serr *stops.StopError
			if errors.As(err, &serr) {
				return ExecuteResult{}, nil, &GatewayError{
					HTTPStatus:    serr.HTTPStatus,
					Message:       serr.Error(),
					Retryable:     serr.Retryable,
					RetryAfter:    serr.RetryAfter,
					ValidationURL: serr.ValidationURL,
					Cause:         serr,
				}
			}
			return ExecuteResult{}, nil, &GatewayError{HTTPStatus: http.StatusServiceUnavailable, Cause: err}
		}
	}

	// 3. Breaker check (agent loop + transport breaker; counters update only at dispatch).
	if o.Breaker != nil {
		if err := o.Breaker.Check(); err != nil {
			if attempt > 0 && o.Dedup != nil {
				o.Dedup.ClearNonQuota(dedupKey)
			}
			return ExecuteResult{}, nil, breakerGatewayError(err)
		}
	}

	// 4. Quota Admit + on-demand freshness polling (also recovers Unavailable / stale).
	qctl, sw, quotaErr := o.admitQuota(accountID, prepared.QuotaFamily, dedupKey, attempt)
	if quotaErr != nil {
		return ExecuteResult{}, nil, quotaErr
	}
	if sw != nil {
		return ExecuteResult{}, sw, nil
	}

	// 5. Dedup check before entering pacing queue (fast local reject).
	if attempt == 0 && o.Dedup != nil && dedupKey != "" {
		if err := o.Dedup.Check(dedupKey); err != nil {
			var derr *pacing.DedupError
			if errors.As(err, &derr) {
				return ExecuteResult{}, nil, &GatewayError{
					HTTPStatus: http.StatusTooManyRequests,
					Message:    derr.Error(),
					Retryable:  false,
					RetryAfter: derr.RetryAfter,
					Cause:      derr,
				}
			}
		}
	}

	// 6. Pacing gate (queue cap 5, 120s wait, 1.5s + jitter, 20 RPM / burst 30).
	if o.Pacing != nil {
		rel, err := o.Pacing.AcquireGenerate(ctx, accountID, prepared.QuotaFamily)
		if err != nil {
			if attempt > 0 && o.Dedup != nil {
				o.Dedup.ClearNonQuota(dedupKey)
			}
			var perr *pacing.Error
			if errors.As(err, &perr) {
				return ExecuteResult{}, nil, &GatewayError{
					HTTPStatus: http.StatusTooManyRequests,
					Message:    perr.Error(),
					Retryable:  perr.Retryable,
					RetryAfter: o.clampRetryAfter(dedupKey, perr.RetryAfter),
					Cause:      perr,
				}
			}
			return ExecuteResult{}, nil, &GatewayError{HTTPStatus: http.StatusRequestTimeout, Cause: err}
		}
		defer rel()
	}

	// 7. Register dedup dispatch marker (only becomes blocking if result is 429/QUOTA_EXHAUSTED).
	if attempt == 0 && o.Dedup != nil && dedupKey != "" {
		if err := o.Dedup.RegisterDispatch(dedupKey); err != nil {
			var derr *pacing.DedupError
			if errors.As(err, &derr) {
				return ExecuteResult{}, nil, &GatewayError{
					HTTPStatus: http.StatusTooManyRequests,
					Message:    derr.Error(),
					Retryable:  false,
					RetryAfter: derr.RetryAfter,
					Cause:      derr,
				}
			}
		}
	}

	// 8. Lazy token refresh at dispatch time.
	token, err := o.tokenForDispatch(ctx, accountID)
	if err != nil {
		if o.Dedup != nil {
			o.Dedup.ClearNonQuota(dedupKey)
		}
		var uerr *accounts.UpstreamError
		if errors.As(err, &uerr) && uerr.Kind == accounts.KindInvalidGrant && o.Stops != nil {
			if o.RegisterSecret != nil && uerr.ValidationURL != "" {
				o.RegisterSecret(uerr.ValidationURL)
			}
			_, _ = o.Stops.RecordUpstreamError(accountID, prepared.UpstreamModel, true, uerr, uerr.ValidationURL)
		}
		return ExecuteResult{}, nil, &GatewayError{HTTPStatus: http.StatusBadRequest, Message: err.Error(), Cause: err}
	}

	// 8.5. Record agent-loop breaker signal only once per incoming request.
	if attempt == 0 && o.Breaker != nil {
		sig := breaker.ExtractCallSignal(rawBody)
		if err := o.Breaker.BeforeDispatch(sig); err != nil {
			if o.Dedup != nil {
				o.Dedup.ClearNonQuota(dedupKey)
			}
			return ExecuteResult{}, nil, breakerGatewayError(err)
		}
	}

	// 9. Build upstream envelope with per-conversation numeric sessionId and IDE requestId/labels.
	scope := accountID + ":" + prepared.QuotaFamily
	meta := deterministicSessionMeta(scope, rawBody)
	if o.Sessions != nil {
		meta = o.Sessions.SessionMeta(scope, rawBody)
	}
	sessionID := meta.ID
	lastStepIndex := computeLastStepIndex(prepared.Body)
	requestID := formatAgentRequestID(meta.CascadeID, o.now().UnixMilli(), meta.TrajectoryID, lastStepIndex)
	env, err := upstream.GenerateEnvelope(projectID, requestID, prepared.UpstreamModel, prepared.Body, sessionID)
	if err != nil {
		if o.Dedup != nil {
			o.Dedup.ClearNonQuota(dedupKey)
		}
		return ExecuteResult{}, nil, &GatewayError{HTTPStatus: http.StatusInternalServerError, Cause: err}
	}

	if prepared.Stream && sink != nil {
		return o.executeStream(ctx, accountID, prepared, env, sessionID, token, dedupKey, qctl, attempt, sink)
	}
	return o.executeNonStream(ctx, accountID, prepared, env, sessionID, token, dedupKey, qctl, attempt)
}

func (o *Orchestrator) executeNonStream(
	ctx context.Context,
	accountID string,
	prepared *Prepared,
	env upstream.Envelope,
	sessionID string,
	token, dedupKey string,
	qctl *quota.Controller,
	attempt int,
) (ExecuteResult, *switchCandidateError, error) {
	endpoint := o.Endpoint
	if endpoint == "" {
		endpoint = "/v1internal:generateContent"
	}
	resp, err := o.Upstream.Call(ctx, endpoint, token, env, false)
	if err != nil {
		if uerr, ok := o.canSwitchOnError(attempt, err); ok {
			return ExecuteResult{}, &switchCandidateError{uerr: uerr, qctl: qctl}, nil
		}
		return ExecuteResult{}, nil, o.handleUpstreamError(accountID, prepared, dedupKey, qctl, err)
	}

	translated, err := translate.TranslateResponse(resp.Body, prepared.Model)
	if err != nil {
		if o.Dedup != nil {
			o.Dedup.ClearNonQuota(dedupKey)
		}
		schemaErr := &accounts.UpstreamError{Kind: accounts.KindSchema, Status: resp.Status}
		if o.Stops != nil {
			_, _ = o.Stops.RecordUpstreamError(accountID, prepared.UpstreamModel, true, schemaErr, "")
		}
		if o.Breaker != nil {
			o.Breaker.RecordUpstreamFailure(prepared.UpstreamModel, accounts.KindSchema)
		}
		return ExecuteResult{}, nil, &GatewayError{HTTPStatus: http.StatusBadGateway, Message: err.Error(), Cause: err}
	}

	if o.Dedup != nil {
		o.Dedup.ClearNonQuota(dedupKey)
	}
	if o.Stops != nil {
		o.Stops.RecordSuccess(accountID, prepared.UpstreamModel)
	}
	if o.Breaker != nil {
		o.Breaker.RecordSuccess()
		if pattern := extractToolPattern(translated); pattern != "" {
			_ = o.Breaker.RecordToolPattern(pattern)
		} else {
			_ = o.Breaker.RecordToolPattern("")
		}
	}
	if o.Registry != nil {
		_ = o.Registry.RecordUsage(accountID, o.now(), 0, 0)
	}
	return ExecuteResult{
		AccountID: accountID,
		SessionID: sessionID,
		Body:      translated,
	}, nil, nil
}

func (o *Orchestrator) executeStream(
	ctx context.Context,
	accountID string,
	prepared *Prepared,
	env upstream.Envelope,
	sessionID string,
	token, dedupKey string,
	qctl *quota.Controller,
	attempt int,
	sink StreamSink,
) (ExecuteResult, *switchCandidateError, error) {
	endpoint := o.Endpoint
	if endpoint == "" {
		endpoint = "/v1internal:streamGenerateContent?alt=sse"
	}
	rc, _, err := o.Upstream.CallStream(ctx, endpoint, token, env)
	if err != nil {
		if uerr, ok := o.canSwitchOnError(attempt, err); ok {
			return ExecuteResult{}, &switchCandidateError{uerr: uerr, qctl: qctl}, nil
		}
		return ExecuteResult{}, nil, o.handleUpstreamError(accountID, prepared, dedupKey, qctl, err)
	}
	defer rc.Close()

	parser := translate.NewStreamParser(rc, prepared.Model, newRequestID(), o.now().Unix())
	flushedAny := false
	var toolAcc streamToolAccumulator
	for {
		chunk, err := parser.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			if o.Dedup != nil {
				o.Dedup.ClearNonQuota(dedupKey)
			}
			if errors.Is(err, context.DeadlineExceeded) {
				if o.Breaker != nil {
					o.Breaker.RecordLocalDeadline()
				}
				if flushedAny {
					sink.Abort(ErrStreamDead)
					return ExecuteResult{AccountID: accountID, SessionID: sessionID, StreamStatus: translate.StatusDead}, nil, ErrStreamDead
				}
				return ExecuteResult{}, nil, &GatewayError{
					HTTPStatus: http.StatusGatewayTimeout,
					Message:    "upstream: LOCAL_DEADLINE",
					Retryable:  true,
					Cause:      err,
				}
			}
			if errors.Is(err, translate.ErrStreamSchema) {
				schemaErr := &accounts.UpstreamError{Kind: accounts.KindSchema, Status: http.StatusOK}
				if o.Stops != nil {
					out, _ := o.Stops.RecordUpstreamError(accountID, prepared.UpstreamModel, true, schemaErr, "")
					if out.FeedModelHealth && o.Breaker != nil {
						o.Breaker.RecordUpstreamFailure(prepared.UpstreamModel, accounts.KindSchema)
					}
				} else if o.Breaker != nil {
					o.Breaker.RecordUpstreamFailure(prepared.UpstreamModel, accounts.KindSchema)
				}
			}
			if flushedAny {
				sink.Abort(ErrStreamDead)
			}
			return ExecuteResult{AccountID: accountID, SessionID: sessionID, StreamStatus: translate.StatusDead}, nil, ErrStreamDead
		}
		toolAcc.consume(chunk.Data)
		if err := sink.WriteChunk(chunk.Data); err != nil {
			if o.Dedup != nil {
				o.Dedup.ClearNonQuota(dedupKey)
			}
			sink.Abort(err)
			return ExecuteResult{AccountID: accountID, SessionID: sessionID, StreamStatus: translate.StatusDead}, nil, err
		}
		flushedAny = true
	}

	if parser.Status != translate.StatusCompleted {
		if o.Dedup != nil {
			o.Dedup.ClearNonQuota(dedupKey)
		}
		if flushedAny {
			sink.Abort(ErrStreamDead)
		}
		return ExecuteResult{AccountID: accountID, SessionID: sessionID, StreamStatus: translate.StatusDead}, nil, ErrStreamDead
	}

	if err := sink.WriteDone(); err != nil {
		return ExecuteResult{AccountID: accountID, SessionID: sessionID, StreamStatus: translate.StatusDead}, nil, err
	}
	if o.Dedup != nil {
		o.Dedup.ClearNonQuota(dedupKey)
	}
	if o.Stops != nil {
		o.Stops.RecordSuccess(accountID, prepared.UpstreamModel)
	}
	if o.Breaker != nil {
		o.Breaker.RecordSuccess()
		_ = o.Breaker.RecordToolPattern(toolAcc.pattern())
	}
	if o.Registry != nil {
		_ = o.Registry.RecordUsage(accountID, o.now(), 0, 0)
	}
	return ExecuteResult{AccountID: accountID, SessionID: sessionID, StreamStatus: translate.StatusCompleted}, nil, nil
}

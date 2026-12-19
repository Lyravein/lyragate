package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"lyragate/internal/accounts"
	"lyragate/internal/catalog"
	"lyragate/internal/config"
	"lyragate/internal/gwlog"
	"lyragate/internal/pacing"
	"lyragate/internal/pipeline"
	"lyragate/internal/quota"
	"lyragate/internal/refresher"
	"lyragate/internal/stops"
	"lyragate/internal/thinking"
	"lyragate/internal/upstream"
	"lyragate/internal/validate"
	"lyragate/internal/variants"
)

func newUserInfoEmailFunc(httpClient *http.Client, endpoint string, killActive func() bool) func(context.Context, string) (string, error) {
	return func(ctx context.Context, accessToken string) (string, error) {
		if killActive != nil && killActive() {
			return "", errors.New("userinfo: kill switch active")
		}
		if httpClient == nil || strings.TrimSpace(accessToken) == "" || strings.TrimSpace(endpoint) == "" {
			return "", errors.New("userinfo: unavailable")
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return "", errors.New("userinfo: request failed")
		}
		req.Header.Set("Authorization", "Bearer "+accessToken)
		resp, err := httpClient.Do(req)
		if err != nil {
			return "", errors.New("userinfo: request failed")
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return "", errors.New("userinfo: rejected")
		}
		var payload struct {
			Email string `json:"email"`
		}
		if json.NewDecoder(io.LimitReader(resp.Body, 1_000_001)).Decode(&payload) != nil {
			return "", errors.New("userinfo: invalid response")
		}
		email := strings.TrimSpace(payload.Email)
		if email == "" {
			return "", errors.New("userinfo: email missing")
		}
		return email, nil
	}
}

func selectActiveCatalogAccount(reg *accounts.Registry) (accounts.Account, bool) {
	if reg == nil {
		return accounts.Account{}, false
	}
	snap := reg.Snapshot()
	byID := make(map[string]accounts.Account, len(snap.Accounts))
	for _, a := range snap.Accounts {
		byID[a.ID()] = a
	}
	if id := snap.ActiveByFamily["gemini"]; id != "" {
		if a, ok := byID[id]; ok && a.State() == accounts.Healthy {
			return a, true
		}
	}
	families := make([]string, 0, len(snap.ActiveByFamily))
	for fam := range snap.ActiveByFamily {
		if fam != "gemini" {
			families = append(families, fam)
		}
	}
	sort.Strings(families)
	for _, fam := range families {
		if a, ok := byID[snap.ActiveByFamily[fam]]; ok && a.State() == accounts.Healthy {
			return a, true
		}
	}
	return accounts.Account{}, false
}

func activeCatalogAccountID(reg *accounts.Registry) string {
	if a, ok := selectActiveCatalogAccount(reg); ok {
		return a.ID()
	}
	return ""
}

type catalogMetadataStore struct {
	mu       sync.RWMutex
	meta     map[string]catalog.Metadata
	variants map[string][]variants.Variant
}

func newCatalogMetadataStore() *catalogMetadataStore {
	return &catalogMetadataStore{
		meta:     make(map[string]catalog.Metadata),
		variants: make(map[string][]variants.Variant),
	}
}

func (s *catalogMetadataStore) ModelMetadata(id string) (catalog.Metadata, bool) {
	if s == nil {
		return catalog.Metadata{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	m, ok := s.meta[catalog.Normalize(id)]
	return m, ok
}

func (s *catalogMetadataStore) variantsLookup(catPtr **catalog.Catalog, locked func() bool) func(string) []variants.Variant {
	return func(model string) []variants.Variant {
		key := catalog.Normalize(model)
		if catPtr != nil && *catPtr != nil && (locked == nil || !locked()) {
			if models := (*catPtr).Snapshot(); len(models) > 0 {
				if vs := variantsFromCatalogModels(models, key); len(vs) > 0 {
					return vs
				}
			}
		}
		if s != nil {
			s.mu.RLock()
			vs := s.variants[key]
			s.mu.RUnlock()
			if len(vs) > 0 {
				return vs
			}
		}
		return nil
	}
}

func variantsFromCatalogModels(models []catalog.Model, baseKey string) []variants.Variant {
	present := make(map[string]string, len(models))
	for _, m := range models {
		present[catalog.Normalize(m.ID)] = m.ID
	}
	var out []variants.Variant
	for _, m := range models {
		if catalog.Normalize(m.ID) != baseKey {
			continue
		}
		if len(m.Variants) > 0 {
			for _, v := range m.Variants {
				vid := strings.TrimSpace(v.ID)
				if vid == "" {
					vid = m.ID
				}
				out = append(out, variants.Variant{ID: vid, Level: variants.Level(v.Level), Budget: v.Budget})
			}
			return out
		}
		if len(m.Thinking) > 0 {
			for _, lvl := range thinking.Levels(m.Thinking) {
				target := m.ID
				if suffixed, ok := present[baseKey+"-"+lvl]; ok {
					target = suffixed
				}
				out = append(out, variants.Variant{ID: target, Level: variants.Level(lvl)})
			}
			return out
		}
	}
	for _, lvl := range thinking.CanonicalLevels {
		if suffixed, ok := present[baseKey+"-"+lvl]; ok {
			out = append(out, variants.Variant{ID: suffixed, Level: variants.Level(lvl)})
		}
	}
	return out
}

func newCatalogFetchFunc(reg *accounts.Registry, stopsCtl *stops.Controller, ref *refresher.Refresher, up *upstream.Client, meta *catalogMetadataStore, locks *pipeline.ModelLockRegistry, redactor *gwlog.Redactor) catalog.FetchFunc {
	return func(time.Time) ([]string, error) {
		if up == nil {
			return nil, errors.New("catalog: upstream client unavailable")
		}
		acc, ok := selectActiveCatalogAccount(reg)
		if !ok {
			return nil, errors.New("catalog: no active healthy account")
		}
		if stopsCtl != nil {
			if err := stopsCtl.CheckControl(acc.ID()); err != nil {
				return nil, err
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), config.NonStreamTimeout)
		defer cancel()
		token := acc.Tokens().AccessToken
		if ref != nil {
			var err error
			token, err = ref.BeforeDispatch(ctx, acc.ID())
			if err != nil {
				var uerr *accounts.UpstreamError
				if errors.As(err, &uerr) && uerr.Kind == accounts.KindInvalidGrant && stopsCtl != nil {
					if redactor != nil && uerr.ValidationURL != "" {
						redactor.Register(uerr.ValidationURL)
					}
					_, _ = stopsCtl.RecordUpstreamError(acc.ID(), "", false, uerr, uerr.ValidationURL)
				}
				return nil, err
			}
		}
		payload := map[string]any{}
		if acc.ProjectID() != "" {
			payload["project"] = acc.ProjectID()
		}
		resp, err := up.Call(ctx, "/v1internal:fetchAvailableModels", token, payload, false)
		if err != nil {
			var uerr *accounts.UpstreamError
			if errors.As(err, &uerr) && stopsCtl != nil {
				if redactor != nil && uerr.ValidationURL != "" {
					redactor.Register(uerr.ValidationURL)
				}
				_, _ = stopsCtl.RecordUpstreamError(acc.ID(), "", false, uerr, uerr.ValidationURL)
			}
			return nil, err
		}
		ids, err := parseFetchAvailableModelsWithMeta(resp.Body, meta)
		if err == nil && locks != nil {
			_ = locks.Replace(acc.ID(), pipeline.ParseLockedModels(ids))
		}
		return ids, err
	}
}

type rawModelMetadata struct {
	InputTokenLimit         int64    `json:"inputTokenLimit"`
	MaxInputTokens          int64    `json:"maxInputTokens"`
	OutputTokenLimit        int64    `json:"outputTokenLimit"`
	MaxOutputTokens         int64    `json:"maxOutputTokens"`
	Thinking                []string `json:"thinking"`
	ThinkingLevels          []string `json:"thinkingLevels"`
	SupportedThinkingLevels []string `json:"supportedThinkingLevels"`
	Variants                []struct {
		ID     string `json:"id"`
		Level  string `json:"level"`
		Budget int    `json:"budget"`
	} `json:"variants"`
}

func (m rawModelMetadata) toCatalogMeta() catalog.Metadata {
	inTok := m.InputTokenLimit
	if inTok <= 0 {
		inTok = m.MaxInputTokens
	}
	outTok := m.OutputTokenLimit
	if outTok <= 0 {
		outTok = m.MaxOutputTokens
	}
	var levels []string
	switch {
	case len(m.Thinking) > 0:
		levels = thinking.Levels(m.Thinking)
	case len(m.ThinkingLevels) > 0:
		levels = thinking.Levels(m.ThinkingLevels)
	case len(m.SupportedThinkingLevels) > 0:
		levels = thinking.Levels(m.SupportedThinkingLevels)
	case len(m.Variants) > 0:
		var raw []string
		for _, v := range m.Variants {
			raw = append(raw, v.Level)
		}
		levels = thinking.Levels(raw)
	}
	return catalog.Metadata{
		InputTokens:  inTok,
		OutputTokens: outTok,
		Thinking:     levels,
	}
}

func parseFetchAvailableModels(body []byte) ([]string, error) {
	return parseFetchAvailableModelsWithMeta(body, nil)
}

func parseFetchAvailableModelsWithMeta(body []byte, store *catalogMetadataStore) ([]string, error) {
	var envelope struct {
		Models json.RawMessage `json:"models"`
	}
	if json.Unmarshal(body, &envelope) != nil || len(envelope.Models) == 0 {
		return nil, errors.New("catalog: invalid fetchAvailableModels response")
	}
	var asMap map[string]json.RawMessage
	if json.Unmarshal(envelope.Models, &asMap) == nil {
		ids := make([]string, 0, len(asMap))
		parsedMeta := make(map[string]rawModelMetadata, len(asMap))
		for id, raw := range asMap {
			if trimmed := strings.TrimSpace(id); trimmed != "" {
				ids = append(ids, trimmed)
				var rm rawModelMetadata
				if len(raw) > 0 && json.Unmarshal(raw, &rm) == nil {
					parsedMeta[trimmed] = rm
				}
			}
		}
		sort.Strings(ids)
		if store != nil {
			store.record(ids, parsedMeta)
		}
		return ids, nil
	}
	var asStrings []string
	if json.Unmarshal(envelope.Models, &asStrings) == nil {
		if store != nil {
			store.record(asStrings, nil)
		}
		return asStrings, nil
	}
	var asObjects []struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		Model string `json:"model"`
		rawModelMetadata
	}
	if json.Unmarshal(envelope.Models, &asObjects) == nil {
		ids := make([]string, 0, len(asObjects))
		parsedMeta := make(map[string]rawModelMetadata, len(asObjects))
		for _, item := range asObjects {
			id := strings.TrimSpace(item.ID)
			if id == "" {
				id = strings.TrimSpace(item.Model)
			}
			if id == "" {
				id = strings.TrimSpace(item.Name)
				id = strings.TrimPrefix(id, "models/")
			}
			if id != "" {
				ids = append(ids, id)
				parsedMeta[id] = item.rawModelMetadata
			}
		}
		if store != nil {
			store.record(ids, parsedMeta)
		}
		return ids, nil
	}
	return nil, errors.New("catalog: invalid models payload")
}

func (s *catalogMetadataStore) record(ids []string, parsed map[string]rawModelMetadata) {
	present := make(map[string]string, len(ids))
	for _, id := range ids {
		present[catalog.Normalize(id)] = id
	}
	nextMeta := make(map[string]catalog.Metadata, len(ids))
	nextVars := make(map[string][]variants.Variant)
	for _, id := range ids {
		key := catalog.Normalize(id)
		rm := parsed[id]
		cm := rm.toCatalogMeta()
		if len(rm.Variants) > 0 {
			var vs []variants.Variant
			var cvs []catalog.Variant
			for _, v := range rm.Variants {
				if len(thinking.Levels([]string{v.Level})) == 0 {
					continue
				}
				vid := strings.TrimSpace(v.ID)
				if vid == "" {
					vid = id
				}
				vs = append(vs, variants.Variant{ID: vid, Level: variants.Level(v.Level), Budget: v.Budget})
				cvs = append(cvs, catalog.Variant{ID: vid, Level: v.Level, Budget: v.Budget})
			}
			if len(vs) > 0 {
				nextVars[key] = vs
				cm.Variants = cvs
			}
		} else if len(cm.Thinking) > 0 {
			var vs []variants.Variant
			var cvs []catalog.Variant
			for _, lvl := range cm.Thinking {
				target := id
				if suffixed, ok := present[key+"-"+lvl]; ok {
					target = suffixed
				}
				vs = append(vs, variants.Variant{ID: target, Level: variants.Level(lvl)})
				cvs = append(cvs, catalog.Variant{ID: target, Level: lvl})
			}
			nextVars[key] = vs
			cm.Variants = cvs
		}
		if cm.InputTokens > 0 || cm.OutputTokens > 0 || len(cm.Thinking) > 0 || len(cm.Variants) > 0 {
			nextMeta[key] = cm
		}
	}
	// Also infer variants from suffixed model IDs (e.g. gemini-3-high) when not explicitly listed.
	for _, id := range ids {
		if i := strings.LastIndexByte(id, '-'); i > 0 {
			tail := id[i+1:]
			if len(thinking.Levels([]string{tail})) == 0 {
				continue
			}
			baseKey := catalog.Normalize(id[:i])
			exists := false
			for _, v := range nextVars[baseKey] {
				if string(v.Level) == tail {
					exists = true
					break
				}
			}
			if !exists {
				nextVars[baseKey] = append(nextVars[baseKey], variants.Variant{ID: id, Level: variants.Level(tail)})
				if cm, ok := nextMeta[baseKey]; ok {
					cm.Variants = append(cm.Variants, catalog.Variant{ID: id, Level: tail})
					nextMeta[baseKey] = cm
				} else {
					nextMeta[baseKey] = catalog.Metadata{Variants: []catalog.Variant{{ID: id, Level: tail}}}
				}
			}
		}
	}
	s.mu.Lock()
	s.meta = nextMeta
	s.variants = nextVars
	s.mu.Unlock()
}

func newAdminRefreshFunc(stopsCtl *stops.Controller, gate *pacing.Gate, ref *refresher.Refresher) func(context.Context, string) error {
	return func(ctx context.Context, accountID string) error {
		if stopsCtl != nil && stopsCtl.Snapshot().KillSwitch {
			return &stops.StopError{Reason: stops.ReasonKillSwitch, HTTPStatus: config.TOSKillHTTPStatus}
		}
		if ref == nil {
			return errors.New("refresher: unavailable")
		}
		if gate != nil {
			rel, err := gate.AcquireControl(ctx, accountID)
			if err != nil {
				return err
			}
			defer rel()
		}
		return ref.RefreshForUnpark(ctx, accountID)
	}
}

func newAdminProbeFunc(
	reg *accounts.Registry,
	stopsCtl *stops.Controller,
	gate *pacing.Gate,
	ref *refresher.Refresher,
	val *validate.Validator,
	redactor *gwlog.Redactor,
) func(context.Context, string) (stops.UnparkResult, error) {
	return func(ctx context.Context, accountID string) (stops.UnparkResult, error) {
		if stopsCtl != nil && stopsCtl.Snapshot().KillSwitch {
			return stops.UnparkResult{}, &stops.StopError{Reason: stops.ReasonKillSwitch, HTTPStatus: config.TOSKillHTTPStatus}
		}
		if reg == nil || val == nil || val.Call == nil {
			return stops.UnparkResult{}, errors.New("validate: unavailable")
		}
		var token string
		var found bool
		for _, acc := range reg.Snapshot().Accounts {
			if acc.ID() == accountID {
				token = acc.Tokens().AccessToken
				found = true
				break
			}
		}
		if !found {
			return stops.UnparkResult{}, accounts.ErrNotFound
		}
		if gate != nil {
			rel, err := gate.AcquireControl(ctx, accountID)
			if err != nil {
				return stops.UnparkResult{}, err
			}
			defer rel()
		}
		if ref != nil {
			fresh, err := ref.EnsureFreshToken(ctx, accountID)
			if err != nil {
				var uerr *accounts.UpstreamError
				if errors.As(err, &uerr) && stopsCtl != nil {
					if redactor != nil && uerr.ValidationURL != "" {
						redactor.Register(uerr.ValidationURL)
					}
					_, _ = stopsCtl.RecordUpstreamError(accountID, "", false, uerr, uerr.ValidationURL)
				}
				return stops.UnparkResult{}, err
			}
			token = fresh
		}
		res, err := val.Probe(ctx, token)
		if err != nil {
			var uerr *accounts.UpstreamError
			if errors.As(err, &uerr) && stopsCtl != nil {
				if redactor != nil && uerr.ValidationURL != "" {
					redactor.Register(uerr.ValidationURL)
				}
				_, _ = stopsCtl.RecordUpstreamError(accountID, "", false, uerr, uerr.ValidationURL)
			}
			return stops.UnparkResult{}, err
		}
		return stops.UnparkResult{ProjectID: res.ProjectID, Tier: res.Tier}, nil
	}
}

func newAdminReprovisionFunc(
	reg *accounts.Registry,
	stopsCtl *stops.Controller,
	gate *pacing.Gate,
	ref *refresher.Refresher,
	val *validate.Validator,
	redactor *gwlog.Redactor,
) func(context.Context, string) (stops.UnparkResult, error) {
	return func(ctx context.Context, accountID string) (stops.UnparkResult, error) {
		if stopsCtl != nil && stopsCtl.Snapshot().KillSwitch {
			return stops.UnparkResult{}, &stops.StopError{Reason: stops.ReasonKillSwitch, HTTPStatus: config.TOSKillHTTPStatus}
		}
		if reg == nil || val == nil || val.Call == nil {
			return stops.UnparkResult{}, errors.New("validate: unavailable")
		}
		var token string
		var found bool
		for _, acc := range reg.Snapshot().Accounts {
			if acc.ID() == accountID {
				token = acc.Tokens().AccessToken
				found = true
				break
			}
		}
		if !found {
			return stops.UnparkResult{}, accounts.ErrNotFound
		}
		if gate != nil {
			rel, err := gate.AcquireControl(ctx, accountID)
			if err != nil {
				return stops.UnparkResult{}, err
			}
			defer rel()
		}
		if ref != nil {
			fresh, err := ref.EnsureFreshToken(ctx, accountID)
			if err != nil {
				var uerr *accounts.UpstreamError
				if errors.As(err, &uerr) && stopsCtl != nil {
					if redactor != nil && uerr.ValidationURL != "" {
						redactor.Register(uerr.ValidationURL)
					}
					_, _ = stopsCtl.RecordUpstreamError(accountID, "", false, uerr, uerr.ValidationURL)
				}
				return stops.UnparkResult{}, err
			}
			token = fresh
		}
		res, err := val.Validate(ctx, token)
		if err != nil {
			var uerr *accounts.UpstreamError
			if errors.As(err, &uerr) && stopsCtl != nil {
				if redactor != nil && uerr.ValidationURL != "" {
					redactor.Register(uerr.ValidationURL)
				}
				_, _ = stopsCtl.RecordUpstreamError(accountID, "", false, uerr, uerr.ValidationURL)
			}
			return stops.UnparkResult{}, err
		}
		return stops.UnparkResult{ProjectID: res.ProjectID, Tier: res.Tier}, nil
	}
}

type accountQuotaPool struct {
	mu          sync.Mutex
	controllers map[string]*quota.Controller
	registry    *accounts.Registry
	stops       *stops.Controller
	pacing      *pacing.Gate
	refresher   *refresher.Refresher
	upstream    *upstream.Client
	meta        *catalogMetadataStore
	locks       *pipeline.ModelLockRegistry
	redactor    *gwlog.Redactor
	activity    *slog.Logger
	clock       func() time.Time
}

func newAccountQuotaPool(
	reg *accounts.Registry,
	stopsCtl *stops.Controller,
	gate *pacing.Gate,
	ref *refresher.Refresher,
	up *upstream.Client,
	meta *catalogMetadataStore,
	locks *pipeline.ModelLockRegistry,
	redactor *gwlog.Redactor,
	activity *slog.Logger,
	clock func() time.Time,
) *accountQuotaPool {
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	p := &accountQuotaPool{
		controllers: make(map[string]*quota.Controller),
		registry:    reg,
		stops:       stopsCtl,
		pacing:      gate,
		refresher:   ref,
		upstream:    up,
		meta:        meta,
		locks:       locks,
		redactor:    redactor,
		activity:    activity,
		clock:       clock,
	}
	if reg != nil {
		for _, acc := range reg.Snapshot().Accounts {
			p.ensureLocked(acc)
		}
	}
	return p
}

func (p *accountQuotaPool) get(accountID string) *quota.Controller {
	if p == nil || accountID == "" {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if c := p.controllers[accountID]; c != nil {
		return c
	}
	if p.registry == nil {
		return nil
	}
	for _, acc := range p.registry.Snapshot().Accounts {
		if acc.ID() == accountID {
			return p.ensureLocked(acc)
		}
	}
	return nil
}

func (p *accountQuotaPool) snapshotMap() map[string]*quota.Controller {
	p.mu.Lock()
	defer p.mu.Unlock()
	return maps.Clone(p.controllers)
}

func (p *accountQuotaPool) ensureLocked(acc accounts.Account) *quota.Controller {
	if c := p.controllers[acc.ID()]; c != nil {
		return c
	}
	var pace quota.Pacing = quota.Blind{}
	if p.pacing != nil {
		pace = p.pacing
	}
	ctl, err := quota.New(
		acc.ID(),
		restoreQuotaSnapshot(acc),
		p.clock,
		pace,
		p.probe,
		quota.PersistFunc(func(account, family string, o accounts.QuotaObservation) error {
			return p.registry.UpdateQuota(account, family, o)
		}),
	)
	if err != nil {
		return nil
	}
	if p.activity != nil {
		ctl.SetOnPollFailure(func(account, family, reason string, failures int, unavailable bool) {
			p.activity.Warn(
				"quota_poll_failed",
				"outcome", "error",
				"account_id", account,
				"family", family,
				"reason", reason,
				"failures", failures,
				"unavailable", unavailable,
			)
		})
	}
	p.controllers[acc.ID()] = ctl
	return ctl
}

func restoreQuotaSnapshot(acc accounts.Account) quota.Snapshot {
	raw := acc.Quotas()
	if len(raw) == 0 {
		return quota.Snapshot{}
	}
	families := make(map[string]quota.FamilyState, len(raw))
	for fam, q := range raw {
		if fam == "" || (q.ObservedAt.IsZero() && !q.Exhausted) {
			continue
		}
		fs := quota.FamilyState{
			FiveHour:  quota.Bucket{Fraction: q.RemainingFraction, ResetAt: q.ResetAt},
			Weekly:    quota.Bucket{Fraction: q.WeeklyRemainingFraction, ResetAt: q.WeeklyResetAt},
			Observed:  q.ObservedAt,
			Exhausted: q.Exhausted,
		}
		if q.Exhausted {
			fs.Bucket = quota.FiveHour
			fs.RetryAt = q.ResetAt
			if q.WeeklyRemainingFraction < q.RemainingFraction {
				fs.Bucket = quota.Weekly
				if !q.WeeklyResetAt.IsZero() {
					fs.RetryAt = q.WeeklyResetAt
				}
			}
		}
		families[fam] = fs
	}
	if len(families) == 0 {
		return quota.Snapshot{}
	}
	return quota.Snapshot{Families: families}
}

func (p *accountQuotaPool) probe(accountID, family string) (quota.Observation, error) {
	if p.upstream == nil {
		return quota.Observation{}, errors.New("quota: upstream client unavailable")
	}
	if p.stops != nil {
		if err := p.stops.CheckControl(accountID); err != nil {
			return quota.Observation{}, err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), config.NonStreamTimeout)
	defer cancel()
	if p.pacing != nil {
		rel, err := p.pacing.AcquireControl(ctx, accountID)
		if err != nil {
			return quota.Observation{}, err
		}
		defer rel()
	}
	var token string
	var projectID string
	if p.registry != nil {
		for _, a := range p.registry.Snapshot().Accounts {
			if a.ID() == accountID {
				token = a.Tokens().AccessToken
				projectID = a.ProjectID()
				break
			}
		}
	}
	if p.refresher != nil {
		var err error
		token, err = p.refresher.BeforeDispatch(ctx, accountID)
		if err != nil {
			var uerr *accounts.UpstreamError
			if errors.As(err, &uerr) && uerr.Kind == accounts.KindInvalidGrant && p.stops != nil {
				if p.redactor != nil && uerr.ValidationURL != "" {
					p.redactor.Register(uerr.ValidationURL)
				}
				_, _ = p.stops.RecordUpstreamError(accountID, "", false, uerr, uerr.ValidationURL)
			}
			return quota.Observation{}, err
		}
	}
	payload := map[string]any{}
	if projectID != "" {
		payload["project"] = projectID
	}
	resp, err := p.upstream.Call(ctx, "/v1internal:fetchAvailableModels", token, payload, false)
	if err != nil {
		var uerr *accounts.UpstreamError
		if errors.As(err, &uerr) && p.stops != nil {
			if p.redactor != nil && uerr.ValidationURL != "" {
				p.redactor.Register(uerr.ValidationURL)
			}
			_, _ = p.stops.RecordUpstreamError(accountID, "", false, uerr, uerr.ValidationURL)
		}
		return quota.Observation{}, err
	}
	if ids, idErr := parseFetchAvailableModelsWithMeta(resp.Body, p.meta); idErr == nil && p.locks != nil {
		_ = p.locks.Replace(accountID, pipeline.ParseLockedModels(ids))
	}
	now := p.clock().UTC()
	return parseFamilyQuotaFromModels(resp.Body, family, now)
}

type rawQuotaInfo struct {
	RemainingFraction *float64 `json:"remainingFraction"`
	ResetTime         string   `json:"resetTime"`
}

func parseFamilyQuotaFromModels(body []byte, family string, now time.Time) (quota.Observation, error) {
	var envelope struct {
		Models json.RawMessage `json:"models"`
	}
	if json.Unmarshal(body, &envelope) != nil || len(envelope.Models) == 0 {
		return quota.Observation{}, errors.New("quota: invalid probe response")
	}
	type candidate struct {
		id    string
		qinfo *rawQuotaInfo
	}
	var candidates []candidate
	var asMap map[string]struct {
		QuotaInfo *rawQuotaInfo `json:"quotaInfo"`
	}
	if json.Unmarshal(envelope.Models, &asMap) == nil {
		for id, entry := range asMap {
			candidates = append(candidates, candidate{id: strings.TrimSpace(id), qinfo: entry.QuotaInfo})
		}
	} else {
		var asObjects []struct {
			ID        string        `json:"id"`
			Name      string        `json:"name"`
			Model     string        `json:"model"`
			QuotaInfo *rawQuotaInfo `json:"quotaInfo"`
		}
		if json.Unmarshal(envelope.Models, &asObjects) == nil {
			for _, item := range asObjects {
				id := strings.TrimSpace(item.ID)
				if id == "" {
					id = strings.TrimSpace(item.Model)
				}
				if id == "" {
					id = strings.TrimPrefix(strings.TrimSpace(item.Name), "models/")
				}
				candidates = append(candidates, candidate{id: id, qinfo: item.QuotaInfo})
			}
		}
	}
	found := false
	minFrac := 0.0
	var minReset time.Time
	for _, c := range candidates {
		if c.id == "" || c.qinfo == nil {
			continue
		}
		if strings.HasSuffix(strings.ToLower(c.id), "-disabled") {
			continue
		}
		if family != "" && pipeline.FamilyOf(c.id) != family {
			continue
		}
		var resetAt time.Time
		if c.qinfo.ResetTime != "" {
			if t, err := time.Parse(time.RFC3339Nano, c.qinfo.ResetTime); err == nil {
				resetAt = t.UTC()
			}
		}
		var frac float64
		if c.qinfo.RemainingFraction == nil {
			// Proto3 omits remainingFraction when 0; only treat as 0 if upstream sent a valid future resetTime.
			if resetAt.IsZero() || !resetAt.After(now) {
				continue
			}
			frac = 0.0
		} else {
			frac = *c.qinfo.RemainingFraction
			if frac > 0 && !resetAt.IsZero() && !resetAt.After(now) {
				resetAt = time.Time{}
			}
		}
		if !found || frac < minFrac || (frac == minFrac && !resetAt.IsZero() && (minReset.IsZero() || resetAt.Before(minReset))) {
			found = true
			minFrac = frac
			minReset = resetAt
		}
	}
	if !found {
		return quota.Observation{}, errors.New("quota: no quotaInfo for family")
	}
	bucket := quota.Bucket{Fraction: minFrac, ResetAt: minReset}
	return quota.Observation{
		FiveHour: bucket,
		Weekly:   bucket,
		At:       now,
	}, nil
}

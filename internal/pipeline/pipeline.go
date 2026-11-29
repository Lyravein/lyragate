// Package pipeline composes the Group 3 modules for one request: variants picks
// the upstream model, translate builds the internal request, catalog decides
// what is advertised, and quota decides whether a family may be dispatched. It
// performs no transport: the caller sends the envelope through upstream and
// feeds the response back here.
package pipeline

import (
	"encoding/json"

	"lyragate/internal/catalog"
	"lyragate/internal/quota"
	"lyragate/internal/translate"
	"lyragate/internal/variants"
)

// Prepared is a request ready to be wrapped in an upstream envelope.
type Prepared struct {
	Model         string          // client-facing model string, echoed verbatim
	UpstreamModel string          // model id variants resolved
	Stream        bool            //
	Body          json.RawMessage // internal Cloud Code request
	QuotaFamily   string          // family that must admit the dispatch
}

// FamilyOf classifies a client model id into a quota family. The families come
// from the upstream quota payload; an unknown prefix is `other`, never a guess
// that would skip a family's cutoff.
func FamilyOf(model string) string {
	switch {
	case hasPrefix(model, "gemini"):
		return "gemini"
	case hasPrefix(model, "claude"):
		return "claude"
	case hasPrefix(model, "argon"):
		return "argon"
	}
	return "other"
}

func hasPrefix(model, prefix string) bool {
	return len(model) >= len(prefix) && equalFoldPrefix(model, prefix)
}

func equalFoldPrefix(s, prefix string) bool {
	for i := 0; i < len(prefix); i++ {
		c := s[i]
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != prefix[i] {
			return false
		}
	}
	return true
}

// Prepare resolves the thinking variant, translates the request and attaches
// the resolved thinking configuration. An unsupported reasoning_effort is a
// client error (400 via *translate.Error), never a silent downgrade.
func Prepare(body []byte, resolver variants.Resolver) (*Prepared, error) {
	request, err := translate.TranslateRequest(body)
	if err != nil {
		return nil, err
	}
	var wire struct {
		ReasoningEffort string `json:"reasoning_effort"`
	}
	_ = json.Unmarshal(body, &wire)
	resolved, err := resolver.Resolve(request.Model, wire.ReasoningEffort)
	if err != nil {
		return nil, translate.ClientError("reasoning_effort tidak didukung model ini")
	}
	if err := request.SetUpstreamModel(resolved.UpstreamModel); err != nil {
		return nil, err
	}
	if err := request.SetThinking(resolved.Thinking); err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(request.Upstream)
	if err != nil {
		return nil, translate.ClientError("body tidak dapat disandikan")
	}
	return &Prepared{
		Model:         request.Model,
		UpstreamModel: request.UpstreamModel,
		Stream:        request.Stream,
		Body:          encoded,
		QuotaFamily:   FamilyOf(request.Model),
	}, nil
}

// Supports reports whether the catalog serves a model id for a client. It never
// falls back to a local model list.
func Supports(cat *catalog.Catalog, model string) bool {
	return cat != nil && cat.Supports(model)
}

// Admission is the quota verdict for one family.
type Admission int

const (
	Dispatch Admission = iota + 1
	PollFirst
	Refuse
)

// FamilyView reads the current quota view for a family. The boolean is false
// when the family has no conclusive data yet.
type FamilyView func(family string) (quota.View, bool)

// Admit decides whether dispatch may proceed. Missing data or an unavailable
// verdict means poll first so a recovered upstream can clear unavailable;
// active cooling refuses locally.
func Admit(family string, lookup FamilyView) Admission {
	view, ok := lookup(family)
	switch {
	case !ok || view.Unavailable:
		return PollFirst
	case !view.Available():
		return Refuse
	}
	return Dispatch
}

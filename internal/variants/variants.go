// Package variants resolves the thinking level of a request from upstream
// metadata. It never invents a level: a model advertises its levels through
// model metadata, and the resolver only maps to IDs that metadata names.
package variants

import (
	"errors"
	"strings"

	"lyragate/internal/thinking"
)

// Level is a thinking level exposed as a model id suffix.
type Level string

const (
	LevelMinimal Level = "minimal"
	LevelLow     Level = "low"
	LevelMedium  Level = "medium"
	LevelHigh    Level = "high"
	LevelXHigh   Level = "xhigh"
)

// defaultFallbackOrder is checked when neither reasoning_effort nor a model-id
// suffix selects a level and the model does not advertise DefaultLevel.
var defaultFallbackOrder = []Level{
	LevelMedium,
	LevelHigh,
	LevelLow,
	LevelXHigh,
	LevelMinimal,
}

// DefaultLevel wins when neither the body nor a model-id suffix asks for one.
const DefaultLevel = LevelMedium

// ErrUnsupportedEffort rejects an explicit reasoning_effort the model does not
// advertise. The caller answers 400; it never silently picks another level.
var ErrUnsupportedEffort = errors.New("variants: reasoning_effort tidak didukung model ini")

// Source records which precedence step picked the resolved level.
type Source string

const (
	SourceReasoningEffort Source = "reasoning_effort"
	SourceModelIDSuffix   Source = "model_id_suffix"
	SourceDefault         Source = "default"
)

// Variant is one upstream-named variant of a base model.
type Variant struct {
	ID     string
	Level  Level
	Budget int
}

// Metadata maps a base model id to the variants the upstream names for it. A
// missing entry or an empty slice means the model supports no thinking; the
// gateway then never advertises or selects one.
type Metadata map[string][]Variant

// Supported reports whether the model advertises level.
func (m Metadata) Supported(model string, level Level) bool {
	for _, v := range m[model] {
		if v.Level == level {
			return true
		}
	}
	return false
}

// Levels lists the advertised levels in metadata order.
func (m Metadata) Levels(model string) []string {
	var out []string
	for _, v := range m[model] {
		out = append(out, string(v.Level))
	}
	return out
}

// variant returns the metadata entry for level.
func (m Metadata) variant(model string, level Level) (Variant, bool) {
	for _, v := range m[model] {
		if v.Level == level && v.ID != "" {
			return v, true
		}
	}
	return Variant{}, false
}

// Resolve is the decision handed to translate: the upstream model id, the
// thinking configuration, and the audit record.
type Resolve struct {
	UpstreamModel string
	Level         Level
	Source        Source
	Thinking      thinking.Config
}

// Logger records which level won and why. A *slog.Logger satisfies it.
type Logger interface {
	Info(msg string, args ...any)
}

// Resolver resolves a client model id and body reasoning_effort against
// upstream metadata.
type Resolver struct {
	Metadata Metadata
	Lookup   func(model string) []Variant
	Log      Logger
}

func (r Resolver) variantsFor(model string) []Variant {
	if r.Lookup != nil {
		if vs := r.Lookup(model); len(vs) > 0 {
			return vs
		}
	}
	return r.Metadata[model]
}

func (r Resolver) supported(model string, level Level) bool {
	for _, v := range r.variantsFor(model) {
		if v.Level == level {
			return true
		}
	}
	return false
}

func (r Resolver) variant(model string, level Level) (Variant, bool) {
	for _, v := range r.variantsFor(model) {
		if v.Level == level && v.ID != "" {
			return v, true
		}
	}
	return Variant{}, false
}

// Resolve applies the precedence body reasoning_effort > model-id suffix >
// medium. An explicit effort the model does not advertise is an error, never a
// silent downgrade. A model with no advertised variants resolves to itself with
// thinking disabled and the default level.
func (r Resolver) Resolve(requested, effort string) (Resolve, error) {
	base, suffix := SplitLevel(requested)
	out := Resolve{Level: DefaultLevel, Source: SourceDefault}
	effort = strings.TrimSpace(effort)
	switch {
	case effort != "":
		if !r.supported(base, Level(effort)) {
			return Resolve{}, ErrUnsupportedEffort
		}
		out.Level, out.Source = Level(effort), SourceReasoningEffort
	case suffix != "" && r.supported(base, Level(suffix)):
		out.Level, out.Source = Level(suffix), SourceModelIDSuffix
	default:
		if _, ok := r.variant(base, out.Level); !ok {
			for _, candidate := range defaultFallbackOrder {
				if _, ok := r.variant(base, candidate); ok {
					out.Level = candidate
					break
				}
			}
		}
	}
	if v, ok := r.variant(base, out.Level); ok {
		out.UpstreamModel = v.ID
		out.Thinking = thinking.Config{Level: string(out.Level), Budget: v.Budget}
	} else {
		out.UpstreamModel = requested
	}
	if r.Log != nil {
		r.Log.Info("thinking level resolved",
			"model", base, "level", string(out.Level), "source", string(out.Source), "enabled", out.Thinking.Level != "")
	}
	return out, nil
}

// SplitLevel separates a known level suffix (case-insensitive) from a model id.
// If the model id has no recognized level suffix, it returns (model, "").
func SplitLevel(model string) (string, string) {
	if i := strings.LastIndexByte(model, '-'); i > 0 {
		tail := strings.ToLower(model[i+1:])
		if thinking.LevelRank(tail) >= 0 {
			return model[:i], tail
		}
	}
	return model, ""
}

package variants

import (
	"slices"
	"strings"

	"lyragate/internal/catalog"
	"lyragate/internal/thinking"
)

const disabledSuffix = "-disabled"

// GroupedModel represents a single client-facing base model aggregated from
// one or more upstream catalog entries (e.g. -low, -medium, -high, -xhigh).
type GroupedModel struct {
	ID             string
	InputTokens    int64
	OutputTokens   int64
	ThinkingLevels []string
	MemberIDs      []string
}

type groupBuilder struct {
	id          string
	hasBare     bool
	bareInput   int64
	bareOutput  int64
	fallbackIn  int64
	fallbackOut int64
	levels      map[string]bool
	members     map[string]bool
}

// GroupCatalogModels collapses raw catalog entries sharing a base model ID
// after stripping recognized level suffixes (-minimal, -low, -medium, -high,
// -xhigh). Entries ending in "-disabled" are excluded from the grouped output
// so raw disabled suffixes never leak into /v1/models.
func GroupCatalogModels(models []catalog.Model) []GroupedModel {
	if len(models) == 0 {
		return nil
	}
	groups := make(map[string]*groupBuilder, len(models))
	for _, m := range models {
		raw := strings.TrimSpace(m.ID)
		if raw == "" {
			continue
		}
		if strings.HasSuffix(strings.ToLower(raw), disabledSuffix) {
			continue
		}
		base, lvl := SplitLevel(raw)
		key := catalog.Normalize(base)
		if key == "" {
			continue
		}
		g := groups[key]
		if g == nil {
			g = &groupBuilder{
				id:      key,
				levels:  make(map[string]bool),
				members: make(map[string]bool),
			}
			groups[key] = g
		}
		memberKey := catalog.Normalize(raw)
		if memberKey != "" {
			g.members[memberKey] = true
		}
		if lvl != "" {
			g.levels[lvl] = true
			if g.fallbackIn <= 0 && m.InputTokens > 0 {
				g.fallbackIn = m.InputTokens
			}
			if g.fallbackOut <= 0 && m.OutputTokens > 0 {
				g.fallbackOut = m.OutputTokens
			}
		} else {
			g.hasBare = true
			if m.InputTokens > 0 {
				g.bareInput = m.InputTokens
			}
			if m.OutputTokens > 0 {
				g.bareOutput = m.OutputTokens
			}
		}
		for _, declared := range thinking.Levels(m.Thinking) {
			g.levels[declared] = true
		}
		for _, v := range m.Variants {
			if thinking.LevelRank(v.Level) >= 0 {
				g.levels[strings.ToLower(strings.TrimSpace(v.Level))] = true
			}
		}
	}
	if len(groups) == 0 {
		return nil
	}
	out := make([]GroupedModel, 0, len(groups))
	for _, g := range groups {
		inTok := g.bareInput
		if inTok <= 0 {
			inTok = g.fallbackIn
		}
		outTok := g.bareOutput
		if outTok <= 0 {
			outTok = g.fallbackOut
		}
		var levels []string
		if len(g.levels) > 0 {
			levels = make([]string, 0, len(g.levels))
			for _, lvl := range thinking.CanonicalLevels {
				if g.levels[lvl] {
					levels = append(levels, lvl)
				}
			}
		}
		members := make([]string, 0, len(g.members))
		for id := range g.members {
			members = append(members, id)
		}
		slices.Sort(members)
		out = append(out, GroupedModel{
			ID:             g.id,
			InputTokens:    inTok,
			OutputTokens:   outTok,
			ThinkingLevels: levels,
			MemberIDs:      members,
		})
	}
	slices.SortFunc(out, func(a, b GroupedModel) int {
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

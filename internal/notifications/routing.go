package notifications

import (
	"sort"
	"strings"

	"mail/internal/domain"
)

// RoutingInput is the complete pure input for one routing evaluation. Callers
// resolve mailbox settings and normalize the sender before calling it.
type RoutingInput struct {
	MailboxID              string
	SenderAddr             string
	SenderDomain           string
	ListID                 string
	Subject                string
	Rules                  []domain.Rule
	Destinations           []domain.Destination
	FallbackDestinationIDs []string
}

// RoutingTarget is one selected destination with its effective, frozen
// presentation parameters. PrivacyMax is the tightest applicable disclosure
// level; ClickLink is false when the destination or any matching rule disabled
// the link.
type RoutingTarget struct {
	Destination *domain.Destination
	PrivacyMax  string
	Priority    int
	TitleFormat string
	ClickLink   bool
}

// RoutingOutcome is the deterministic result of applying routing and adjust
// rules to one candidate message.
type RoutingOutcome struct {
	Decision     string
	RuleID       string
	Destinations []RoutingTarget
	Skipped      []SkippedDestination
	HasListRules bool
}

type adjustState struct {
	privacyRank int
	priority    int
	prioritySet bool
	titleFormat string
	titleSet    bool
	disableLink bool
}

func effectivePrivacyRank(level string) int {
	rank := privacyRank(level)
	if rank < 0 {
		return 0
	}
	return rank
}

func privacyLevelForRank(rank int) string {
	switch rank {
	case 1:
		return PrivacyMailbox
	case 2:
		return PrivacySender
	case 3:
		return PrivacySubject
	case 4:
		return PrivacyFull
	default:
		return PrivacyGeneric
	}
}

func stricterPrivacy(a, b string) string {
	ra, rb := effectivePrivacyRank(a), effectivePrivacyRank(b)
	if ra <= rb {
		return privacyLevelForRank(ra)
	}
	return privacyLevelForRank(rb)
}

// EvaluateRouting applies the two-phase rule model without I/O:
//   - Route rules (mute/notify) are ordered by position then id; the first
//     matching rule decides. A notify rule with no usable target is final and
//     never falls back. With no matching route rule, fallback ids are used.
//   - Every matching adjust rule then contributes to already selected targets
//     only. Priority and title format use the first explicit override; privacy
//     uses the strictest level from destination, route target and all adjust
//     targets; any disableLink wins; any suppress removes that target. If all
//     selected targets are suppressed the decision becomes muted.
func EvaluateRouting(in RoutingInput) RoutingOutcome {
	ordered := append([]domain.Rule(nil), in.Rules...)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].Position != ordered[j].Position {
			return ordered[i].Position < ordered[j].Position
		}
		return ordered[i].ID < ordered[j].ID
	})
	byID := make(map[string]*domain.Destination, len(in.Destinations))
	for i := range in.Destinations {
		byID[in.Destinations[i].ID] = &in.Destinations[i]
	}
	out := RoutingOutcome{
		Destinations: []RoutingTarget{},
		Skipped:      []SkippedDestination{},
	}
	for i := range ordered {
		if ordered[i].Enabled && len(ordered[i].MatchListIDs) > 0 {
			out.HasListRules = true
			break
		}
	}

	type candidate struct {
		dest *domain.Destination
		base *domain.RuleTarget
	}
	var candidates []candidate
	selectTargets := func(targets []domain.RuleTarget) []candidate {
		selected := make([]candidate, 0, len(targets))
		seen := make(map[string]bool, len(targets))
		for i := range targets {
			t := &targets[i]
			id := strings.TrimSpace(t.DestinationID)
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			d, ok := byID[id]
			if !ok {
				out.Skipped = append(out.Skipped, SkippedDestination{DestinationID: id, Reason: "missing"})
				continue
			}
			if !d.Enabled {
				out.Skipped = append(out.Skipped, SkippedDestination{DestinationID: d.ID, Name: d.Name, Reason: "disabled"})
				continue
			}
			selected = append(selected, candidate{dest: d, base: t})
		}
		return selected
	}

	routed := false
	for i := range ordered {
		r := &ordered[i]
		if !r.Enabled || r.Action == "adjust" {
			continue
		}
		if !matchRule(r, in.MailboxID, in.SenderAddr, in.SenderDomain, in.ListID, in.Subject) {
			continue
		}
		routed = true
		switch r.Action {
		case "mute":
			out.Decision = DecisionMuted
			out.RuleID = r.ID
			return out
		case "notify":
			candidates = selectTargets(r.Targets)
			out.Decision = DecisionNotified
			out.RuleID = r.ID
			if len(candidates) == 0 {
				out.Decision = DecisionNoDestination
				return out
			}
		default:
			out.Decision = DecisionNoDestination
			out.RuleID = r.ID
			return out
		}
		break
	}
	if !routed {
		fallback := make([]domain.RuleTarget, 0, len(in.FallbackDestinationIDs))
		for _, id := range in.FallbackDestinationIDs {
			fallback = append(fallback, domain.RuleTarget{DestinationID: id})
		}
		candidates = selectTargets(fallback)
		if len(candidates) == 0 {
			out.Decision = DecisionNoDestination
			out.RuleID = ""
			return out
		}
		out.Decision = DecisionFallback
		out.RuleID = ""
	}

	states := make([]adjustState, len(candidates))
	for i := range candidates {
		c := &candidates[i]
		states[i].privacyRank = effectivePrivacyRank(c.dest.PrivacyMax)
		if c.base != nil && c.base.PrivacyMax != nil {
			if rank := effectivePrivacyRank(*c.base.PrivacyMax); rank < states[i].privacyRank {
				states[i].privacyRank = rank
			}
		}
	}
	suppressedBy := make([]string, len(candidates))
	firstSuppressRule := ""
	for i := range ordered {
		r := &ordered[i]
		if !r.Enabled || r.Action != "adjust" {
			continue
		}
		if !matchRule(r, in.MailboxID, in.SenderAddr, in.SenderDomain, in.ListID, in.Subject) {
			continue
		}
		for ti := range r.Targets {
			t := &r.Targets[ti]
			targetID := strings.TrimSpace(t.DestinationID)
			for ci := range candidates {
				if candidates[ci].dest.ID != targetID {
					continue
				}
				state := &states[ci]
				if t.Priority != nil && !state.prioritySet {
					state.priority = *t.Priority
					state.prioritySet = true
				}
				if t.TitleFormat != nil && !state.titleSet {
					state.titleFormat = *t.TitleFormat
					state.titleSet = true
				}
				if t.PrivacyMax != nil {
					if rank := effectivePrivacyRank(*t.PrivacyMax); rank < state.privacyRank {
						state.privacyRank = rank
					}
				}
				if t.DisableLink {
					state.disableLink = true
				}
				if t.Suppress && suppressedBy[ci] == "" {
					suppressedBy[ci] = r.ID
					if firstSuppressRule == "" {
						firstSuppressRule = r.ID
					}
				}
			}
		}
	}

	for i := range candidates {
		c := &candidates[i]
		if suppressedBy[i] != "" {
			out.Skipped = append(out.Skipped, SkippedDestination{
				DestinationID: c.dest.ID,
				Name:          c.dest.Name,
				Reason:        "suppressed",
			})
			continue
		}
		state := &states[i]
		priority := c.dest.Priority
		titleFormat := c.dest.TitleFormat
		disabled := state.disableLink
		if c.base != nil {
			if c.base.Priority != nil {
				priority = *c.base.Priority
			}
			if c.base.TitleFormat != nil {
				titleFormat = *c.base.TitleFormat
			}
			if c.base.DisableLink {
				disabled = true
			}
		}
		if state.prioritySet {
			priority = state.priority
		}
		if state.titleSet {
			titleFormat = state.titleFormat
		}
		clickLink := !disabled
		if strings.TrimSpace(c.dest.Kind) == KindNtfy {
			clickLink = c.dest.ClickLink && !disabled
		}
		out.Destinations = append(out.Destinations, RoutingTarget{
			Destination: c.dest,
			PrivacyMax:  privacyLevelForRank(state.privacyRank),
			Priority:    priority,
			TitleFormat: titleFormat,
			ClickLink:   clickLink,
		})
	}
	if len(out.Destinations) == 0 {
		out.Decision = DecisionMuted
		out.RuleID = firstSuppressRule
	}
	return out
}

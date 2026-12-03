package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"
)

const (
	claudeAPI = "https://api.anthropic.com"
	// claudeProgram is Anthropic's name for banked limit resets.
	claudeProgram = "cedar_ember"
)

// Claude reads and spends the limit resets Anthropic grants to Claude subscriptions.
type Claude struct{}

func (Claude) Name() string { return ProviderClaude }

type claudeWindow struct {
	Utilization *float64 `json:"utilization"`
	ResetsAt    string   `json:"resets_at"`
}

type claudeGrant struct {
	ID               string             `json:"id"`
	Label            string             `json:"label"`
	ResetsLeft       int                `json:"resets_left"`
	EndsAt           string             `json:"ends_at"`
	Clears           []string           `json:"clears"`
	Paused           bool               `json:"paused"`
	UsableNow        bool               `json:"usable_now"`
	UseRequiresLimit bool               `json:"use_requires_limit"`
	PercentUsed      map[string]float64 `json:"percent_used"`
}

type claudeUsage struct {
	FiveHour *claudeWindow `json:"five_hour"`
	SevenDay *claudeWindow `json:"seven_day"`
	Resets   *struct {
		Eligible         bool              `json:"eligible"`
		IneligibleReason string            `json:"ineligible_reason"`
		AtLimit          bool              `json:"at_limit"`
		Exhausted        []json.RawMessage `json:"exhausted"`
		Grants           []claudeGrant     `json:"grants"`
		WeeklyResetsAt   string            `json:"weekly_resets_at"`
	} `json:"cedar_ember"`
}

func (c Claude) headers(token string, cfg Config) map[string]string {
	return map[string]string{
		"Authorization":  "Bearer " + token,
		"Accept":         "application/json",
		"Anthropic-Beta": "oauth-2025-04-20",
		// Anthropic reports no grants to a client it takes for an old Claude Code.
		"User-Agent": "claude-cli/" + cfg.ClaudeCLIVersion + " (external, cli)",
	}
}

func (c Claude) Read(ctx context.Context, h Host, a Auth, cfg Config, now time.Time) (AccountState, error) {
	cred, err := loadCredential(ctx, h, a)
	if err != nil {
		return AccountState{}, err
	}
	resp, err := h.Do(ctx, HTTPRequest{
		AuthIndex: a.AuthIndex,
		Method:    "GET",
		URL:       cfg.claudeAPI() + "/api/oauth/usage?cedar_ember=1&skip_spend=1",
		Headers:   c.headers(cred.token, cfg),
	})
	if err != nil {
		return AccountState{}, err
	}
	if err := checkStatus(resp); err != nil {
		return AccountState{}, err
	}
	return parseClaudeUsage(resp.Body, now)
}

// parseClaudeUsage turns Anthropic's usage reply into the engine's view of an account.
func parseClaudeUsage(body []byte, now time.Time) (AccountState, error) {
	var usage claudeUsage
	if err := json.Unmarshal(body, &usage); err != nil {
		return AccountState{}, fmt.Errorf("read Claude usage: %w", err)
	}
	state := AccountState{ReadAt: now, Credits: []Credit{}}
	percent := map[string]float64{}
	resets := map[string]time.Time{}
	add := func(key string, w *claudeWindow) {
		if w == nil || w.Utilization == nil {
			return
		}
		percent[key] = *w.Utilization
		resets[key] = parseTime(w.ResetsAt)
	}
	add("five_hour", usage.FiveHour)
	add("seven_day", usage.SevenDay)

	if usage.Resets == nil {
		state.Note = "Anthropic returned no limit-reset information for this account"
	} else {
		weekly := parseTime(usage.Resets.WeeklyResetsAt)
		// Each grant reports usage for the windows it clears, under the same names
		// as its clears list. That covers windows the top level leaves out, such as
		// the weekly Fable limit.
		for _, g := range usage.Resets.Grants {
			for key, p := range g.PercentUsed {
				if _, seen := percent[key]; !seen {
					percent[key] = p
				}
				if resets[key].IsZero() && strings.HasPrefix(key, "seven_day") {
					resets[key] = weekly
				}
			}
		}
		for _, raw := range usage.Resets.Exhausted {
			if key := exhaustedKey(raw); key != "" && percent[key] < 100 {
				percent[key] = 100
			}
		}
		for _, g := range usage.Resets.Grants {
			ends := parseTime(g.EndsAt)
			if g.Paused || !g.UsableNow || g.ResetsLeft <= 0 || (!ends.IsZero() && !ends.After(now)) {
				continue
			}
			clears := g.Clears
			if clears == nil {
				clears = []string{}
			}
			state.Credits = append(state.Credits, Credit{
				ID: g.ID, Label: g.Label, ExpiresAt: ends, Clears: clears,
				Uses: g.ResetsLeft, RequiresLimit: g.UseRequiresLimit,
			})
		}
		if !usage.Resets.Eligible && usage.Resets.IneligibleReason != "" {
			state.Note = "not eligible for limit resets: " + usage.Resets.IneligibleReason
		}
		state.Limited = usage.Resets.AtLimit
	}

	for key, p := range percent {
		state.Windows = append(state.Windows, Window{Key: key, Percent: p, ResetsAt: resets[key]})
		if p >= 100 {
			state.Blocking = append(state.Blocking, key)
			if resets[key].After(state.NaturalReset) {
				state.NaturalReset = resets[key]
			}
		}
	}
	sort.Slice(state.Windows, func(i, j int) bool { return state.Windows[i].Key < state.Windows[j].Key })
	sort.Strings(state.Blocking)
	if len(state.Blocking) > 0 {
		state.Limited = true
	}
	sortCredits(state.Credits)
	return state, nil
}

// exhaustedKey reads one entry of the exhausted list, which names a used-up window.
func exhaustedKey(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) == nil {
		for _, k := range []string{"key", "limit", "type", "name"} {
			if v, ok := obj[k].(string); ok && v != "" {
				return v
			}
		}
	}
	return ""
}

func (c Claude) RequestID(Auth, Credit) string {
	// One grant can hold several resets, so the key can't be derived from the
	// grant. The engine stores it until Anthropic gives a definite answer.
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (c Claude) Redeem(ctx context.Context, h Host, a Auth, credit Credit, requestID string, cfg Config) (Outcome, string, error) {
	cred, err := loadCredential(ctx, h, a)
	if err != nil {
		return "", "", err
	}
	if cred.organization == "" {
		return "", "", fmt.Errorf("the credential file has no organization_uuid, which Anthropic needs to apply a reset")
	}
	body, _ := json.Marshal(map[string]string{
		"program":    claudeProgram,
		"grant_id":   credit.ID,
		"request_id": requestID,
	})
	headers := c.headers(cred.token, cfg)
	headers["Content-Type"] = "application/json"
	resp, err := h.Do(ctx, HTTPRequest{
		AuthIndex: a.AuthIndex,
		Method:    "POST",
		URL:       cfg.claudeAPI() + "/api/organizations/" + url.PathEscape(cred.organization) + "/reset_rate_limits",
		Headers:   headers,
		Body:      body,
	})
	if err != nil {
		return OutcomeRetry, "", err
	}
	if resp.Status == 429 || resp.Status >= 500 {
		return OutcomeRetry, fmt.Sprintf("HTTP %d", resp.Status), nil
	}
	if err := checkStatus(resp); err != nil {
		return "", "", err
	}
	result := firstString(resp.Body, "result", "outcome", "status", "code")
	switch result {
	case "reset":
		return OutcomeReset, result, nil
	case "already_used":
		return OutcomeAlreadyUsed, result, nil
	case "not_limited":
		return OutcomeNothingToReset, result, nil
	case "ineligible":
		return OutcomeNoCredit, result, nil
	case "cooldown", "unavailable":
		return OutcomeRetry, result, nil
	}
	return OutcomeRetry, result, fmt.Errorf("Anthropic answered the reset with something this plugin doesn't know: %s", snippet(resp.Body))
}

package engine

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"
)

const codexAPI = "https://chatgpt.com/backend-api/wham"

// Codex reads and spends the rate limit reset credits OpenAI grants to Codex plans.
type Codex struct{}

func (Codex) Name() string { return ProviderCodex }

type codexWindow struct {
	UsedPercent        float64 `json:"used_percent"`
	LimitWindowSeconds int64   `json:"limit_window_seconds"`
	ResetAt            int64   `json:"reset_at"`
}

type codexUsage struct {
	RateLimit *struct {
		Allowed      *bool        `json:"allowed"`
		LimitReached bool         `json:"limit_reached"`
		Primary      *codexWindow `json:"primary_window"`
		Secondary    *codexWindow `json:"secondary_window"`
	} `json:"rate_limit"`
}

type codexCredits struct {
	Credits []struct {
		ID                string `json:"id"`
		ResetType         string `json:"reset_type"`
		IsSupportedByPlan *bool  `json:"is_supported_by_plan"`
		Status            string `json:"status"`
		ExpiresAt         string `json:"expires_at"`
		Title             string `json:"title"`
	} `json:"credits"`
}

func (Codex) headers(cred credential) map[string]string {
	h := map[string]string{
		"Authorization": "Bearer " + cred.token,
		"Accept":        "application/json",
		"Content-Type":  "application/json",
		"OpenAI-Beta":   "codex-1",
		"Originator":    "Codex Desktop",
		// Without one the host sends Go's default agent, which is an easy thing
		// for an edge filter to turn away.
		"User-Agent": "codex_cli_rs/0.76.0",
	}
	if cred.account != "" {
		h["Chatgpt-Account-Id"] = cred.account
	}
	return h
}

func (c Codex) Read(ctx context.Context, h Host, a Auth, cfg Config, now time.Time) (AccountState, error) {
	cred, err := loadCredential(ctx, h, a)
	if err != nil {
		return AccountState{}, err
	}
	get := func(path string) ([]byte, error) {
		resp, errDo := h.Do(ctx, HTTPRequest{AuthIndex: a.AuthIndex, Method: "GET", URL: cfg.codexAPI() + path, Headers: c.headers(cred)})
		if errDo != nil {
			return nil, errDo
		}
		return resp.Body, checkStatus(resp)
	}
	usage, err := get("/usage")
	if err != nil {
		return AccountState{}, err
	}
	credits, err := get("/rate-limit-reset-credits")
	if err != nil {
		return AccountState{}, err
	}
	return parseCodex(usage, credits, now)
}

// parseCodex turns OpenAI's usage and reset-credit replies into the engine's view.
func parseCodex(usageBody, creditsBody []byte, now time.Time) (AccountState, error) {
	var usage codexUsage
	if err := json.Unmarshal(usageBody, &usage); err != nil {
		return AccountState{}, fmt.Errorf("read Codex usage: %w", err)
	}
	var list codexCredits
	if err := json.Unmarshal(creditsBody, &list); err != nil {
		return AccountState{}, fmt.Errorf("read Codex reset credits: %w", err)
	}
	state := AccountState{ReadAt: now, Credits: []Credit{}}
	if rl := usage.RateLimit; rl != nil {
		for _, w := range []*codexWindow{rl.Primary, rl.Secondary} {
			if w == nil || w.LimitWindowSeconds <= 0 {
				continue
			}
			win := Window{Key: codexWindowKey(w.LimitWindowSeconds), Percent: w.UsedPercent}
			if w.ResetAt > 0 {
				win.ResetsAt = time.Unix(w.ResetAt, 0).UTC()
			}
			state.Windows = append(state.Windows, win)
			if w.UsedPercent >= 100 {
				state.Blocking = append(state.Blocking, win.Key)
				if win.ResetsAt.After(state.NaturalReset) {
					state.NaturalReset = win.ResetsAt
				}
			}
		}
		state.Limited = rl.LimitReached || (rl.Allowed != nil && !*rl.Allowed) || len(state.Blocking) > 0
	}
	for _, c := range list.Credits {
		expires := parseTime(c.ExpiresAt)
		if c.ResetType != "codex_rate_limits" || c.Status != "available" ||
			(c.IsSupportedByPlan != nil && !*c.IsSupportedByPlan) ||
			(!expires.IsZero() && !expires.After(now)) {
			continue
		}
		// A Codex credit clears every Codex window, hence no Clears list.
		state.Credits = append(state.Credits, Credit{ID: c.ID, Label: c.Title, ExpiresAt: expires, Uses: 1})
	}
	sortCredits(state.Credits)
	return state, nil
}

func codexWindowKey(seconds int64) string {
	switch {
	case seconds >= 6*24*3600:
		return "weekly"
	case seconds >= 24*3600:
		return fmt.Sprintf("%dd", seconds/(24*3600))
	default:
		return fmt.Sprintf("%dh", seconds/3600)
	}
}

// codexNamespace seeds the redeem request ids. Any fixed value works: it only
// has to make the id for one account and credit the same on every retry.
var codexNamespace = []byte("cliproxy-auto-limit-reset/codex-redeem/v1")

// RequestID is derived from the account and credit, so a retry after a lost
// answer repeats the same redemption instead of starting a second one.
func (Codex) RequestID(a Auth, c Credit) string {
	sum := sha1.Sum(append(append([]byte{}, codexNamespace...), []byte(a.AuthIndex+":"+c.ID)...))
	b := sum[:16]
	b[6] = (b[6] & 0x0f) | 0x50
	b[8] = (b[8] & 0x3f) | 0x80
	s := hex.EncodeToString(b)
	return s[0:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:32]
}

func (c Codex) Redeem(ctx context.Context, h Host, a Auth, credit Credit, requestID string, cfg Config) (Outcome, string, error) {
	cred, err := loadCredential(ctx, h, a)
	if err != nil {
		return "", "", err
	}
	body, _ := json.Marshal(map[string]string{"redeem_request_id": requestID, "credit_id": credit.ID})
	resp, err := h.Do(ctx, HTTPRequest{
		AuthIndex: a.AuthIndex,
		Method:    "POST",
		URL:       cfg.codexAPI() + "/rate-limit-reset-credits/consume",
		Headers:   c.headers(cred),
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
	code := firstString(resp.Body, "code", "result", "status")
	switch code {
	case "reset":
		return OutcomeReset, code, nil
	case "already_redeemed":
		return OutcomeAlreadyUsed, code, nil
	case "nothing_to_reset":
		return OutcomeNothingToReset, code, nil
	case "no_credit":
		return OutcomeNoCredit, code, nil
	}
	return OutcomeRetry, code, fmt.Errorf("OpenAI answered the reset with something this plugin doesn't know: %s", snippet(resp.Body))
}

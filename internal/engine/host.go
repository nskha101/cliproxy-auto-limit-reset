// Package engine decides when to spend a banked limit reset and spends it. It
// knows nothing about the plugin ABI: everything it needs from CLIProxyAPI comes
// through Host, so the same code runs inside the proxy and in the dry-run tool.
package engine

import (
	"context"
	"encoding/json"
	"time"
)

const (
	ProviderClaude = "claude"
	ProviderCodex  = "codex"
)

// Auth is one credential as the host lists it.
type Auth struct {
	AuthIndex      string
	ID             string
	Name           string
	Provider       string
	Email          string
	Disabled       bool
	Unavailable    bool
	Status         string
	NextRetryAfter time.Time
	Path           string
}

// Label is the name shown for the account in logs and the status page.
func (a Auth) Label() string {
	for _, s := range []string{a.Email, a.Name, a.ID} {
		if s != "" {
			return s
		}
	}
	return a.AuthIndex
}

// HTTPRequest is an upstream call made with one account's token.
type HTTPRequest struct {
	// AuthIndex names the account the request is for. Hosts that hold the token
	// themselves use it to pick the credential.
	AuthIndex string
	Method    string
	URL       string
	Headers   map[string]string
	Body      []byte
}

// HTTPResponse is what came back from upstream.
type HTTPResponse struct {
	Status int
	Body   []byte
}

// Host is what the engine needs from CLIProxyAPI.
type Host interface {
	// ListAuths returns every credential the host knows.
	ListAuths(ctx context.Context) ([]Auth, error)
	// AuthJSON returns the credential file for an account.
	AuthJSON(ctx context.Context, authIndex string) (json.RawMessage, error)
	// Do sends one HTTP request upstream.
	Do(ctx context.Context, req HTTPRequest) (HTTPResponse, error)
	// ResetCooldown clears the host's own cooldown for an account, so routing
	// resumes without waiting for the reset time the host recorded earlier.
	ResetCooldown(ctx context.Context, authIndex string) error
	// Log writes one line to the host's log.
	Log(level, message string, fields map[string]any)
}

// Credit is one banked reset that could be spent now.
type Credit struct {
	ID        string    `json:"id"`
	Label     string    `json:"label,omitempty"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	// Clears lists the usage windows the reset empties. Nil means all of them.
	Clears []string `json:"clears,omitempty"`
	// Uses is how many resets the credit still holds.
	Uses int `json:"uses"`
	// RequiresLimit is set when upstream only accepts the reset on a limited account.
	RequiresLimit bool `json:"requires_limit,omitempty"`
}

// covers reports whether spending the credit clears every blocking window.
func (c Credit) covers(blocking []string) bool {
	if c.Clears == nil {
		return true
	}
	for _, b := range blocking {
		if !contains(c.Clears, b) {
			return false
		}
	}
	return true
}

// Window is one usage window of an account.
type Window struct {
	Key      string    `json:"key"`
	Percent  float64   `json:"percent"`
	ResetsAt time.Time `json:"resets_at,omitzero"`
}

// AccountState is an account's usage and banked resets, read from upstream.
type AccountState struct {
	ReadAt  time.Time `json:"read_at"`
	Windows []Window  `json:"windows"`
	// Blocking lists the windows that are used up.
	Blocking []string `json:"blocking,omitempty"`
	// Limited is true when the account can't serve requests because of a limit.
	Limited bool `json:"limited"`
	// NaturalReset is when the blocking windows lift by themselves. Zero when unknown.
	NaturalReset time.Time `json:"natural_reset,omitzero"`
	Credits      []Credit  `json:"credits"`
	// Note explains why no credits are usable, when upstream says so.
	Note string `json:"note,omitempty"`
}

// percent returns the usage of a window, or -1 when the account has no such window.
func (s AccountState) percent(key string) float64 {
	for _, w := range s.Windows {
		if w.Key == key {
			return w.Percent
		}
	}
	return -1
}

// gain is the most usage that spending the credit would give back.
func (s AccountState) gain(c Credit) float64 {
	best := 0.0
	for _, w := range s.Windows {
		if (c.Clears == nil || contains(c.Clears, w.Key)) && w.Percent > best {
			best = w.Percent
		}
	}
	return best
}

// Outcome is how upstream answered a redeem request.
type Outcome string

const (
	// OutcomeReset means the reset was spent and the limits are cleared.
	OutcomeReset Outcome = "reset"
	// OutcomeAlreadyUsed means this exact request was already honored.
	OutcomeAlreadyUsed Outcome = "already_used"
	// OutcomeNothingToReset means upstream saw nothing to clear and kept the credit.
	OutcomeNothingToReset Outcome = "nothing_to_reset"
	// OutcomeNoCredit means the credit is gone or the account isn't eligible.
	OutcomeNoCredit Outcome = "no_credit"
	// OutcomeRetry means the answer was inconclusive and the same request must be retried.
	OutcomeRetry Outcome = "retry"
)

// Provider reads and spends resets for one kind of account.
type Provider interface {
	Name() string
	Read(ctx context.Context, h Host, a Auth, cfg Config, now time.Time) (AccountState, error)
	// Redeem spends one credit. requestID makes a retry of the same redemption safe.
	Redeem(ctx context.Context, h Host, a Auth, c Credit, requestID string, cfg Config) (Outcome, string, error)
	// RequestID builds the idempotency key for redeeming a credit on an account.
	RequestID(a Auth, c Credit) string
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

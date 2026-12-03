package engine

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// view is what the engine currently knows about one account.
type view struct {
	auth    Auth
	state   AccountState
	hasRead bool
	readErr string
	errAt   time.Time
}

// fresh reports whether the last upstream read is recent enough to act on.
func (v *view) fresh(cfg Config, now time.Time) bool {
	return v.hasRead && now.Sub(v.state.ReadAt) <= 2*cfg.PollInterval+cfg.CheckInterval
}

// naturalReset is when the account's limit lifts without a reset being spent.
func (v *view) naturalReset() time.Time {
	if !v.state.NaturalReset.IsZero() {
		return v.state.NaturalReset
	}
	return v.auth.NextRetryAfter
}

// Plan is one reset the rules decided to spend.
type Plan struct {
	Provider string
	Auth     Auth
	Credit   Credit
	// Reason is "limit" or "expiry".
	Reason string
	Why    string
}

func (p Plan) key() string { return p.Provider + "|" + p.Auth.AuthIndex + "|" + p.Credit.ID }

// Engine runs the rules on a timer and spends resets through a Host.
type Engine struct {
	host      Host
	providers map[string]Provider
	now       func() time.Time

	mu        sync.Mutex
	cfg       Config
	state     *State
	statePath string
	views     map[string]*view
	decisions map[string]string
	announced map[string]time.Time
	lastTick  time.Time
	lastError string
}

// New builds an engine. now is injectable for tests.
func New(host Host, cfg Config, state *State, statePath string, now func() time.Time) *Engine {
	if now == nil {
		now = time.Now
	}
	if state == nil {
		state = newState()
	}
	return &Engine{
		host:      host,
		providers: map[string]Provider{ProviderClaude: Claude{}, ProviderCodex: Codex{}},
		now:       now,
		cfg:       cfg,
		state:     state,
		statePath: statePath,
		views:     map[string]*view{},
		decisions: map[string]string{},
		announced: map[string]time.Time{},
	}
}

// UseState replaces the persisted state and where it is saved.
func (e *Engine) UseState(state *State, path string) {
	if state == nil {
		state = newState()
	}
	e.mu.Lock()
	e.state, e.statePath = state, path
	e.mu.Unlock()
}

// SetConfig swaps the rules. The next tick uses them.
func (e *Engine) SetConfig(cfg Config) {
	e.mu.Lock()
	e.cfg = cfg
	e.mu.Unlock()
}

// Tick reads what needs reading, applies the rules and spends at most one reset
// per account. forceDryRun plans without spending whatever the config says.
// It returns the plans it made.
func (e *Engine) Tick(ctx context.Context, forceDryRun bool) ([]Plan, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	cfg := e.cfg
	now := e.now()
	e.lastTick = now
	e.state.prune(now)

	auths, err := e.host.ListAuths(ctx)
	if err != nil {
		e.lastError = "list accounts: " + err.Error()
		return nil, fmt.Errorf("list accounts: %w", err)
	}
	e.lastError = ""

	seen := map[string]bool{}
	groups := map[string][]*view{}
	for _, a := range auths {
		provider := strings.ToLower(a.Provider)
		p, ok := e.providers[provider]
		if !ok || a.Disabled || !cfg.includes(a) {
			continue
		}
		a.Provider = provider
		seen[a.AuthIndex] = true
		v := e.views[a.AuthIndex]
		if v == nil {
			v = &view{}
			e.views[a.AuthIndex] = v
		}
		v.auth = a
		if e.shouldRead(v, cfg, now) {
			state, errRead := p.Read(ctx, e.host, a, cfg, now)
			if errRead != nil {
				v.readErr, v.errAt = errRead.Error(), now
				e.host.Log("warn", "auto-limit-reset: could not read "+a.Label(), map[string]any{"provider": provider, "error": errRead.Error()})
			} else {
				v.state, v.hasRead, v.readErr = state, true, ""
			}
		}
		groups[provider] = append(groups[provider], v)
	}
	for index := range e.views {
		if !seen[index] {
			delete(e.views, index)
		}
	}

	var plans []Plan
	for provider, group := range groups {
		limit, decision := planLimit(cfg, provider, group, e.state, now)
		e.decisions[provider] = decision
		plans = append(plans, limit...)
		plans = append(plans, planExpiry(cfg, provider, group, e.state, now, limit)...)
	}
	sort.Slice(plans, func(i, j int) bool { return plans[i].key() < plans[j].key() })

	dryRun := cfg.DryRun || forceDryRun
	for _, plan := range plans {
		if dryRun {
			e.announce(plan, now)
			continue
		}
		e.redeem(ctx, plan, cfg, now)
	}
	if !dryRun && len(plans) > 0 {
		if errSave := e.state.Save(e.statePath); errSave != nil {
			e.host.Log("error", "auto-limit-reset: could not save state", map[string]any{"error": errSave.Error(), "path": e.statePath})
		}
	}
	return plans, nil
}

// shouldRead decides whether an account's usage must be fetched this tick. A
// healthy account is polled slowly. One the host just marked unavailable is read
// at once, because that is the moment a limit rule may fire.
func (e *Engine) shouldRead(v *view, cfg Config, now time.Time) bool {
	if v.readErr != "" && now.Sub(v.errAt) < cfg.CheckInterval*2 {
		return false
	}
	if !v.hasRead {
		return true
	}
	age := now.Sub(v.state.ReadAt)
	if age >= cfg.PollInterval {
		return true
	}
	if v.auth.Unavailable && !v.state.Limited {
		return true
	}
	// The limit should have lifted by itself: confirm it before judging the group.
	if v.state.Limited && !v.state.NaturalReset.IsZero() && now.After(v.state.NaturalReset) {
		return true
	}
	return false
}

// announce logs a dry-run plan, at most once an hour per credit.
func (e *Engine) announce(p Plan, now time.Time) {
	if last, ok := e.announced[p.key()]; ok && now.Sub(last) < time.Hour {
		return
	}
	e.announced[p.key()] = now
	e.host.Log("info", fmt.Sprintf("auto-limit-reset: dry run, would spend %q on %s (%s)", creditName(p.Credit), p.Auth.Label(), p.Why),
		map[string]any{"provider": p.Provider, "credit": p.Credit.ID, "reason": p.Reason})
}

// redeem spends one planned reset and records what happened.
func (e *Engine) redeem(ctx context.Context, p Plan, cfg Config, now time.Time) {
	provider := e.providers[p.Provider]
	key := p.key()
	pend, retrying := e.state.Pending[key]
	if !retrying {
		pend = pending{RequestID: provider.RequestID(p.Auth, p.Credit)}
	}
	pend.Attempts++
	e.state.Pending[key] = pend
	// Saved before the request leaves, so a crash mid-call retries the same redemption.
	_ = e.state.Save(e.statePath)

	outcome, detail, err := provider.Redeem(ctx, e.host, p.Auth, p.Credit, pend.RequestID, cfg)
	fields := map[string]any{"provider": p.Provider, "account": p.Auth.Label(), "credit": p.Credit.ID, "reason": p.Reason, "outcome": string(outcome)}
	if err != nil {
		fields["error"] = err.Error()
		if detail == "" {
			detail = err.Error()
		}
	}
	rec := Record{At: now, Provider: p.Provider, Account: p.Auth.Label(), Credit: p.Credit.ID, Label: p.Credit.Label, Reason: p.Reason, Outcome: outcome, Detail: detail}

	switch outcome {
	case OutcomeReset, OutcomeAlreadyUsed:
		rec.Spent = true
		delete(e.state.Pending, key)
		e.state.Redeems[p.Auth.AuthIndex] = append(e.state.Redeems[p.Auth.AuthIndex], now)
		e.state.record(rec)
		if errCool := e.host.ResetCooldown(ctx, p.Auth.AuthIndex); errCool != nil {
			fields["cooldown_error"] = errCool.Error()
			e.host.Log("warn", "auto-limit-reset: reset spent, but the host cooldown could not be cleared; routing resumes when it expires", fields)
		}
		e.host.Log("info", fmt.Sprintf("auto-limit-reset: spent %q on %s (%s)", creditName(p.Credit), p.Auth.Label(), p.Why), fields)
		// Read again next tick, so the status shows the cleared limits.
		if v := e.views[p.Auth.AuthIndex]; v != nil {
			v.hasRead = false
		}
	case OutcomeNothingToReset, OutcomeNoCredit:
		delete(e.state.Pending, key)
		e.state.Blocked[key] = now.Add(time.Hour)
		e.state.record(rec)
		e.host.Log("warn", fmt.Sprintf("auto-limit-reset: upstream refused %q on %s (%s); leaving it alone for an hour", creditName(p.Credit), p.Auth.Label(), detail), fields)
	default:
		// No definite answer. Keep the request id and back off, so the retry
		// can't turn into a second redemption.
		if pend.Attempts >= 3 {
			delete(e.state.Pending, key)
			e.state.Blocked[key] = now.Add(24 * time.Hour)
			rec.Outcome = OutcomeRetry
			e.state.record(rec)
			e.host.Log("error", fmt.Sprintf("auto-limit-reset: gave up on %q for %s after 3 inconclusive tries (%s)", creditName(p.Credit), p.Auth.Label(), detail), fields)
			return
		}
		pend.NextTry = now.Add(time.Duration(pend.Attempts) * 5 * time.Minute)
		e.state.Pending[key] = pend
		e.host.Log("warn", fmt.Sprintf("auto-limit-reset: no clear answer redeeming %q on %s (%s); retrying later", creditName(p.Credit), p.Auth.Label(), detail), fields)
	}
}

func creditName(c Credit) string {
	if c.Label != "" {
		return c.Label
	}
	return c.ID
}

// allowed reports whether the safety limits let this account spend a credit now,
// and why not when they don't.
func allowed(cfg Config, st *State, provider string, a Auth, c Credit, now time.Time) (bool, string) {
	key := provider + "|" + a.AuthIndex + "|" + c.ID
	if until, ok := st.Blocked[key]; ok && until.After(now) {
		return false, "upstream refused this reset recently"
	}
	if p, ok := st.Pending[key]; ok && p.NextTry.After(now) {
		return false, "waiting to retry an unanswered redemption"
	}
	// An unanswered redemption may have gone through. Spending a second credit
	// on the same account before that is settled could waste one.
	for other := range st.Pending {
		if other != key && strings.HasPrefix(other, provider+"|"+a.AuthIndex+"|") {
			return false, "an earlier redemption on this account is still unanswered"
		}
	}
	times := st.Redeems[a.AuthIndex]
	recent := 0
	for _, t := range times {
		if now.Sub(t) < 24*time.Hour {
			recent++
		}
		if now.Sub(t) < cfg.MinRedeemGap {
			return false, "a reset was spent on this account moments ago"
		}
	}
	if recent >= cfg.MaxRedeemsPerDay {
		return false, fmt.Sprintf("daily cap of %d resets reached for this account", cfg.MaxRedeemsPerDay)
	}
	return true, ""
}

// pick returns the soonest-expiring credit that clears everything blocking the account.
func pick(cfg Config, st *State, provider string, v *view, now time.Time) (Credit, bool, string) {
	why := "no banked reset"
	for _, c := range v.state.Credits { // sorted by expiry
		if !c.covers(v.state.Blocking) {
			why = "no banked reset clears " + strings.Join(v.state.Blocking, ", ")
			continue
		}
		ok, reason := allowed(cfg, st, provider, v.auth, c, now)
		if !ok {
			why = reason
			continue
		}
		return c, true, ""
	}
	return Credit{}, false, why
}

// planLimit applies the limit rule for one provider and explains its decision.
func planLimit(cfg Config, provider string, group []*view, st *State, now time.Time) ([]Plan, string) {
	mode := cfg.mode(provider)
	if mode == ModeOff {
		return nil, "limit rule is off"
	}
	if len(group) == 0 {
		return nil, "no accounts"
	}
	var limited []*view
	unknown := 0
	for _, v := range group {
		switch {
		case !v.fresh(cfg, now):
			unknown++
		case v.state.Limited:
			limited = append(limited, v)
		}
	}
	if len(limited) == 0 {
		if unknown > 0 {
			return nil, fmt.Sprintf("usage unknown for %d of %d accounts", unknown, len(group))
		}
		return nil, "no account is limited"
	}

	if mode == ModeAllLimited {
		if len(limited) < len(group) {
			if unknown > 0 {
				return nil, fmt.Sprintf("%d of %d accounts limited, usage unknown for %d: not spending without the full picture", len(limited), len(group), unknown)
			}
			return nil, fmt.Sprintf("%d of %d accounts limited, the rest still serve requests", len(limited), len(group))
		}
		// Everything is limited. If one account comes back soon anyway, wait for it.
		if soonest := soonestReset(limited); !soonest.IsZero() && soonest.Sub(now) <= cfg.SkipIfResetsWithin {
			return nil, fmt.Sprintf("all %d accounts limited, but one resets by itself at %s", len(group), soonest.UTC().Format(time.RFC3339))
		}
		// Spend on the account that would otherwise stay limited longest.
		sort.SliceStable(limited, func(i, j int) bool { return limited[i].naturalReset().After(limited[j].naturalReset()) })
		reasons := []string{}
		for _, v := range limited {
			c, ok, why := pick(cfg, st, provider, v, now)
			if !ok {
				reasons = append(reasons, v.auth.Label()+": "+why)
				continue
			}
			plan := Plan{Provider: provider, Auth: v.auth, Credit: c, Reason: "limit",
				Why: fmt.Sprintf("all %d %s accounts are limited", len(group), provider)}
			return []Plan{plan}, fmt.Sprintf("all %d accounts limited: spending %q on %s", len(group), creditName(c), v.auth.Label())
		}
		return nil, fmt.Sprintf("all %d accounts limited and nothing to spend (%s)", len(group), strings.Join(reasons, "; "))
	}

	// any-limited: each limited account is handled by itself.
	var plans []Plan
	notes := []string{}
	for _, v := range limited {
		if reset := v.naturalReset(); !reset.IsZero() && reset.Sub(now) <= cfg.SkipIfResetsWithin {
			notes = append(notes, v.auth.Label()+": resets by itself soon")
			continue
		}
		c, ok, why := pick(cfg, st, provider, v, now)
		if !ok {
			notes = append(notes, v.auth.Label()+": "+why)
			continue
		}
		plans = append(plans, Plan{Provider: provider, Auth: v.auth, Credit: c, Reason: "limit", Why: "the account is limited"})
		notes = append(notes, fmt.Sprintf("%s: spending %q", v.auth.Label(), creditName(c)))
	}
	return plans, fmt.Sprintf("%d of %d accounts limited (%s)", len(limited), len(group), strings.Join(notes, "; "))
}

func soonestReset(views []*view) time.Time {
	var soonest time.Time
	for _, v := range views {
		if r := v.naturalReset(); !r.IsZero() && (soonest.IsZero() || r.Before(soonest)) {
			soonest = r
		}
	}
	return soonest
}

// planExpiry spends resets that are about to expire, when doing so gives back
// enough usage to be worth it. taken lists plans already made this tick.
func planExpiry(cfg Config, provider string, group []*view, st *State, now time.Time, taken []Plan) []Plan {
	if cfg.UseBeforeExpiry <= 0 {
		return nil
	}
	busy := map[string]bool{}
	for _, p := range taken {
		busy[p.Auth.AuthIndex] = true
	}
	var plans []Plan
	for _, v := range group {
		if busy[v.auth.AuthIndex] || !v.fresh(cfg, now) {
			continue
		}
		for _, c := range v.state.Credits {
			if c.ExpiresAt.IsZero() || c.ExpiresAt.Sub(now) > cfg.UseBeforeExpiry {
				continue
			}
			if c.RequiresLimit && !v.state.Limited {
				continue
			}
			gain := v.state.gain(c)
			if gain < cfg.ExpiryMinUsagePercent || gain <= 0 {
				continue
			}
			if ok, _ := allowed(cfg, st, provider, v.auth, c, now); !ok {
				continue
			}
			plans = append(plans, Plan{Provider: provider, Auth: v.auth, Credit: c, Reason: "expiry",
				Why: fmt.Sprintf("it expires at %s and gives back %.0f%% of a window", c.ExpiresAt.UTC().Format(time.RFC3339), gain)})
			break
		}
	}
	return plans
}

// AccountStatus is one account as the status page shows it.
type AccountStatus struct {
	Provider        string       `json:"provider"`
	Account         string       `json:"account"`
	AuthIndex       string       `json:"auth_index"`
	HostUnavailable bool         `json:"host_unavailable"`
	State           AccountState `json:"state"`
	Known           bool         `json:"known"`
	Error           string       `json:"error,omitempty"`
}

// Status is the engine's current picture, for the status page and API.
type Status struct {
	Enabled   bool              `json:"enabled"`
	DryRun    bool              `json:"dry_run"`
	LastTick  time.Time         `json:"last_tick,omitzero"`
	Error     string            `json:"error,omitempty"`
	Decisions map[string]string `json:"decisions"`
	Accounts  []AccountStatus   `json:"accounts"`
	History   []Record          `json:"history"`
	Settings  map[string]any    `json:"settings"`
}

// Status returns a copy of what the engine knows.
func (e *Engine) Status() Status {
	e.mu.Lock()
	defer e.mu.Unlock()
	s := Status{
		Enabled:   e.cfg.Enabled,
		DryRun:    e.cfg.DryRun,
		LastTick:  e.lastTick,
		Error:     e.lastError,
		Decisions: map[string]string{},
		Accounts:  []AccountStatus{},
		History:   append([]Record{}, e.state.History...),
		Settings: map[string]any{
			"claude_mode":              string(e.cfg.ClaudeMode),
			"codex_mode":               string(e.cfg.CodexMode),
			"skip_if_resets_within":    e.cfg.SkipIfResetsWithin.String(),
			"use_before_expiry":        e.cfg.UseBeforeExpiry.String(),
			"expiry_min_usage_percent": e.cfg.ExpiryMinUsagePercent,
			"accounts":                 e.cfg.Accounts,
			"check_interval":           e.cfg.CheckInterval.String(),
			"poll_interval":            e.cfg.PollInterval.String(),
			"max_redeems_per_day":      e.cfg.MaxRedeemsPerDay,
			"min_redeem_gap":           e.cfg.MinRedeemGap.String(),
			"claude_cli_version":       e.cfg.ClaudeCLIVersion,
		},
	}
	for k, v := range e.decisions {
		s.Decisions[k] = v
	}
	for _, v := range e.views {
		s.Accounts = append(s.Accounts, AccountStatus{
			Provider: v.auth.Provider, Account: v.auth.Label(), AuthIndex: v.auth.AuthIndex,
			HostUnavailable: v.auth.Unavailable, State: v.state, Known: v.hasRead, Error: v.readErr,
		})
	}
	sort.Slice(s.Accounts, func(i, j int) bool {
		if s.Accounts[i].Provider != s.Accounts[j].Provider {
			return s.Accounts[i].Provider < s.Accounts[j].Provider
		}
		return s.Accounts[i].Account < s.Accounts[j].Account
	})
	// Newest first, which is the order a reader wants.
	for i, j := 0, len(s.History)-1; i < j; i, j = i+1, j-1 {
		s.History[i], s.History[j] = s.History[j], s.History[i]
	}
	return s
}

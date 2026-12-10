package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

// fakeHost serves canned upstream replies and records what the engine sent.
type fakeHost struct {
	auths     []Auth
	replies   map[string][]HTTPResponse // "METHOD url" -> queue; the last one repeats
	requests  []HTTPRequest
	cooldowns []string
	logs      []string
}

func (f *fakeHost) ListAuths(context.Context) ([]Auth, error) { return f.auths, nil }

func (f *fakeHost) AuthJSON(_ context.Context, index string) (json.RawMessage, error) {
	return json.RawMessage(`{"access_token":"tok-` + index + `","organization_uuid":"org-` + index + `","account_id":"acct-` + index + `"}`), nil
}

func (f *fakeHost) Do(_ context.Context, req HTTPRequest) (HTTPResponse, error) {
	f.requests = append(f.requests, req)
	key := req.Method + " " + req.AuthIndex + " " + req.URL
	queue := f.replies[key]
	if len(queue) == 0 {
		return HTTPResponse{}, fmt.Errorf("no canned reply for %s", key)
	}
	if len(queue) > 1 {
		f.replies[key] = queue[1:]
	}
	return queue[0], nil
}

func (f *fakeHost) ResetCooldown(_ context.Context, index string) error {
	f.cooldowns = append(f.cooldowns, index)
	return nil
}

func (f *fakeHost) Log(level, message string, _ map[string]any) {
	f.logs = append(f.logs, level+": "+message)
}

func (f *fakeHost) sent(method, urlPart string) []HTTPRequest {
	var out []HTTPRequest
	for _, r := range f.requests {
		if r.Method == method && strings.Contains(r.URL, urlPart) {
			out = append(out, r)
		}
	}
	return out
}

func ok(body string) []HTTPResponse { return []HTTPResponse{{Status: 200, Body: []byte(body)}} }

const claudeUsageURL = claudeAPI + "/api/oauth/usage?cedar_ember=1&skip_spend=1"

// claudeUsageBody builds Anthropic's usage reply for an account at the given
// usage, holding one full reset and one Fable reset.
func claudeUsageBody(fiveHour, sevenDay, fable float64, fullEnds string) string {
	return fmt.Sprintf(`{
	 "five_hour": {"utilization": %[1]v, "resets_at": "2026-12-03T16:30:00+00:00"},
	 "seven_day": {"utilization": %[2]v, "resets_at": "2026-12-06T08:00:00+00:00"},
	 "cedar_ember": {
	  "eligible": true, "at_limit": %[4]t, "exhausted": [],
	  "weekly_resets_at": "2026-12-06T08:00:00+00:00",
	  "grants": [
	   {"id": "full-reset", "label": "One full limit reset", "resets_left": 1, "ends_at": %[5]q,
	    "clears": ["five_hour", "seven_day", "seven_day_overage_included"], "paused": false, "usable_now": true,
	    "percent_used": {"five_hour": %[1]v, "seven_day": %[2]v, "seven_day_overage_included": %[3]v}},
	   {"id": "fable-reset", "label": "One Fable reset", "resets_left": 1, "ends_at": "2027-03-09T07:59:00+00:00",
	    "clears": ["five_hour", "seven_day_overage_included"], "paused": false, "usable_now": true,
	    "percent_used": {"five_hour": %[1]v, "seven_day_overage_included": %[3]v}},
	   {"id": "paused-reset", "resets_left": 1, "clears": ["five_hour"], "paused": true, "usable_now": true},
	   {"id": "spent-reset", "resets_left": 0, "clears": ["five_hour"], "paused": false, "usable_now": true}
	  ]
	 }
	}`, fiveHour, sevenDay, fable, fiveHour >= 100 || sevenDay >= 100 || fable >= 100, fullEnds)
}

func claudeAuth(index string, unavailable bool) Auth {
	return Auth{AuthIndex: index, ID: index + ".json", Provider: "claude", Email: index + "@example.com", Unavailable: unavailable,
		Path: "/auths/" + index + ".json"}
}

func newTestEngine(t *testing.T, host *fakeHost, cfg Config, now *time.Time) *Engine {
	t.Helper()
	return New(host, cfg, nil, filepath.Join(t.TempDir(), "state.json"), func() time.Time { return *now })
}

func redeemURL(index string) string {
	return "POST " + index + " " + claudeAPI + "/api/organizations/org-" + index + "/reset_rate_limits"
}

func TestParseClaudeUsage(t *testing.T) {
	state, err := parseClaudeUsage([]byte(claudeUsageBody(12, 41, 100, "2026-12-10T22:00:00+00:00")), t0)
	if err != nil {
		t.Fatal(err)
	}
	if !state.Limited || strings.Join(state.Blocking, ",") != "seven_day_overage_included" {
		t.Fatalf("limited=%v blocking=%v", state.Limited, state.Blocking)
	}
	if len(state.Credits) != 2 || state.Credits[0].ID != "full-reset" || state.Credits[1].ID != "fable-reset" {
		t.Fatalf("credits = %+v, want the two usable grants with the soonest expiry first", state.Credits)
	}
	want := time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC)
	if !state.NaturalReset.Equal(want) {
		t.Fatalf("natural reset = %v, want the weekly reset %v", state.NaturalReset, want)
	}
	if p := state.percent("five_hour"); p != 12 {
		t.Fatalf("five_hour = %v", p)
	}
}

func TestParseClaudeUsageIneligible(t *testing.T) {
	state, err := parseClaudeUsage([]byte(`{"seven_day":{"utilization":51},"cedar_ember":{"eligible":false,"ineligible_reason":"cli_version","grants":[]}}`), t0)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Credits) != 0 || !strings.Contains(state.Note, "cli_version") || state.Limited {
		t.Fatalf("state = %+v", state)
	}
}

func TestParseCodex(t *testing.T) {
	usage := `{"rate_limit":{"allowed":false,"limit_reached":true,"primary_window":{"used_percent":100,"limit_window_seconds":604800,"reset_at":1796906742},"secondary_window":null}}`
	credits := `{"credits":[
	 {"id":"late","reset_type":"codex_rate_limits","is_supported_by_plan":true,"status":"available","expires_at":"2026-12-26T06:19:30.703783Z","title":"Full reset"},
	 {"id":"soon","reset_type":"codex_rate_limits","is_supported_by_plan":true,"status":"available","expires_at":"2026-12-12T22:47:55.871571Z","title":"Full reset"},
	 {"id":"used","reset_type":"codex_rate_limits","status":"redeemed","expires_at":"2026-12-30T00:00:00Z"},
	 {"id":"old","reset_type":"codex_rate_limits","status":"available","expires_at":"2026-12-01T00:00:00Z"},
	 {"id":"other","reset_type":"something_else","status":"available","expires_at":"2026-12-30T00:00:00Z"}]}`
	state, err := parseCodex([]byte(usage), []byte(credits), t0)
	if err != nil {
		t.Fatal(err)
	}
	if !state.Limited || strings.Join(state.Blocking, ",") != "weekly" {
		t.Fatalf("limited=%v blocking=%v", state.Limited, state.Blocking)
	}
	if len(state.Credits) != 2 || state.Credits[0].ID != "soon" || state.Credits[1].ID != "late" {
		t.Fatalf("credits = %+v", state.Credits)
	}
	if !state.Credits[0].covers(state.Blocking) {
		t.Fatal("a Codex credit clears every window")
	}
}

func TestAllLimitedWaitsWhileOneAccountStillServes(t *testing.T) {
	now := t0
	host := &fakeHost{
		auths: []Auth{claudeAuth("a", true), claudeAuth("b", false)},
		replies: map[string][]HTTPResponse{
			"GET a " + claudeUsageURL: ok(claudeUsageBody(100, 40, 60, "2026-12-10T22:00:00+00:00")),
			"GET b " + claudeUsageURL: ok(claudeUsageBody(20, 40, 60, "2026-12-10T22:00:00+00:00")),
		},
	}
	e := newTestEngine(t, host, DefaultConfig(), &now)
	plans, err := e.Tick(context.Background(), false)
	if err != nil || len(plans) != 0 {
		t.Fatalf("plans=%v err=%v, want none while b serves requests", plans, err)
	}
	if len(host.sent("POST", "reset_rate_limits")) != 0 {
		t.Fatal("a reset was spent")
	}
	if d := e.Status().Decisions["claude"]; !strings.Contains(d, "1 of 2 accounts limited") {
		t.Fatalf("decision = %q", d)
	}
}

func TestAllLimitedSpendsOneResetOnTheAccountLimitedLongest(t *testing.T) {
	now := t0
	host := &fakeHost{
		auths: []Auth{claudeAuth("a", true), claudeAuth("b", true)},
		replies: map[string][]HTTPResponse{
			// a is out for the week, b only for its 5-hour window.
			"GET a " + claudeUsageURL: {{Status: 200, Body: []byte(claudeUsageBody(30, 100, 60, "2026-12-10T22:00:00+00:00"))},
				{Status: 200, Body: []byte(claudeUsageBody(0, 0, 0, "2026-12-10T22:00:00+00:00"))}},
			"GET b " + claudeUsageURL: ok(claudeUsageBody(100, 40, 60, "2026-12-10T22:00:00+00:00")),
			redeemURL("a"):            ok(`{"result":"reset"}`),
		},
	}
	e := newTestEngine(t, host, DefaultConfig(), &now)
	plans, err := e.Tick(context.Background(), false)
	if err != nil || len(plans) != 1 || plans[0].Auth.AuthIndex != "a" || plans[0].Credit.ID != "full-reset" {
		t.Fatalf("plans=%+v err=%v, want the full reset on a", plans, err)
	}
	posts := host.sent("POST", "reset_rate_limits")
	if len(posts) != 1 {
		t.Fatalf("%d redeem requests, want 1", len(posts))
	}
	var body map[string]string
	_ = json.Unmarshal(posts[0].Body, &body)
	if body["program"] != "cedar_ember" || body["grant_id"] != "full-reset" || body["request_id"] == "" {
		t.Fatalf("redeem body = %v", body)
	}
	if posts[0].Headers["Authorization"] != "Bearer tok-a" || !strings.HasPrefix(posts[0].Headers["User-Agent"], "claude-cli/") {
		t.Fatalf("redeem headers = %v", posts[0].Headers)
	}
	if len(host.cooldowns) != 1 || host.cooldowns[0] != "a" {
		t.Fatalf("cooldowns cleared = %v, want a", host.cooldowns)
	}
	history := e.Status().History
	if len(history) != 1 || !history[0].Spent || history[0].Reason != "limit" {
		t.Fatalf("history = %+v", history)
	}

	// A minute later a is clear again, so nothing more is spent on b.
	now = now.Add(time.Minute)
	host.auths = []Auth{claudeAuth("a", false), claudeAuth("b", true)}
	if plans, _ := e.Tick(context.Background(), false); len(plans) != 0 {
		t.Fatalf("second tick planned %+v", plans)
	}
	if len(host.sent("POST", "reset_rate_limits")) != 1 {
		t.Fatal("a second reset was spent")
	}
}

func TestAllLimitedSkipsWhenOneAccountResetsSoon(t *testing.T) {
	now := time.Date(2026, 12, 3, 16, 10, 0, 0, time.UTC) // 20 minutes before b's 5-hour reset
	host := &fakeHost{
		auths: []Auth{claudeAuth("a", true), claudeAuth("b", true)},
		replies: map[string][]HTTPResponse{
			"GET a " + claudeUsageURL: ok(claudeUsageBody(30, 100, 60, "2026-12-10T22:00:00+00:00")),
			"GET b " + claudeUsageURL: ok(claudeUsageBody(100, 40, 60, "2026-12-10T22:00:00+00:00")),
		},
	}
	e := newTestEngine(t, host, DefaultConfig(), &now)
	if plans, _ := e.Tick(context.Background(), false); len(plans) != 0 {
		t.Fatalf("planned %+v, want to wait for b's reset", plans)
	}
	if d := e.Status().Decisions["claude"]; !strings.Contains(d, "resets by itself") {
		t.Fatalf("decision = %q", d)
	}
}

func TestPicksTheResetThatClearsTheBlockingWindow(t *testing.T) {
	// Only the weekly limit is hit. The Fable reset doesn't clear it, the full one does.
	state, _ := parseClaudeUsage([]byte(claudeUsageBody(10, 100, 50, "2027-06-01T00:00:00+00:00")), t0)
	v := &view{auth: claudeAuth("a", true), state: state, hasRead: true}
	c, found, why := pick(DefaultConfig(), newState(), ProviderClaude, v, v.pressure(DefaultConfig()), t0)
	if !found || c.ID != "full-reset" {
		t.Fatalf("picked %+v (%s), want the full reset even though the Fable reset expires sooner", c, why)
	}
}

func TestDryRunSpendsNothing(t *testing.T) {
	now := t0
	cfg := DefaultConfig()
	cfg.DryRun = true
	host := &fakeHost{
		auths: []Auth{claudeAuth("a", true)},
		replies: map[string][]HTTPResponse{
			"GET a " + claudeUsageURL: ok(claudeUsageBody(100, 40, 60, "2026-12-10T22:00:00+00:00")),
		},
	}
	e := newTestEngine(t, host, cfg, &now)
	plans, _ := e.Tick(context.Background(), false)
	if len(plans) != 1 {
		t.Fatalf("plans = %+v", plans)
	}
	if len(host.sent("POST", "")) != 0 || len(e.Status().History) != 0 {
		t.Fatal("dry run sent a redeem request")
	}
}

func TestModeOffAndAccountFilter(t *testing.T) {
	now := t0
	cfg := DefaultConfig()
	cfg.ClaudeMode = ModeOff
	cfg.UseBeforeExpiry = 0
	host := &fakeHost{
		auths: []Auth{claudeAuth("a", true)},
		replies: map[string][]HTTPResponse{
			"GET a " + claudeUsageURL: ok(claudeUsageBody(100, 40, 60, "2026-12-10T22:00:00+00:00")),
		},
	}
	e := newTestEngine(t, host, cfg, &now)
	if plans, _ := e.Tick(context.Background(), false); len(plans) != 0 {
		t.Fatalf("mode off planned %+v", plans)
	}

	cfg = DefaultConfig()
	cfg.Accounts = []string{"someone-else@example.com"}
	host.requests = nil
	e = newTestEngine(t, host, cfg, &now)
	if plans, _ := e.Tick(context.Background(), false); len(plans) != 0 || len(host.requests) != 0 {
		t.Fatalf("filtered-out account was read or planned: %+v %d", plans, len(host.requests))
	}
}

func TestExpiringResetIsSpentOnlyWhenItGivesSomethingBack(t *testing.T) {
	now := time.Date(2026, 12, 10, 21, 30, 0, 0, time.UTC) // 30 minutes before the full reset expires
	host := &fakeHost{
		auths: []Auth{claudeAuth("used", false), claudeAuth("idle", false)},
		replies: map[string][]HTTPResponse{
			"GET used " + claudeUsageURL: ok(claudeUsageBody(10, 62, 5, "2026-12-10T22:00:00+00:00")),
			"GET idle " + claudeUsageURL: ok(claudeUsageBody(3, 8, 1, "2026-12-10T22:00:00+00:00")),
			redeemURL("used"):            ok(`{"result":"reset"}`),
		},
	}
	e := newTestEngine(t, host, DefaultConfig(), &now)
	plans, _ := e.Tick(context.Background(), false)
	if len(plans) != 1 || plans[0].Auth.AuthIndex != "used" || plans[0].Reason != "expiry" || plans[0].Credit.ID != "full-reset" {
		t.Fatalf("plans = %+v, want only the well-used account's expiring reset", plans)
	}
}

func TestInconclusiveAnswerRetriesWithTheSameRequestID(t *testing.T) {
	now := t0
	host := &fakeHost{
		auths: []Auth{claudeAuth("a", true)},
		replies: map[string][]HTTPResponse{
			"GET a " + claudeUsageURL: ok(claudeUsageBody(100, 40, 60, "2026-12-10T22:00:00+00:00")),
			redeemURL("a"):            {{Status: 503, Body: []byte("busy")}, {Status: 200, Body: []byte(`{"result":"reset"}`)}},
		},
	}
	e := newTestEngine(t, host, DefaultConfig(), &now)
	e.Tick(context.Background(), false)
	if len(e.Status().History) != 0 {
		t.Fatal("an inconclusive answer was recorded as an outcome")
	}
	// Still backing off a minute later.
	now = now.Add(time.Minute)
	e.Tick(context.Background(), false)
	if n := len(host.sent("POST", "reset_rate_limits")); n != 1 {
		t.Fatalf("%d redeem requests during the back-off, want 1", n)
	}
	now = now.Add(5 * time.Minute)
	e.Tick(context.Background(), false)
	posts := host.sent("POST", "reset_rate_limits")
	if len(posts) != 2 {
		t.Fatalf("%d redeem requests, want the retry", len(posts))
	}
	var first, second map[string]string
	_ = json.Unmarshal(posts[0].Body, &first)
	_ = json.Unmarshal(posts[1].Body, &second)
	if first["request_id"] == "" || first["request_id"] != second["request_id"] {
		t.Fatalf("request ids %q and %q differ, so the retry could spend twice", first["request_id"], second["request_id"])
	}
	if h := e.Status().History; len(h) != 1 || !h[0].Spent {
		t.Fatalf("history = %+v", h)
	}
}

func TestDailyCapStopsFurtherSpending(t *testing.T) {
	cfg := DefaultConfig()
	st := newState()
	a := claudeAuth("a", true)
	st.Redeems["a"] = []time.Time{t0.Add(-3 * time.Hour), t0.Add(-2 * time.Hour)}
	if ok, why := allowed(cfg, st, ProviderClaude, a, Credit{ID: "x"}, t0); ok || !strings.Contains(why, "daily cap") {
		t.Fatalf("allowed=%v why=%q", ok, why)
	}
	st.Redeems["a"] = []time.Time{t0.Add(-2 * time.Minute)}
	if ok, _ := allowed(cfg, st, ProviderClaude, a, Credit{ID: "x"}, t0); ok {
		t.Fatal("allowed a second reset inside the minimum gap")
	}
}

func TestCodexLimitRedeemsWithAStableRequestID(t *testing.T) {
	now := t0
	auth := Auth{AuthIndex: "c", Provider: "codex", Email: "c@example.com", Unavailable: true}
	usage := `{"rate_limit":{"allowed":false,"limit_reached":true,"primary_window":{"used_percent":100,"limit_window_seconds":604800,"reset_at":1796906742}}}`
	credits := `{"credits":[{"id":"cred-1","reset_type":"codex_rate_limits","is_supported_by_plan":true,"status":"available","expires_at":"2026-12-12T22:47:55Z","title":"Full reset"}]}`
	host := &fakeHost{
		auths: []Auth{auth},
		replies: map[string][]HTTPResponse{
			"GET c " + codexAPI + "/usage":                             ok(usage),
			"GET c " + codexAPI + "/rate-limit-reset-credits":          ok(credits),
			"POST c " + codexAPI + "/rate-limit-reset-credits/consume": ok(`{"code":"reset"}`),
		},
	}
	e := newTestEngine(t, host, DefaultConfig(), &now)
	plans, err := e.Tick(context.Background(), false)
	if err != nil || len(plans) != 1 {
		t.Fatalf("plans=%+v err=%v", plans, err)
	}
	posts := host.sent("POST", "consume")
	if len(posts) != 1 {
		t.Fatalf("%d consume requests", len(posts))
	}
	var body map[string]string
	_ = json.Unmarshal(posts[0].Body, &body)
	if body["credit_id"] != "cred-1" || body["redeem_request_id"] != (Codex{}).RequestID(auth, Credit{ID: "cred-1"}) {
		t.Fatalf("consume body = %v", body)
	}
	if posts[0].Headers["Chatgpt-Account-Id"] != "acct-c" {
		t.Fatalf("headers = %v", posts[0].Headers)
	}
	if len(host.cooldowns) != 1 {
		t.Fatal("host cooldown was not cleared")
	}
}

func TestParseConfig(t *testing.T) {
	cfg, err := ParseConfig([]byte("enabled: true\npriority: 1\nclaude_mode: any-limited\ncodex_mode: off\nskip_if_resets_within: 45m\nuse_before_expiry: off\naccounts: [a@example.com]\nmax_redeems_per_day: 1\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Enabled || cfg.ClaudeMode != ModeAnyLimited || cfg.CodexMode != ModeOff || cfg.SkipIfResetsWithin != 45*time.Minute ||
		cfg.UseBeforeExpiry != 0 || len(cfg.Accounts) != 1 || cfg.MaxRedeemsPerDay != 1 {
		t.Fatalf("cfg = %+v", cfg)
	}
	for _, bad := range []string{"claude_mode: sometimes", "check_interval: 1s", "skip_if_resets_within: soon", "expiry_min_usage_percent: 140", "spend_when_left: 40", "max_redeems_per_day: 0"} {
		if _, err := ParseConfig([]byte(bad)); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	if def, _ := ParseConfig(nil); def.Enabled || def.ClaudeMode != ModeAllLimited {
		t.Fatalf("defaults = %+v", def)
	}
}

func TestStateSurvivesARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "state.json")
	st := newState()
	st.record(Record{At: t0, Provider: "claude", Account: "a", Credit: "full-reset", Outcome: OutcomeReset, Spent: true})
	st.Pending["claude|a|x"] = pending{RequestID: "abc", Attempts: 1}
	if err := st.Save(path); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadState(path)
	if err != nil || len(loaded.History) != 1 || loaded.Pending["claude|a|x"].RequestID != "abc" {
		t.Fatalf("loaded=%+v err=%v", loaded, err)
	}
	if empty, err := LoadState(filepath.Join(t.TempDir(), "missing.json")); err != nil || empty.Pending == nil {
		t.Fatalf("missing file: %+v %v", empty, err)
	}
}

func earlyConfig() Config {
	cfg := DefaultConfig()
	cfg.SpendWhenLeft = 2
	return cfg
}

func TestSpendWhenLeftSpendsBeforeTheLastAccountRunsOut(t *testing.T) {
	now := t0
	host := &fakeHost{
		auths: []Auth{claudeAuth("a", false), claudeAuth("b", true)},
		replies: map[string][]HTTPResponse{
			// a still serves at 98.5% of its 5-hour window; b is out of Fable for the week.
			"GET a " + claudeUsageURL: ok(claudeUsageBody(98.5, 40, 30, "2026-12-10T22:00:00+00:00")),
			"GET b " + claudeUsageURL: ok(claudeUsageBody(20, 60, 100, "2026-12-10T22:00:00+00:00")),
			redeemURL("b"):            ok(`{"result":"reset"}`),
		},
	}
	e := newTestEngine(t, host, earlyConfig(), &now)
	plans, err := e.Tick(context.Background(), false)
	if err != nil || len(plans) != 1 || plans[0].Auth.AuthIndex != "b" {
		t.Fatalf("plans=%+v err=%v, want one reset on b, which stays limited longest", plans, err)
	}
	if d := e.Status().Decisions["claude"]; !strings.Contains(d, "within 2% of a limit") {
		t.Fatalf("decision = %q", d)
	}
}

func TestSpendWhenLeftOffWaitsForTheLimit(t *testing.T) {
	now := t0
	host := &fakeHost{
		auths: []Auth{claudeAuth("a", false), claudeAuth("b", true)},
		replies: map[string][]HTTPResponse{
			"GET a " + claudeUsageURL: ok(claudeUsageBody(98.5, 40, 30, "2026-12-10T22:00:00+00:00")),
			"GET b " + claudeUsageURL: ok(claudeUsageBody(20, 60, 100, "2026-12-10T22:00:00+00:00")),
		},
	}
	e := newTestEngine(t, host, DefaultConfig(), &now)
	if plans, _ := e.Tick(context.Background(), false); len(plans) != 0 {
		t.Fatalf("planned %+v with spend_when_left off", plans)
	}
}

func TestSpendWhenLeftKeepsTheResetWhenTheProviderRefusesEarly(t *testing.T) {
	now := t0
	host := &fakeHost{
		auths: []Auth{claudeAuth("a", false)},
		replies: map[string][]HTTPResponse{
			"GET a " + claudeUsageURL: {
				{Status: 200, Body: []byte(claudeUsageBody(99, 40, 30, "2026-12-10T22:00:00+00:00"))},
				{Status: 200, Body: []byte(claudeUsageBody(99, 40, 30, "2026-12-10T22:00:00+00:00"))},
				{Status: 200, Body: []byte(claudeUsageBody(100, 40, 30, "2026-12-10T22:00:00+00:00"))},
			},
			redeemURL("a"): {{Status: 200, Body: []byte(`{"result":"not_limited"}`)}, {Status: 200, Body: []byte(`{"result":"reset"}`)}},
		},
	}
	e := newTestEngine(t, host, earlyConfig(), &now)
	if plans, _ := e.Tick(context.Background(), false); len(plans) != 1 || plans[0].Reason != "early" {
		t.Fatalf("plans=%+v, want one early spend", plans)
	}
	// Refused early: no more early tries on that reset.
	now = now.Add(time.Minute)
	if plans, _ := e.Tick(context.Background(), false); len(plans) != 0 {
		t.Fatalf("planned %+v right after an early refusal", plans)
	}
	// The real limit arrives minutes later: the same reset is still spendable.
	now = now.Add(2 * time.Minute)
	e.views["a"].auth.Unavailable = true
	host.auths[0].Unavailable = true
	e.views["a"].state.ReadAt = now.Add(-time.Hour)
	plans, _ := e.Tick(context.Background(), false)
	if len(plans) != 1 || plans[0].Reason != "limit" || plans[0].Credit.ID != "full-reset" {
		t.Fatalf("plans=%+v, want the full reset spent on the real limit", plans)
	}
	if n := len(host.sent("POST", "reset_rate_limits")); n != 2 {
		t.Fatalf("%d redeem requests, want 2", n)
	}
}

func TestNearLimitAccountsAreReadEveryCheck(t *testing.T) {
	now := t0
	host := &fakeHost{
		auths: []Auth{claudeAuth("a", false)},
		replies: map[string][]HTTPResponse{
			"GET a " + claudeUsageURL: ok(claudeUsageBody(91, 40, 30, "2026-12-10T22:00:00+00:00")),
		},
	}
	e := newTestEngine(t, host, earlyConfig(), &now)
	_, _ = e.Tick(context.Background(), false)
	now = now.Add(time.Minute)
	_, _ = e.Tick(context.Background(), false)
	if n := len(host.sent("GET", "usage")); n != 2 {
		t.Fatalf("%d usage reads, want one per check at 91%% used", n)
	}
	host.replies["GET a "+claudeUsageURL] = ok(claudeUsageBody(50, 40, 30, "2026-12-10T22:00:00+00:00"))
	now = now.Add(time.Minute)
	_, _ = e.Tick(context.Background(), false)
	now = now.Add(time.Minute)
	_, _ = e.Tick(context.Background(), false)
	if n := len(host.sent("GET", "usage")); n != 3 {
		t.Fatalf("%d usage reads, want the normal poll interval once usage drops", n)
	}
}

func TestThrottledReadsBackOffAndKeepTheLastState(t *testing.T) {
	now := t0
	host := &fakeHost{
		auths: []Auth{claudeAuth("a", false)},
		replies: map[string][]HTTPResponse{
			"GET a " + claudeUsageURL: {
				ok(claudeUsageBody(91, 40, 30, "2026-12-10T22:00:00+00:00"))[0],
				{Status: 429},
				ok(claudeUsageBody(92, 40, 30, "2026-12-10T22:00:00+00:00"))[0],
			},
		},
	}
	e := newTestEngine(t, host, earlyConfig(), &now)
	tick := func(d time.Duration) {
		now = now.Add(d)
		_, _ = e.Tick(context.Background(), false)
	}
	tick(0)
	tick(time.Minute) // throttled: wait 2 minutes
	st := e.Status().Accounts[0]
	if st.Error != "" || !st.Known || st.ThrottledUntil.IsZero() {
		t.Fatalf("a throttled read should keep the last state without an error: %+v", st)
	}
	tick(time.Minute)
	if n := len(host.sent("GET", "usage")); n != 2 {
		t.Fatalf("%d usage reads, want none while throttled", n)
	}
	tick(time.Minute)
	if n := len(host.sent("GET", "usage")); n != 3 {
		t.Fatalf("%d usage reads, want a retry once the backoff ends", n)
	}
	if st := e.Status().Accounts[0]; !st.ThrottledUntil.IsZero() {
		t.Fatalf("a good read should clear the throttle: %+v", st)
	}
	// Near a limit, reads keep the spacing the provider allowed.
	tick(time.Minute)
	if n := len(host.sent("GET", "usage")); n != 3 {
		t.Fatalf("%d usage reads, want the learned 2 minute spacing near a limit", n)
	}
	tick(time.Minute)
	if n := len(host.sent("GET", "usage")); n != 4 {
		t.Fatalf("%d usage reads, want a read after the learned spacing", n)
	}
}

func TestStateFileIsNotLoadedAsAnAccount(t *testing.T) {
	dir := t.TempDir()
	auths := []Auth{{AuthIndex: "a", Path: filepath.Join(dir, "claude-a.json")}}
	path := StatePath(Config{}, auths)
	if strings.HasSuffix(path, ".json") {
		t.Fatalf("state path %s ends in .json, which CLIProxyAPI loads as a credential", path)
	}
	legacy := filepath.Join(filepath.Dir(path), "state.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacy, []byte(`{"history":[{"credit":"old"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := LoadState(path)
	if err != nil || len(s.History) != 1 {
		t.Fatalf("legacy state not carried over: %v %+v", err, s.History)
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatalf("legacy state.json should be gone, stat: %v", err)
	}
}

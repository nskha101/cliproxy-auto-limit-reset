package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/nskha101/cliproxy-auto-limit-reset/internal/engine"
)

//go:embed status.html
var statusPage []byte

// Method names of the plugin RPC contract.
const (
	methodRegister           = "plugin.register"
	methodReconfigure        = "plugin.reconfigure"
	methodQuiesce            = "plugin.quiesce"
	methodShutdown           = "plugin.shutdown"
	methodManagementRegister = "management.register"
	methodManagementHandle   = "management.handle"

	hostAuthList      = "host.auth.list"
	hostAuthGet       = "host.auth.get"
	hostHTTPDo        = "host.http.do"
	hostLog           = "host.log"
	hostResetCooldown = "host.routing.reset_cooldown"
)

// upstreamTimeout bounds one host call. The host sets no deadline of its own on
// plugin HTTP requests, and a stuck call would stall every later check.
const upstreamTimeout = 45 * time.Second

var (
	workerMu sync.Mutex
	current  *engine.Engine
	stop     chan struct{}
	lastCfg  string
)

func handleMethod(method string, request []byte) ([]byte, error) {
	switch method {
	case methodRegister, methodReconfigure:
		if err := configure(request); err != nil {
			return nil, err
		}
		return okEnvelope(registration())
	case methodQuiesce, methodShutdown:
		stopWorker()
		return okEnvelope(map[string]any{})
	case methodManagementRegister:
		return okEnvelope(managementRoutes())
	case methodManagementHandle:
		return okEnvelope(handleManagement(request))
	}
	return errorEnvelope("unknown_method", "unknown method: "+method), nil
}

type configField struct {
	Name        string
	Type        string
	Default     any
	EnumValues  []string `json:",omitempty"`
	Description string
}

func registration() map[string]any {
	d := engine.DefaultConfig()
	modes := []string{string(engine.ModeOff), string(engine.ModeAllLimited), string(engine.ModeAnyLimited)}
	return map[string]any{
		"schema_version": schemaVersion,
		"metadata": map[string]any{
			"Name":             pluginName,
			"Version":          pluginVersion,
			"Author":           "nskha101",
			"GitHubRepository": repository,
			"ConfigFields": []configField{
				{Name: "dry_run", Type: "boolean", Default: false, Description: "Log what would be spent without spending anything."},
				{Name: "claude_mode", Type: "enum", Default: string(d.ClaudeMode), EnumValues: modes,
					Description: "When to spend a Claude reset on a limit: never (off), once every Claude account is limited (all-limited), or as soon as any account is (any-limited)."},
				{Name: "codex_mode", Type: "enum", Default: string(d.CodexMode), EnumValues: modes,
					Description: "The same choice for Codex accounts."},
				{Name: "skip_if_resets_within", Type: "string", Default: d.SkipIfResetsWithin.String(),
					Description: "Don't spend a reset when the limit lifts by itself this soon. A duration such as 30m, or off."},
				{Name: "use_before_expiry", Type: "string", Default: d.UseBeforeExpiry.String(),
					Description: "Spend a reset this long before it expires, so it isn't wasted. A duration such as 1h, or off."},
				{Name: "expiry_min_usage_percent", Type: "number", Default: d.ExpiryMinUsagePercent,
					Description: "Only spend an expiring reset when a window it clears is at least this percent used."},
				{Name: "spend_when_left", Type: "number", Default: d.SpendWhenLeft,
					Description: "Count a limit with this many percent or less left as reached, so the reset is spent just before the last account runs out instead of after. 0 waits for the provider to report the limit."},
				{Name: "accounts", Type: "array", Default: []string{},
					Description: "Limit the plugin to these accounts (email, credential file name or auth index). Empty means all Claude and Codex accounts."},
				{Name: "max_redeems_per_day", Type: "integer", Default: d.MaxRedeemsPerDay,
					Description: "Most resets to spend on one account in 24 hours."},
				{Name: "min_redeem_gap", Type: "string", Default: d.MinRedeemGap.String(),
					Description: "Shortest time between two resets on one account."},
				{Name: "check_interval", Type: "string", Default: d.CheckInterval.String(),
					Description: "How often the rules run."},
				{Name: "poll_interval", Type: "string", Default: d.PollInterval.String(),
					Description: "How often a healthy account's usage is read from the provider."},
				{Name: "claude_cli_version", Type: "string", Default: d.ClaudeCLIVersion,
					Description: "Claude Code version sent to Anthropic. Raise it if accounts show as not eligible because of cli_version."},
				{Name: "state_dir", Type: "string", Default: "",
					Description: "Absolute folder for the plugin's history and retry state. Defaults to plugin-state/auto-limit-reset beside the credential files."},
			},
		},
		"capabilities": map[string]any{"management_api": true},
	}
}

// configure applies the config the host sent and (re)starts the worker.
func configure(raw []byte) error {
	var req struct {
		ConfigYAML []byte `json:"config_yaml"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &req); err != nil {
			return fmt.Errorf("decode lifecycle request: %w", err)
		}
	}
	cfg, err := engine.ParseConfig(req.ConfigYAML)
	if err != nil {
		// Running with half-understood rules could spend a reset the owner meant
		// to keep, so a bad config stops the worker instead.
		stopWorker()
		host{}.Log("error", "auto-limit-reset: config rejected, plugin is idle: "+err.Error(), nil)
		return err
	}

	workerMu.Lock()
	defer workerMu.Unlock()
	if current != nil && string(req.ConfigYAML) == lastCfg {
		return nil
	}
	lastCfg = string(req.ConfigYAML)
	if stop != nil {
		close(stop)
		stop = nil
	}
	if current != nil {
		current.SetConfig(cfg)
	} else {
		current = engine.New(host{}, cfg, nil, "", nil)
	}
	if !cfg.Enabled {
		return nil
	}
	stop = make(chan struct{})
	go run(current, cfg, stop)
	return nil
}

func stopWorker() {
	workerMu.Lock()
	defer workerMu.Unlock()
	if stop != nil {
		close(stop)
		stop = nil
	}
}

// run ticks the engine until stopped. The state file is located on the first
// tick, because the host's account list isn't ready while it is still loading plugins.
func run(e *engine.Engine, cfg engine.Config, done <-chan struct{}) {
	h := host{}
	select {
	case <-done:
		return
	case <-time.After(15 * time.Second):
	}
	located := false
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-done:
			return
		case <-timer.C:
		}
		if !located {
			ctx, cancel := context.WithTimeout(context.Background(), upstreamTimeout)
			auths, err := h.ListAuths(ctx)
			cancel()
			if err == nil {
				path := engine.StatePath(cfg, auths)
				state, errLoad := engine.LoadState(path)
				if errLoad != nil {
					h.Log("error", "auto-limit-reset: state file unreadable, starting with an empty history", map[string]any{"path": path, "error": errLoad.Error()})
				}
				e.UseState(state, path)
				located = true
				mode := "live"
				if cfg.DryRun {
					mode = "dry run"
				}
				h.Log("info", fmt.Sprintf("auto-limit-reset %s running (%s): claude=%s codex=%s", pluginVersion, mode, cfg.ClaudeMode, cfg.CodexMode), map[string]any{"state": path})
			}
		}
		if located {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			if _, err := e.Tick(ctx, false); err != nil {
				h.Log("warn", "auto-limit-reset: check failed: "+err.Error(), nil)
			}
			cancel()
		}
		timer.Reset(cfg.CheckInterval)
	}
}

// host implements engine.Host on top of the CLIProxyAPI callbacks.
type host struct{}

func (host) ListAuths(ctx context.Context) ([]engine.Auth, error) {
	raw, err := callWithDeadline(ctx, hostAuthList, map[string]any{})
	if err != nil {
		return nil, err
	}
	var resp struct {
		Files []struct {
			ID             string    `json:"id"`
			AuthIndex      string    `json:"auth_index"`
			Name           string    `json:"name"`
			Type           string    `json:"type"`
			Provider       string    `json:"provider"`
			Status         string    `json:"status"`
			Disabled       bool      `json:"disabled"`
			Unavailable    bool      `json:"unavailable"`
			Path           string    `json:"path"`
			NextRetryAfter time.Time `json:"next_retry_after"`
			Email          string    `json:"email"`
		} `json:"files"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("decode account list: %w", err)
	}
	auths := make([]engine.Auth, 0, len(resp.Files))
	for _, f := range resp.Files {
		provider := f.Provider
		if provider == "" {
			provider = f.Type
		}
		auths = append(auths, engine.Auth{
			AuthIndex: f.AuthIndex, ID: f.ID, Name: f.Name, Provider: provider, Email: f.Email,
			Disabled: f.Disabled, Unavailable: f.Unavailable, Status: f.Status,
			NextRetryAfter: f.NextRetryAfter, Path: f.Path,
		})
	}
	return auths, nil
}

func (host) AuthJSON(ctx context.Context, authIndex string) (json.RawMessage, error) {
	raw, err := callWithDeadline(ctx, hostAuthGet, map[string]string{"auth_index": authIndex})
	if err != nil {
		return nil, err
	}
	var resp struct {
		JSON json.RawMessage `json:"json"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("decode credential: %w", err)
	}
	return resp.JSON, nil
}

func (host) Do(ctx context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error) {
	headers := map[string][]string{}
	for k, v := range req.Headers {
		headers[k] = []string{v}
	}
	raw, err := callWithDeadline(ctx, hostHTTPDo, map[string]any{
		"method": req.Method, "url": req.URL, "headers": headers, "body": req.Body,
	})
	if err != nil {
		return engine.HTTPResponse{}, err
	}
	// The host encodes its response struct without JSON tags.
	var resp struct {
		StatusCode int
		Body       []byte
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return engine.HTTPResponse{}, fmt.Errorf("decode upstream reply: %w", err)
	}
	return engine.HTTPResponse{Status: resp.StatusCode, Body: resp.Body}, nil
}

func (host) ResetCooldown(ctx context.Context, authIndex string) error {
	_, err := callWithDeadline(ctx, hostResetCooldown, map[string]string{"auth_index": authIndex})
	return err
}

func (host) Log(level, message string, fields map[string]any) {
	_, _ = callHost(hostLog, map[string]any{"level": level, "message": message, "fields": fields})
}

// callWithDeadline gives up on a host call that outlives the timeout. The call
// itself can't be interrupted, so it finishes in the background and is dropped.
func callWithDeadline(ctx context.Context, method string, payload any) (json.RawMessage, error) {
	type result struct {
		raw json.RawMessage
		err error
	}
	done := make(chan result, 1)
	go func() {
		raw, err := callHost(method, payload)
		done <- result{raw, err}
	}()
	timer := time.NewTimer(upstreamTimeout)
	defer timer.Stop()
	select {
	case r := <-done:
		return r.raw, r.err
	case <-timer.C:
		return nil, fmt.Errorf("%s gave no answer within %s", method, upstreamTimeout)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// ── management API and status page ──────────────────────────────────────────

type route struct {
	Method string
	Path   string
}

type resource struct {
	Path        string
	Menu        string
	Description string
}

func managementRoutes() map[string]any {
	return map[string]any{
		"Routes": []route{
			{Method: http.MethodGet, Path: "/plugins/" + pluginID + "/status"},
			{Method: http.MethodPost, Path: "/plugins/" + pluginID + "/check"},
		},
		"Resources": []resource{{
			Path:        "/status",
			Menu:        pluginName,
			Description: "Banked Claude and Codex limit resets, and what the plugin did with them.",
		}},
	}
}

type managementResponse struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
}

func respondJSON(status int, v any) managementResponse {
	raw, _ := json.Marshal(v)
	return managementResponse{StatusCode: status, Headers: http.Header{"Content-Type": []string{"application/json"}}, Body: raw}
}

func handleManagement(raw []byte) managementResponse {
	var req struct {
		Method string
		Path   string
		Query  map[string][]string
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return respondJSON(http.StatusBadRequest, map[string]string{"error": "invalid management request"})
	}
	path := strings.TrimRight(req.Path, "/")
	// Resource routes are served to a browser without the management key, so
	// they return only the static page. The page fetches data with the key.
	if strings.Contains(path, "/v0/resource/") {
		if req.Method == http.MethodGet && strings.HasSuffix(path, "/status") {
			return managementResponse{StatusCode: http.StatusOK, Body: statusPage, Headers: http.Header{
				"Content-Type":  []string{"text/html; charset=utf-8"},
				"Cache-Control": []string{"no-store"},
			}}
		}
		return respondJSON(http.StatusNotFound, map[string]string{"error": "not found"})
	}

	workerMu.Lock()
	e := current
	workerMu.Unlock()
	if e == nil {
		return respondJSON(http.StatusServiceUnavailable, map[string]string{"error": "plugin is not configured yet"})
	}
	switch {
	case req.Method == http.MethodGet && strings.HasSuffix(path, "/status"):
		return respondJSON(http.StatusOK, statusBody(e))
	case req.Method == http.MethodPost && strings.HasSuffix(path, "/check"):
		// A check from the page never spends anything unless asked to in so many words.
		live := len(req.Query["live"]) > 0 && req.Query["live"][0] == "true"
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		plans, err := e.Tick(ctx, !live)
		body := statusBody(e)
		body["plans"] = describe(plans)
		if err != nil {
			body["check_error"] = err.Error()
		}
		return respondJSON(http.StatusOK, body)
	}
	return respondJSON(http.StatusNotFound, map[string]string{"error": "not found"})
}

func statusBody(e *engine.Engine) map[string]any {
	return map[string]any{"version": pluginVersion, "status": e.Status()}
}

func describe(plans []engine.Plan) []map[string]string {
	out := make([]map[string]string, 0, len(plans))
	for _, p := range plans {
		label := p.Credit.Label
		if label == "" {
			label = p.Credit.ID
		}
		out = append(out, map[string]string{
			"provider": p.Provider, "account": p.Auth.Label(), "credit": label, "reason": p.Reason, "why": p.Why,
		})
	}
	return out
}

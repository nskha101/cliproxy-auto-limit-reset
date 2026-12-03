// dryrun runs the plugin's rules against a live CLIProxyAPI through its
// management API and prints what it would spend. It never redeems anything, so
// it is a safe way to see how a config behaves before enabling the plugin.
//
//	CPA_URL=http://127.0.0.1:8317 CPA_MANAGEMENT_KEY=... go run ./cmd/dryrun [config.yaml]
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/nskha101/cliproxy-auto-limit-reset/internal/engine"
)

// managementHost implements engine.Host over the management API. Upstream
// requests go through the proxy's api-call endpoint, so the account tokens stay
// on the proxy and the traffic leaves from the same place the plugin's would.
type managementHost struct {
	base string
	key  string
	http *http.Client
}

func (m managementHost) call(ctx context.Context, method, path string, body any, out any) error {
	var reader io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, m.base+"/v0/management/"+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+m.key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := m.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("management API %s: HTTP %d %s", path, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

func (m managementHost) ListAuths(ctx context.Context) ([]engine.Auth, error) {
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
	if err := m.call(ctx, http.MethodGet, "auth-files", nil, &resp); err != nil {
		return nil, err
	}
	auths := make([]engine.Auth, 0, len(resp.Files))
	for _, f := range resp.Files {
		provider := f.Provider
		if provider == "" {
			provider = f.Type
		}
		auths = append(auths, engine.Auth{
			AuthIndex: f.AuthIndex, ID: f.ID, Name: f.Name, Provider: provider, Email: f.Email,
			Disabled: f.Disabled, Unavailable: f.Unavailable, Status: f.Status, NextRetryAfter: f.NextRetryAfter, Path: f.Path,
		})
	}
	return auths, nil
}

// AuthJSON returns the credential file with the token swapped for the
// placeholder the proxy fills in, so the real token never reaches this tool.
func (m managementHost) AuthJSON(ctx context.Context, authIndex string) (json.RawMessage, error) {
	auths, err := m.ListAuths(ctx)
	if err != nil {
		return nil, err
	}
	for _, a := range auths {
		if a.AuthIndex != authIndex {
			continue
		}
		var doc map[string]any
		if err := m.call(ctx, http.MethodGet, "auth-files/download?name="+url.QueryEscape(a.Name), nil, &doc); err != nil {
			return nil, err
		}
		doc["access_token"] = "$TOKEN$"
		delete(doc, "refresh_token")
		return json.Marshal(doc)
	}
	return nil, fmt.Errorf("no account with auth index %s", authIndex)
}

func (m managementHost) Do(ctx context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error) {
	if req.Method != http.MethodGet {
		return engine.HTTPResponse{}, fmt.Errorf("dryrun refuses to send %s %s", req.Method, req.URL)
	}
	var resp struct {
		StatusCode int    `json:"status_code"`
		Body       string `json:"body"`
	}
	err := m.call(ctx, http.MethodPost, "api-call", map[string]any{
		"auth_index": req.AuthIndex, "method": req.Method, "url": req.URL, "header": req.Headers,
	}, &resp)
	return engine.HTTPResponse{Status: resp.StatusCode, Body: []byte(resp.Body)}, err
}

func (managementHost) ResetCooldown(context.Context, string) error { return nil }

func (managementHost) Log(level, message string, _ map[string]any) {
	fmt.Printf("  [%s] %s\n", level, message)
}

func main() {
	base := strings.TrimRight(os.Getenv("CPA_URL"), "/")
	key := os.Getenv("CPA_MANAGEMENT_KEY")
	if base == "" || key == "" {
		fmt.Fprintln(os.Stderr, "set CPA_URL and CPA_MANAGEMENT_KEY")
		os.Exit(2)
	}
	var raw []byte
	if len(os.Args) > 1 {
		data, err := os.ReadFile(os.Args[1])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		raw = data
	}
	cfg, err := engine.ParseConfig(raw)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		os.Exit(2)
	}
	cfg.DryRun = true

	host := managementHost{base: base, key: key, http: &http.Client{Timeout: 45 * time.Second}}
	e := engine.New(host, cfg, nil, "", nil)
	plans, err := e.Tick(context.Background(), true)
	if err != nil {
		fmt.Fprintln(os.Stderr, "check failed:", err)
		os.Exit(1)
	}
	status := e.Status()
	for _, a := range status.Accounts {
		fmt.Printf("%s (%s)\n", a.Account, a.Provider)
		if a.Error != "" {
			fmt.Printf("  read failed: %s\n", a.Error)
			continue
		}
		state := "serving"
		if a.State.Limited {
			state = "LIMITED on " + strings.Join(a.State.Blocking, ", ")
		}
		fmt.Printf("  %s\n", state)
		for _, w := range a.State.Windows {
			fmt.Printf("  %-28s %3.0f%%  resets %s\n", w.Key, w.Percent, local(w.ResetsAt))
		}
		if len(a.State.Credits) == 0 {
			note := a.State.Note
			if note == "" {
				note = "no banked resets"
			}
			fmt.Printf("  %s\n", note)
		}
		for _, c := range a.State.Credits {
			clears := "everything"
			if c.Clears != nil {
				clears = strings.Join(c.Clears, ", ")
			}
			fmt.Printf("  reset: %s (expires %s, clears %s)\n", name(c), local(c.ExpiresAt), clears)
		}
	}
	fmt.Println()
	for provider, decision := range status.Decisions {
		fmt.Printf("%s: %s\n", provider, decision)
	}
	fmt.Println()
	if len(plans) == 0 {
		fmt.Println("Nothing would be spent right now.")
		return
	}
	for _, p := range plans {
		fmt.Printf("Would spend %q on %s (%s): %s\n", name(p.Credit), p.Auth.Label(), p.Provider, p.Why)
	}
}

func name(c engine.Credit) string {
	if c.Label != "" {
		return c.Label
	}
	return c.ID
}

func local(t time.Time) string {
	if t.IsZero() {
		return "unknown"
	}
	return t.Local().Format("Mon Jan 2 3:04 PM")
}

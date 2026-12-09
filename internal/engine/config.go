package engine

import (
	"fmt"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Mode says when a provider's banked resets may be spent because of a limit.
type Mode string

const (
	// ModeOff never spends a reset because of a limit.
	ModeOff Mode = "off"
	// ModeAllLimited spends one reset once every account of the provider is limited.
	ModeAllLimited Mode = "all-limited"
	// ModeAnyLimited spends a reset on each account as soon as it is limited.
	ModeAnyLimited Mode = "any-limited"
)

// Config is the plugin's section of the host config (plugins.configs.auto-limit-reset).
type Config struct {
	Enabled bool
	DryRun  bool

	ClaudeMode Mode
	CodexMode  Mode

	// SkipIfResetsWithin leaves a limit alone when it lifts by itself this soon.
	SkipIfResetsWithin time.Duration
	// UseBeforeExpiry spends a reset this long before it expires. Zero disables it.
	UseBeforeExpiry time.Duration
	// ExpiryMinUsagePercent is the least usage a window needs before an expiring
	// reset is spent on it.
	ExpiryMinUsagePercent float64
	// SpendWhenLeft counts a window with this many percent or less left as used
	// up, so the limit rules fire just before the last account runs out instead
	// of after. Zero waits for the provider to report the limit.
	SpendWhenLeft float64

	// Accounts limits the plugin to these accounts (email, file name or auth
	// index). Empty means every Claude and Codex account.
	Accounts []string

	CheckInterval time.Duration
	// PollInterval is how often each account's usage is read upstream when the
	// host reports nothing wrong with it.
	PollInterval time.Duration

	MaxRedeemsPerDay int
	MinRedeemGap     time.Duration

	// ClaudeCLIVersion goes in the User-Agent of Claude requests. Anthropic
	// withholds reset grants from versions it considers too old.
	ClaudeCLIVersion string

	StateDir string

	// ClaudeAPIBase and CodexAPIBase replace the provider endpoints. They exist
	// so the plugin can be exercised against a stand-in server without touching
	// real resets.
	ClaudeAPIBase string
	CodexAPIBase  string
}

// DefaultConfig returns the settings used for any key the host config omits.
func DefaultConfig() Config {
	return Config{
		ClaudeMode:            ModeAllLimited,
		CodexMode:             ModeAllLimited,
		SkipIfResetsWithin:    30 * time.Minute,
		UseBeforeExpiry:       time.Hour,
		ExpiryMinUsagePercent: 20,
		CheckInterval:         time.Minute,
		PollInterval:          10 * time.Minute,
		MaxRedeemsPerDay:      2,
		MinRedeemGap:          10 * time.Minute,
		ClaudeCLIVersion:      "2.1.333",
	}
}

type rawConfig struct {
	Enabled               *bool    `yaml:"enabled"`
	DryRun                *bool    `yaml:"dry_run"`
	ClaudeMode            *string  `yaml:"claude_mode"`
	CodexMode             *string  `yaml:"codex_mode"`
	SkipIfResetsWithin    *string  `yaml:"skip_if_resets_within"`
	UseBeforeExpiry       *string  `yaml:"use_before_expiry"`
	ExpiryMinUsagePercent *float64 `yaml:"expiry_min_usage_percent"`
	SpendWhenLeft         *float64 `yaml:"spend_when_left"`
	Accounts              []string `yaml:"accounts"`
	CheckInterval         *string  `yaml:"check_interval"`
	PollInterval          *string  `yaml:"poll_interval"`
	MaxRedeemsPerDay      *int     `yaml:"max_redeems_per_day"`
	MinRedeemGap          *string  `yaml:"min_redeem_gap"`
	ClaudeCLIVersion      *string  `yaml:"claude_cli_version"`
	StateDir              *string  `yaml:"state_dir"`
	ClaudeAPIBase         *string  `yaml:"claude_api_base"`
	CodexAPIBase          *string  `yaml:"codex_api_base"`
}

// ParseConfig reads the YAML the host passes at register and reconfigure. A bad
// value is an error rather than a silent default, because this plugin spends
// something that can't be given back.
func ParseConfig(data []byte) (Config, error) {
	cfg := DefaultConfig()
	if len(strings.TrimSpace(string(data))) == 0 {
		return cfg, nil
	}
	var raw rawConfig
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return cfg, fmt.Errorf("parse config: %w", err)
	}
	if raw.Enabled != nil {
		cfg.Enabled = *raw.Enabled
	}
	if raw.DryRun != nil {
		cfg.DryRun = *raw.DryRun
	}
	var err error
	if cfg.ClaudeMode, err = parseMode("claude_mode", raw.ClaudeMode, cfg.ClaudeMode); err != nil {
		return cfg, err
	}
	if cfg.CodexMode, err = parseMode("codex_mode", raw.CodexMode, cfg.CodexMode); err != nil {
		return cfg, err
	}
	durations := []struct {
		name string
		raw  *string
		dst  *time.Duration
		min  time.Duration
	}{
		{"skip_if_resets_within", raw.SkipIfResetsWithin, &cfg.SkipIfResetsWithin, 0},
		{"use_before_expiry", raw.UseBeforeExpiry, &cfg.UseBeforeExpiry, 0},
		{"check_interval", raw.CheckInterval, &cfg.CheckInterval, 30 * time.Second},
		{"poll_interval", raw.PollInterval, &cfg.PollInterval, 2 * time.Minute},
		{"min_redeem_gap", raw.MinRedeemGap, &cfg.MinRedeemGap, time.Minute},
	}
	for _, d := range durations {
		if d.raw == nil {
			continue
		}
		v, errParse := parseDuration(*d.raw)
		if errParse != nil {
			return cfg, fmt.Errorf("%s: %w", d.name, errParse)
		}
		if v < d.min {
			return cfg, fmt.Errorf("%s: %s is below the minimum of %s", d.name, v, d.min)
		}
		*d.dst = v
	}
	if raw.ExpiryMinUsagePercent != nil {
		if *raw.ExpiryMinUsagePercent < 0 || *raw.ExpiryMinUsagePercent > 100 {
			return cfg, fmt.Errorf("expiry_min_usage_percent: %v is not between 0 and 100", *raw.ExpiryMinUsagePercent)
		}
		cfg.ExpiryMinUsagePercent = *raw.ExpiryMinUsagePercent
	}
	if raw.SpendWhenLeft != nil {
		// Past a quarter of a window this stops being "just before the limit" and
		// starts spending resets that would mostly go unused.
		if *raw.SpendWhenLeft < 0 || *raw.SpendWhenLeft > 25 {
			return cfg, fmt.Errorf("spend_when_left: %v is not between 0 and 25", *raw.SpendWhenLeft)
		}
		cfg.SpendWhenLeft = *raw.SpendWhenLeft
	}
	if raw.MaxRedeemsPerDay != nil {
		if *raw.MaxRedeemsPerDay < 1 {
			return cfg, fmt.Errorf("max_redeems_per_day: must be at least 1 (use the modes to turn redeeming off)")
		}
		cfg.MaxRedeemsPerDay = *raw.MaxRedeemsPerDay
	}
	for _, a := range raw.Accounts {
		if a = strings.TrimSpace(a); a != "" {
			cfg.Accounts = append(cfg.Accounts, a)
		}
	}
	if raw.ClaudeCLIVersion != nil && strings.TrimSpace(*raw.ClaudeCLIVersion) != "" {
		cfg.ClaudeCLIVersion = strings.TrimSpace(*raw.ClaudeCLIVersion)
	}
	if raw.StateDir != nil {
		cfg.StateDir = strings.TrimSpace(*raw.StateDir)
	}
	if raw.ClaudeAPIBase != nil {
		cfg.ClaudeAPIBase = strings.TrimRight(strings.TrimSpace(*raw.ClaudeAPIBase), "/")
	}
	if raw.CodexAPIBase != nil {
		cfg.CodexAPIBase = strings.TrimRight(strings.TrimSpace(*raw.CodexAPIBase), "/")
	}
	return cfg, nil
}

func parseMode(name string, raw *string, fallback Mode) (Mode, error) {
	if raw == nil {
		return fallback, nil
	}
	switch m := Mode(strings.ToLower(strings.TrimSpace(*raw))); m {
	case ModeOff, ModeAllLimited, ModeAnyLimited:
		return m, nil
	}
	return fallback, fmt.Errorf("%s: %q is not one of off, all-limited, any-limited", name, *raw)
}

// parseDuration accepts Go durations ("90m") plus "off" and "0" for disabled.
func parseDuration(s string) (time.Duration, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	switch s {
	case "", "0", "off", "never":
		return 0, nil
	}
	if strings.HasSuffix(s, "d") {
		if days, err := time.ParseDuration(strings.TrimSuffix(s, "d") + "h"); err == nil {
			return days * 24, nil
		}
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("%q is not a duration such as 30m or 2h", s)
	}
	if v < 0 {
		return 0, fmt.Errorf("%q is negative", s)
	}
	return v, nil
}

func (c Config) claudeAPI() string {
	if c.ClaudeAPIBase != "" {
		return c.ClaudeAPIBase
	}
	return claudeAPI
}

func (c Config) codexAPI() string {
	if c.CodexAPIBase != "" {
		return c.CodexAPIBase
	}
	return codexAPI
}

// mode returns the limit rule for a provider.
func (c Config) mode(provider string) Mode {
	switch provider {
	case ProviderClaude:
		return c.ClaudeMode
	case ProviderCodex:
		return c.CodexMode
	}
	return ModeOff
}

// includes reports whether the account passes the accounts filter.
func (c Config) includes(a Auth) bool {
	if len(c.Accounts) == 0 {
		return true
	}
	for _, want := range c.Accounts {
		if strings.EqualFold(want, a.Email) || strings.EqualFold(want, a.Name) ||
			strings.EqualFold(want, a.ID) || want == a.AuthIndex {
			return true
		}
	}
	return false
}

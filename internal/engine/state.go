package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// Record is one redeem attempt that got a definite answer.
type Record struct {
	At       time.Time `json:"at"`
	Provider string    `json:"provider"`
	Account  string    `json:"account"`
	Credit   string    `json:"credit"`
	Label    string    `json:"label,omitempty"`
	// Reason is the rule that fired: "limit" or "expiry".
	Reason  string  `json:"reason"`
	Outcome Outcome `json:"outcome"`
	Detail  string  `json:"detail,omitempty"`
	// Spent is true when the reset was used up.
	Spent bool `json:"spent"`
}

// pending is a redemption that was sent without a definite answer yet. Its
// request id is reused until upstream confirms or refuses.
type pending struct {
	RequestID string    `json:"request_id"`
	Attempts  int       `json:"attempts"`
	NextTry   time.Time `json:"next_try"`
}

// State is everything the engine keeps across restarts.
type State struct {
	History []Record           `json:"history"`
	Pending map[string]pending `json:"pending"`
	// Blocked holds credits to leave alone until a time, after upstream refused them.
	Blocked map[string]time.Time `json:"blocked"`
	// Redeems lists recent spends per account, for the daily cap and the gap.
	Redeems map[string][]time.Time `json:"redeems"`
}

const historyLimit = 200

func newState() *State {
	return &State{Pending: map[string]pending{}, Blocked: map[string]time.Time{}, Redeems: map[string][]time.Time{}}
}

// LoadState reads the state file. A missing file is an empty state.
// stateFile is the state file's name. It must not end in .json: CLIProxyAPI loads
// every .json file under the credential folder as an account, and the default
// state folder sits inside it.
const stateFile = "state.store"

// legacyStateFile is the name versions up to 0.1.3 used, which the proxy listed
// as an account with an unknown provider.
const legacyStateFile = "state.json"

func LoadState(path string) (*State, error) {
	s := newState()
	if filepath.Base(path) == stateFile {
		legacy := filepath.Join(filepath.Dir(path), legacyStateFile)
		if _, err := os.Stat(path); os.IsNotExist(err) {
			if _, err := os.Stat(legacy); err == nil {
				if err := os.Rename(legacy, path); err != nil {
					return s, err
				}
			}
		}
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(data, s); err != nil {
		return newState(), err
	}
	if s.Pending == nil {
		s.Pending = map[string]pending{}
	}
	if s.Blocked == nil {
		s.Blocked = map[string]time.Time{}
	}
	if s.Redeems == nil {
		s.Redeems = map[string][]time.Time{}
	}
	return s, nil
}

// Save writes the state file through a temporary file, so a crash can't leave it half written.
func (s *State) Save(path string) error {
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (s *State) record(r Record) {
	s.History = append(s.History, r)
	if len(s.History) > historyLimit {
		s.History = s.History[len(s.History)-historyLimit:]
	}
}

// prune drops entries that no longer affect any decision.
func (s *State) prune(now time.Time) {
	for key, until := range s.Blocked {
		if !until.After(now) {
			delete(s.Blocked, key)
		}
	}
	for account, times := range s.Redeems {
		kept := times[:0]
		for _, t := range times {
			if now.Sub(t) < 24*time.Hour {
				kept = append(kept, t)
			}
		}
		if len(kept) == 0 {
			delete(s.Redeems, account)
		} else {
			s.Redeems[account] = kept
		}
	}
}

// StatePath picks where the state file lives: the configured directory, else a
// folder beside the host's credential files, else the user config directory.
func StatePath(cfg Config, auths []Auth) string {
	if cfg.StateDir != "" && filepath.IsAbs(cfg.StateDir) {
		return filepath.Join(cfg.StateDir, stateFile)
	}
	for _, a := range auths {
		if a.Path != "" && filepath.IsAbs(a.Path) {
			// Credential folders are the part of a deployment that is kept across
			// upgrades and container rebuilds, so state stored beside them survives too.
			return filepath.Join(filepath.Dir(a.Path), "plugin-state", "auto-limit-reset", stateFile)
		}
	}
	dir, err := os.UserConfigDir()
	if err != nil || dir == "" {
		dir = "."
	}
	return filepath.Join(dir, "CLIProxyAPI", "auto-limit-reset", stateFile)
}

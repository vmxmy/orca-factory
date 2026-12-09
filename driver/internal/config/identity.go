package config

import (
	"errors"
	"net/url"
	"os"
	"slices"
	"sort"
	"strings"
)

// FeishuBase accepts a base token or a Base URL whose path carries /base/<token>.
func FeishuBase(raw string) (token, baseURL string, err error) {
	if !strings.Contains(raw, "/") {
		if raw == "" {
			return "", "", errors.New("AGENT_FEISHU_BASE required")
		}
		return raw, "", nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return "", "", errors.New("invalid AGENT_FEISHU_BASE URL")
	}
	segments := strings.Split(strings.Trim(u.Path, "/"), "/")
	i := slices.Index(segments, "base")
	if i < 0 || i+1 >= len(segments) || segments[i+1] == "" {
		return "", "", errors.New("AGENT_FEISHU_BASE URL lacks /base/<token>")
	}
	token = segments[i+1]
	return token, u.Scheme + "://" + u.Host + "/base/" + token, nil
}

// LedgerIdentityKeys select a repository's ledger backend and target project.
// A repository's bound GitHub/Feishu client keeps using the value it
// started with, so a hot reload of agent-graph.env (OF-45) must never swap
// one of these underneath a live client; the repository keeps its old
// configuration until serve restarts.
var LedgerIdentityKeys = []string{
	"AGENT_ISSUE_BACKEND",
	"AGENT_FEISHU_BASE",
	"AGENT_FEISHU_PROJECT",
	"AGENT_GH_REPO",
}

// LedgerEnv reads LedgerIdentityKeys, AGENT_GH_API_URL, and AGENT_PROFILE from
// the process environment, applies the selected profile for unset keys, and
// returns only the five ledger keys (with unset keys set to empty string).
// It loads driver.toml first: profile validation checks fallback agents
// against the agents that file registers, as serve does.
func LedgerEnv() (map[string]string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	if _, err := LoadMachine(home); err != nil {
		return nil, err
	}
	raw := make(map[string]string, len(LedgerIdentityKeys)+2)
	for _, key := range append(append([]string(nil), LedgerIdentityKeys...), "AGENT_GH_API_URL", "AGENT_PROFILE") {
		if value, ok := os.LookupEnv(key); ok {
			raw[key] = value
		}
	}
	if _, _, err := ApplyProfile(raw); err != nil {
		return nil, err
	}
	env := make(map[string]string, len(LedgerIdentityKeys)+1)
	for _, key := range LedgerIdentityKeys {
		env[key] = raw[key]
	}
	env["AGENT_GH_API_URL"] = raw["AGENT_GH_API_URL"]
	return env, nil
}

// ChangedEnvKeys returns the sorted Env keys whose value differs between old
// and new, including a key present on only one side. Callers log only these
// names; the values themselves never leave this function.
func ChangedEnvKeys(old, updated map[string]string) []string {
	seen := map[string]struct{}{}
	for k := range old {
		seen[k] = struct{}{}
	}
	for k := range updated {
		seen[k] = struct{}{}
	}
	keys := make([]string, 0, len(seen))
	for k := range seen {
		if old[k] != updated[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

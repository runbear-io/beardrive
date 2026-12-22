package main

import (
	"fmt"
	"net/http"
	"os"
	"slices"

	"github.com/runbear-io/beardrive/internal/agenthooks"
	"github.com/runbear-io/beardrive/internal/config"
)

// homeAgents are the agent platforms installed for this user, judged by
// their config dirs in HOME only: a synced repo's .claude/ is not Claude Code
// being on this Mac, and the answer must not depend on which mount is first.
func homeAgents() []string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	return agenthooks.Detect(home)
}

// installDesktopHooks registers hooks for homeAgents. Every mount is passed
// to Install, which uses it only to migrate hooks old versions left in that
// project; the hooks themselves go in each platform's user config once.
func installDesktopHooks() ([]agenthooks.Result, error) {
	agents := homeAgents()
	if len(agents) == 0 {
		return nil, nil // Install would fall back to detecting in the folder
	}
	var out []agenthooks.Result
	for _, m := range desktopMountList() {
		res, err := agenthooks.Install(m.path, agents)
		out = append(out, res...)
		if err != nil {
			return out, err
		}
	}
	return out, nil
}

// refreshDesktopAgentHooks runs at every app launch: agenthooks.Detect only
// sees the agents installed at the moment it runs, so an agent installed
// after the folder was connected (Claude Code arriving a week later) would
// otherwise never get a hook. Registration is idempotent, and it also
// rewrites the hook's bdrive location if the app moved. Nothing is written
// when nothing syncs yet (onboarding does that) or when the user turned the
// integration off — that case is offered as "Connect Claude" instead.
func refreshDesktopAgentHooks() {
	if config.AgentHooksOff() {
		return
	}
	res, err := installDesktopHooks()
	if err != nil {
		fmt.Fprintf(os.Stderr, "agent hooks: %v\n", err)
		return
	}
	for _, r := range res {
		if r.Changed {
			fmt.Fprintf(os.Stderr, "agent hooks: registered %s → %s\n", r.Agent, r.Path)
		}
	}
}

// offerClaude is true when the user turned the integration off and Claude
// Code is here without our hook: the app shows "Connect Claude".
func offerClaude() bool {
	return len(desktopMountList()) > 0 && config.AgentHooksOff() &&
		slices.Contains(homeAgents(), "claude") && !agenthooks.Registered("", "claude")
}

// handleDesktopHooks is "Connect Claude": turn the integration back on and
// register hooks for every agent found, as the onboarding toggle does.
func handleDesktopHooks(w http.ResponseWriter, _ *http.Request) {
	if len(desktopMountList()) == 0 {
		http.Error(w, "connect a folder first", http.StatusConflict)
		return
	}
	if err := config.SetAgentHooksOff(false); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if _, err := installDesktopHooks(); err != nil {
		http.Error(w, "could not connect Claude: "+err.Error(), http.StatusInternalServerError)
		return
	}
	writeDesktopJSON(w, map[string]any{"ok": true})
}

package main

import (
	"fmt"
	"net/http"
	"os"
	"slices"

	"github.com/runbear-io/beardrive/internal/agenthooks"
	"github.com/runbear-io/beardrive/internal/config"
)

// firstMountPath is any enrolled folder, or "" when this Mac syncs nothing.
// agenthooks.Install takes one only to migrate legacy per-project hooks.
func firstMountPath() string {
	ms := desktopMountList()
	if len(ms) == 0 {
		return ""
	}
	return ms[0].path
}

// refreshDesktopAgentHooks runs at every app launch: agenthooks.Detect only
// sees the agents installed at the moment it runs, so an agent installed
// after the folder was connected (Claude Code arriving a week later) would
// otherwise never get a hook. Registration is idempotent, and it also
// rewrites the hook's bdrive location if the app moved. Nothing is written
// when nothing syncs yet (onboarding does that) or when the user turned the
// integration off — that case is offered as "Connect Claude" instead.
func refreshDesktopAgentHooks() {
	folder := firstMountPath()
	if folder == "" || config.AgentHooksOff() {
		return
	}
	res, err := agenthooks.Install(folder, nil)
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
	folder := firstMountPath()
	return folder != "" && config.AgentHooksOff() &&
		slices.Contains(agenthooks.Detect(folder), "claude") && !agenthooks.Registered(folder, "claude")
}

// handleDesktopHooks is "Connect Claude": turn the integration back on and
// register hooks for every agent found, as the onboarding toggle does.
func handleDesktopHooks(w http.ResponseWriter, _ *http.Request) {
	folder := firstMountPath()
	if folder == "" {
		http.Error(w, "connect a folder first", http.StatusConflict)
		return
	}
	if err := config.SetAgentHooksOff(false); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if _, err := agenthooks.Install(folder, nil); err != nil {
		http.Error(w, "could not connect Claude: "+err.Error(), http.StatusInternalServerError)
		return
	}
	writeDesktopJSON(w, map[string]any{"ok": true})
}

package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// DefaultServer is used wherever a server is needed and none is configured:
// bare `bdrive login`, and `bdrive init` on a never-logged-in device.
const DefaultServer = "https://beardrive.ai"

// Settings are device-wide defaults, stored at $BDRIVE_HOME/settings.json.
type Settings struct {
	// Server is the default bdrive web server for `bdrive init`.
	Server string `json:"server,omitempty"`
	// Token authenticates this device to Server (minted by `bdrive login`).
	// Sent as a Bearer header.
	Token string `json:"token,omitempty"`
	// Email and Name identify the signed-in account; journal ops carry them
	// so history shows who changed what.
	Email string `json:"email,omitempty"`
	Name  string `json:"name,omitempty"`
	// SignedOut records that `bdrive logout` ended this device's session, as
	// opposed to a hub that needs no sign-in (also no token). Sync commits
	// nothing while it is set; every login writes fresh settings, clearing it.
	SignedOut bool `json:"signed_out,omitempty"`
}

func settingsPath() (string, error) {
	home, err := Home()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "settings.json"), nil
}

// LoadSettings reads the device settings; a missing file is zero settings.
func LoadSettings() (Settings, error) {
	var s Settings
	path, err := settingsPath()
	if err != nil {
		return s, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return s, err
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return s, fmt.Errorf("parse %s: %w", path, err)
	}
	return s, nil
}

// SaveSettings persists the device settings.
func SaveSettings(s Settings) error {
	path, err := settingsPath()
	if err != nil {
		return err
	}
	if _, err := ensureHome(); err != nil {
		return err
	}
	return writeJSON(path, s)
}

// agentHooksOffFile marks that the user turned agent hooks off (the desktop
// app's Claude integration toggle, or `bdrive hooks uninstall`). A file of its
// own rather than a Settings field: several sign-in paths rewrite
// settings.json from a fresh struct and would silently drop it.
const agentHooksOffFile = "agent-hooks-off"

// AgentHooksOff reports whether the user turned agent hooks off, so nothing
// may register them behind the user's back.
func AgentHooksOff() bool {
	home, err := Home()
	if err != nil {
		return false
	}
	_, err = os.Stat(filepath.Join(home, agentHooksOffFile))
	return err == nil
}

// SetAgentHooksOff records (or clears) the user's choice to keep hooks off.
func SetAgentHooksOff(off bool) error {
	home, err := ensureHome()
	if err != nil {
		return err
	}
	p := filepath.Join(home, agentHooksOffFile)
	if !off {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	return os.WriteFile(p, nil, 0o644)
}

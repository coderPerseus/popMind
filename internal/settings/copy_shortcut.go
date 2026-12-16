package settings

import (
	"slices"
	"strings"
)

// CopyShortcutApp identifies an app by bundle ID, independent of where it is installed.
type CopyShortcutApp struct {
	BundleID string `json:"bundleId"`
	Name     string `json:"name"`
}

// CopyShortcutRules controls whether automatic selection capture may simulate the copy shortcut.
type CopyShortcutRules struct {
	Enabled *bool             `json:"enabled"`
	Apps    []CopyShortcutApp `json:"apps"`
}

var defaultCopyShortcutApps = []CopyShortcutApp{
	{"com.apple.ScreenSharing", "Screen Sharing"},
	{"com.apple.RemoteDesktop", "Apple Remote Desktop"},
	{"com.philandro.anydesk", "AnyDesk"},
	{"com.microsoft.rdc.macos", "Windows App / Microsoft Remote Desktop"},
	{"com.moonlight-stream.Moonlight", "Moonlight"},
	{"tv.parsec.www", "Parsec"},
	{"com.carriez.rustdesk", "RustDesk"},
	{"com.splashtop.stb.macosx", "Splashtop Business"},
	{"com.teamviewer.TeamViewer", "TeamViewer"},
}

func (r CopyShortcutRules) IsEnabled() bool { return r.Enabled == nil || *r.Enabled }

// ExcludedApps returns the effective list. A saved empty list deliberately replaces the defaults.
func (r CopyShortcutRules) ExcludedApps() []CopyShortcutApp {
	return slices.Clone(r.apps())
}

func (r CopyShortcutRules) apps() []CopyShortcutApp {
	if r.Apps == nil {
		return defaultCopyShortcutApps
	}
	return r.Apps
}

func (r CopyShortcutRules) Excludes(bundleID string) bool {
	return r.IsEnabled() && slices.ContainsFunc(r.apps(), func(app CopyShortcutApp) bool {
		return strings.EqualFold(app.BundleID, bundleID)
	})
}

package settings

import "testing"

func TestCopyShortcutRules(t *testing.T) {
	SetDataDir(t.TempDir())
	Capabilities.Load("zh-CN")

	rules := Capabilities.Get().Selection.CopyShortcut
	if !rules.IsEnabled() || !rules.Excludes("com.apple.ScreenSharing") || !rules.Excludes("COM.CARRIEZ.RUSTDESK") {
		t.Fatalf("defaults should exclude built-in remote desktop apps: %+v", rules)
	}
	if rules.Excludes("com.apple.TextEdit") {
		t.Fatal("normal app should not be excluded")
	}

	// Saving an explicit empty list replaces the defaults rather than restoring them.
	if _, err := Capabilities.Update(map[string]any{
		"selection": map[string]any{"copyShortcut": map[string]any{"apps": []CopyShortcutApp{}}},
	}); err != nil {
		t.Fatal(err)
	}
	if Capabilities.Get().Selection.CopyShortcut.Excludes("com.apple.ScreenSharing") {
		t.Fatal("explicit empty list should exclude nothing")
	}

	// Saving nil restores the built-in defaults.
	if _, err := Capabilities.Update(map[string]any{
		"selection": map[string]any{"copyShortcut": map[string]any{"apps": nil}},
	}); err != nil {
		t.Fatal(err)
	}
	if !Capabilities.Get().Selection.CopyShortcut.Excludes("com.apple.ScreenSharing") {
		t.Fatal("nil apps should restore defaults")
	}
}

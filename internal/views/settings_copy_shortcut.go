package views

import (
	"cmp"
	"path/filepath"
	"slices"
	"strings"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"popmind/internal/i18n"
	"popmind/internal/native"
	"popmind/internal/settings"
)

func (s *SettingsWindow) copyShortcutSection(c *ui.Context, rules settings.CopyShortcutRules) {
	group(c, i18n.T("settings.copyShortcut.group"), func() {
		row(c, i18n.T("settings.copyShortcut.enabled"), i18n.T("settings.copyShortcut.desc"), func() {
			on := rules.IsEnabled()
			if ui.Switch(c.Key("copy-shortcut-enabled"), &on).Changed() {
				s.win.Update(func() { s.saveCopyShortcut(map[string]any{"enabled": on}) })
			}
		})

		zone := ui.Column(c.Key("copy-shortcut-drop")).Radius(8)
		if zone.FileDragOver() {
			zone.Background(HoverFill(Look(c)))
		}
		if paths := zone.DroppedFiles(); len(paths) > 0 {
			go s.addCopyShortcutApps(slices.Clone(paths))
		}
		zone.Children(func() {
			row(c, i18n.T("settings.copyShortcut.drop"), "", func() {
				if ui.Button(c.Key("copy-shortcut-choose"), i18n.T("settings.copyShortcut.choose")).Clicked() {
					go s.chooseCopyShortcutApps()
				}
			})
		})
		if s.ui.copyShortcutError != "" {
			ui.Text(c, s.ui.copyShortcutError).Padding(8, 14).FontSize(11).TextColor(Look(c).Danger)
		}
		apps := rules.ExcludedApps()
		row(c, i18n.T("settings.copyShortcut.apps", "count", len(apps)), "", func() {
			label := "settings.copyShortcut.show"
			if s.ui.copyShortcutExpanded {
				label = "settings.copyShortcut.hide"
			}
			if ui.Button(c.Key("copy-shortcut-show"), i18n.T(label)).Clicked() {
				s.ui.copyShortcutExpanded = !s.ui.copyShortcutExpanded
			}
		})
		if s.ui.copyShortcutExpanded {
			for _, app := range apps {
				name := app.Name
				if app.BundleID == "com.apple.ScreenSharing" && name == "Screen Sharing" {
					name = i18n.T("settings.copyShortcut.screenSharing")
				}
				row(c, name, app.BundleID, func() {
					if ui.Button(c.Key("copy-shortcut-remove-"+app.BundleID), i18n.T("settings.copyShortcut.remove")).Clicked() {
						s.win.Update(func() {
							list := settings.Capabilities.Get().Selection.CopyShortcut.ExcludedApps()
							list = slices.DeleteFunc(list, func(item settings.CopyShortcutApp) bool {
								return strings.EqualFold(item.BundleID, app.BundleID)
							})
							s.saveCopyShortcut(map[string]any{"apps": list})
						})
					}
				})
			}
			row(c, i18n.T("settings.copyShortcut.restore"), i18n.T("settings.copyShortcut.restoreDesc"), func() {
				if ui.Button(c.Key("copy-shortcut-restore"), i18n.T("settings.selection.restore")).Clicked() {
					s.win.Update(func() { s.saveCopyShortcut(map[string]any{"apps": nil}) })
				}
			})
		}
	})
}

func (s *SettingsWindow) chooseCopyShortcutApps() {
	paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
		Parent:      s.win,
		Title:       i18n.T("settings.copyShortcut.choose"),
		Message:     i18n.T("settings.copyShortcut.chooseHint"),
		DefaultPath: "/Applications",
		Multiple:    true,
	})
	if err != nil {
		s.win.Update(func() { s.ui.copyShortcutError = err.Error() })
		return
	}
	if len(paths) > 0 {
		s.addCopyShortcutApps(paths)
	}
}

func (s *SettingsWindow) addCopyShortcutApps(paths []string) {
	bundles := make([]string, 0, len(paths))
	for _, path := range paths {
		if strings.EqualFold(filepath.Ext(filepath.Clean(path)), ".app") {
			bundles = append(bundles, filepath.Clean(path))
		}
	}
	info, err := native.ReadApplicationsInfo(bundles, []string{i18n.Language()})
	if err != nil {
		s.win.Update(func() { s.ui.copyShortcutError = err.Error() })
		return
	}
	s.win.Update(func() {
		list := settings.Capabilities.Get().Selection.CopyShortcut.ExcludedApps()
		originalCount := len(list)
		valid := 0
		for _, app := range info {
			id := strings.TrimSpace(app.BundleID)
			if id == "" {
				continue
			}
			valid++
			if slices.ContainsFunc(list, func(item settings.CopyShortcutApp) bool {
				return strings.EqualFold(item.BundleID, id)
			}) {
				continue
			}
			name := cmp.Or(app.FileDisplayName, app.DisplayName, app.Name, id)
			list = append(list, settings.CopyShortcutApp{BundleID: id, Name: name})
		}
		s.ui.copyShortcutError = ""
		if len(list) != originalCount && !s.saveCopyShortcut(map[string]any{"apps": list}) {
			return
		}
		if valid < len(paths) {
			s.ui.copyShortcutError = i18n.T("settings.copyShortcut.invalidApp")
		}
		if valid > 0 {
			s.ui.copyShortcutExpanded = true
		}
	})
}

// Called from Window.Update so edits read and write the latest list in order.
func (s *SettingsWindow) saveCopyShortcut(patch map[string]any) bool {
	_, err := settings.Capabilities.Update(map[string]any{"selection": map[string]any{"copyShortcut": patch}})
	s.ui.copyShortcutError = ""
	if err != nil {
		s.ui.copyShortcutError = err.Error()
	}
	return err == nil
}

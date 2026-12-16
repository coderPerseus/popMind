package views

import (
	"testing"

	"popmind/internal/clipboard"
)

func TestClipboardMenuTargets(t *testing.T) {
	p := &ClipboardPanel{items: []clipboard.Item{{ID: "latest"}, {ID: "older"}, {ID: "other"}}}
	p.selectOnly("latest")
	for range 2 { // The menu is built both when opened and when an action is chosen.
		got := p.menuTargets("older")
		if len(got) != 1 || got[0].ID != "older" || p.active != "older" {
			t.Fatal("menu used the previous selection")
		}
		p.startRename(got[0])
		if p.dialog.item.ID != "older" {
			t.Fatal("rename targeted the wrong card")
		}
	}
	p.selected["latest"] = true
	if got := p.menuTargets("latest"); len(got) != 2 {
		t.Fatal("lost multi-selection")
	}
	if got := p.menuTargets("other"); len(got) != 1 || got[0].ID != "other" {
		t.Fatal("kept unrelated selection")
	}
}

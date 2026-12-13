package main

import (
	"maps"
	"slices"

	"github.com/egoist/mygo"

	"popmind/internal/logx"
)

// shortcutOrder lists the shortcut ids, in the order they register (the earlier one keeps an accelerator two
// share). An id without a handler in this build stays "disabled".
var shortcutOrder = []string{"toggleHome", "clipboardHistory", "clipboardPasteStack", "inputTranslation",
	"screenshotTranslate", "screenshotSearch", "hideBubble"}

type shortcutStatus struct {
	ID          string `json:"id"`
	Accelerator string `json:"accelerator"`
	State       string `json:"state"`
}

// All manager state belongs to the UI thread. Only Apply is called from workers.
type shortcutManager struct {
	handlers  map[string]func()
	bindings  map[string]string
	status    map[string]string
	recording bool
}

var shortcuts = &shortcutManager{handlers: map[string]func(){}, status: map[string]string{}}

// SetHandler sets what the shortcut of id does.
func (m *shortcutManager) SetHandler(id string, fn func()) {
	m.handlers[id] = fn
}

// Apply registers bindings (id → accelerator, "" off), replacing the earlier ones.
func (m *shortcutManager) Apply(bindings map[string]string) {
	// Settings save in the background. Register on the UI thread so a frame
	// reading Status never waits for a worker that needs that same thread.
	mygo.RunOnMain(func() {
		if !maps.Equal(m.bindings, bindings) || m.bindings == nil {
			m.bindings = bindings
			m.register()
		}
	})
}

func (m *shortcutManager) register() {
	mygo.GlobalShortcut.UnregisterAll()
	m.status = map[string]string{}
	if m.recording {
		for id := range m.bindings {
			m.status[id] = "suspended"
		}
		return
	}
	used := map[string]string{}
	for _, id := range shortcutOrder {
		acc := m.bindings[id]
		fn := m.handlers[id]
		switch {
		case acc == "" || fn == nil:
			m.status[id] = "disabled"
		case used[acc] != "":
			m.status[id] = "conflict"
		default:
			if err := mygo.GlobalShortcut.Register(acc, fn); err != nil {
				logx.Warn("[shortcut] register failed", "id", id, "accelerator", acc, "err", err)
				m.status[id] = "failed"
			} else {
				used[acc] = id
				m.status[id] = "registered"
			}
		}
	}
	logx.Info("[shortcut] applied", "status", m.status)
}

// Status lists every shortcut with its registration state.
func (m *shortcutManager) Status() []shortcutStatus {
	ids := slices.Clone(shortcutOrder)
	for id := range m.bindings {
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	out := make([]shortcutStatus, 0, len(ids))
	for _, id := range ids {
		state := m.status[id]
		if state == "" {
			state = "disabled"
		}
		out = append(out, shortcutStatus{ID: id, Accelerator: m.bindings[id], State: state})
	}
	return out
}

// SetRecording suspends every shortcut while Settings records a new one, so the keys reach the page.
func (m *shortcutManager) SetRecording(recording bool) {
	if m.recording == recording {
		return
	}
	logx.Info("[shortcut] recording", "active", recording)
	m.recording = recording
	m.register()
}

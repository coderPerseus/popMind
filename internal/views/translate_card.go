package views

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"

	"popmind/internal/i18n"
	"popmind/internal/logx"
	"popmind/internal/settings"
	"popmind/internal/speech"
	"popmind/internal/translation"
	"popmind/internal/views/icons"
)

// EngineRun holds the live translation state of one selected engine.
type EngineRun struct {
	Engine   string
	Status   string // "loading", "streaming", "success", "error"
	Result   translation.Result
	Err      string
	CopiedAt time.Time
	Streamed bool

	streamPrimed bool
	seq          int
	cancel       context.CancelFunc
}

// Translator is the state of one translation surface: the text, the languages and engine(s) chosen, and the
// results. Run starts one goroutine per chosen engine (streaming AI replies live) and hands updates to the
// view through Update.
type Translator struct {
	// Update runs fn on the main thread and redraws (Window.Update of the window showing it).
	Update func(fn func())

	Text    string
	Source  string   // "auto" or a code
	Target  string   // "auto" or a code
	Engine  string   // primary engine, kept in step with Engines[0]
	Engines []string // chosen engines (remembered across sessions)

	Status string // "idle", "loading", "streaming", "success", "error", "notice", "working"
	Result translation.Result
	Err    string
	Runs   []*EngineRun

	engineOpen bool

	mu       sync.Mutex
	seq      int
	copiedAt time.Time
	md       *markdown.Options
	// Inset is how much narrower than the window the result shows (its paddings), so that a table fits.
	Inset float32
}

// markdownOptions renders translated markdown: links open in the browser, code wraps in the narrow popup.
func (t *Translator) markdownOptions() *markdown.Options {
	if t.md == nil {
		t.md = &markdown.Options{WrapCode: true, LoadImage: webImages, Reveal: trReveal, ShareSelection: true,
			OnLink: func(u string) { _ = mygo.Shell.OpenExternal(u) }}
	}
	return t.md
}

// Reset clears the result and language overrides for a new text, keeping the remembered engine selection.
func (t *Translator) Reset() {
	t.stop()
	t.Text, t.Source, t.Target, t.Status, t.Err = "", "auto", "auto", "idle", ""
	t.Result = translation.Result{}
	t.Runs = nil
	t.engineOpen = false
	t.Engines = settings.LoadTranslationPrefs().Engines
	if len(t.Engines) > 0 {
		t.Engine = t.Engines[0]
	} else {
		t.Engine = ""
	}
}

// LoadRememberedEngines reloads the persisted engine choice (used before starting a new popup translation).
func (t *Translator) LoadRememberedEngines() {
	t.Engines = settings.LoadTranslationPrefs().Engines
	if len(t.Engines) > 0 {
		t.Engine = t.Engines[0]
	} else {
		t.Engine = ""
	}
	t.engineOpen = false
}

// ClearRuns stops any running translations and clears active per-engine runs (for notice/working banners).
func (t *Translator) ClearRuns() {
	t.stop()
	t.Runs = nil
	t.engineOpen = false
}

func (t *Translator) stop() {
	t.mu.Lock()
	for _, r := range t.Runs {
		if r.cancel != nil {
			r.cancel()
			r.cancel = nil
		}
		r.seq++
	}
	t.seq++
	t.mu.Unlock()
}

func (t *Translator) stopRun(r *EngineRun) {
	t.mu.Lock()
	if r.cancel != nil {
		r.cancel()
		r.cancel = nil
	}
	r.seq++
	t.mu.Unlock()
}

// SelectedEngines returns the active selected engines filtered against currently enabled engines.
func (t *Translator) SelectedEngines() []string {
	cap := settings.Capabilities.Get()
	var base []string
	switch {
	case len(t.Engines) > 0:
		base = t.Engines
	case t.Engine != "":
		base = []string{t.Engine}
	default:
		base = settings.LoadTranslationPrefs().Engines
	}
	// Preserve direct Result.Engine setups in headless render tests when no prefs were stored.
	if len(base) == 0 && len(t.Runs) == 0 && t.Status == "success" && t.Result.Engine != "" {
		return []string{t.Result.Engine}
	}
	return translation.ResolveSelectedEngines(cap, base)
}

// Run translates text across all selected engines in parallel (after delay, so typing does not fire per key).
func (t *Translator) Run(text string, delay time.Duration) {
	text = strings.TrimSpace(text)
	t.stop()
	t.Text = text
	if text == "" {
		t.Status, t.Err = "idle", ""
		t.Result = translation.Result{}
		t.Runs = nil
		return
	}
	engines := t.SelectedEngines()
	if len(engines) == 0 {
		t.Status, t.Err = "error", "No translation engine is enabled"
		t.Result = translation.Result{}
		t.Runs = nil
		return
	}
	t.Engines = slices.Clone(engines)
	t.Engine = engines[0]
	allowFallback := len(engines) == 1
	t.Runs = make([]*EngineRun, len(engines))
	for i, id := range engines {
		t.Runs[i] = &EngineRun{Engine: id, Status: "loading", Result: translation.Result{Engine: id}}
	}
	t.syncAggregate()
	logx.Info("[translate-view] run", "engines", strings.Join(engines, ","), "source", t.Source, "target", t.Target,
		"chars", len([]rune(text)), "fallback", allowFallback)
	for _, r := range t.Runs {
		t.startRun(r, delay, allowFallback)
	}
}

func (t *Translator) startRun(run *EngineRun, delay time.Duration, allowFallback bool) {
	t.mu.Lock()
	if run.cancel != nil {
		run.cancel()
	}
	run.seq++
	seq := run.seq
	batchSeq := t.seq
	ctx, cancel := context.WithCancel(context.Background())
	run.cancel = cancel
	t.mu.Unlock()

	run.Status, run.Err = "loading", ""
	run.Streamed = translation.IsStreamingEngine(run.Engine)
	run.streamPrimed = false
	run.Result = translation.Result{Engine: run.Engine}
	in := translation.Input{Text: t.Text, SourceLanguage: t.Source, TargetLanguage: t.Target, Engine: run.Engine}

	isCurrent := func() bool {
		t.mu.Lock()
		defer t.mu.Unlock()
		return batchSeq == t.seq && seq == run.seq && slices.Contains(t.Runs, run)
	}

	go func() {
		defer cancel()
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return
			}
		}
		res, err := translation.StreamEngine(ctx, in, allowFallback, func(partial translation.Result) {
			if ctx.Err() != nil {
				return
			}
			t.Update(func() {
				if !isCurrent() {
					return
				}
				run.Streamed = true
				run.Status, run.Err = "streaming", ""
				run.Result = partial
				t.syncAggregate()
			})
		})
		if ctx.Err() != nil {
			return
		}
		t.Update(func() {
			if !isCurrent() {
				return
			}
			if err != nil {
				logx.Warn("[translate-view] failed", "engine", run.Engine, "err", err)
				run.Status, run.Err = "error", err.Error()
				t.syncAggregate()
				return
			}
			run.Status, run.Result, run.Err = "success", res, ""
			t.syncAggregate()
		})
	}()
}

// syncAggregate keeps Translator.Status, Result and Err aligned with the active engine runs.
func (t *Translator) syncAggregate() {
	if len(t.Runs) == 0 {
		return
	}
	var (
		anyLoading, anyStreaming, anySuccess bool
		firstSuccess, firstPartial           *EngineRun
		firstErr                             string
	)
	for _, r := range t.Runs {
		switch r.Status {
		case "loading":
			anyLoading = true
		case "streaming":
			anyStreaming = true
			if firstPartial == nil && r.Result.TranslatedText != "" {
				firstPartial = r
			}
		case "success":
			anySuccess = true
			if firstSuccess == nil {
				firstSuccess = r
			}
		case "error":
			if firstErr == "" {
				firstErr = r.Err
			}
		}
	}
	switch {
	case firstSuccess != nil:
		t.Result = firstSuccess.Result
	case firstPartial != nil:
		t.Result = firstPartial.Result
	default:
		t.Result = translation.Result{}
	}
	switch {
	case anyStreaming || (anyLoading && anySuccess):
		t.Status, t.Err = "streaming", ""
	case anyLoading:
		t.Status, t.Err = "loading", ""
	case anySuccess:
		t.Status, t.Err = "success", ""
	default:
		t.Status, t.Err = "error", firstErr
	}
}

// toggleEngine toggles engine id in the multi-select picker (keeping at least one selected).
func (t *Translator) toggleEngine(id string) {
	cur := slices.Clone(t.SelectedEngines())
	if slices.Contains(cur, id) {
		if len(cur) <= 1 {
			return
		}
		cur = slices.DeleteFunc(cur, func(v string) bool { return v == id })
	} else {
		cur = append(cur, id)
	}
	t.applyEngines(cur)
}

// selectOnlyEngine switches exclusively to engine id.
func (t *Translator) selectOnlyEngine(id string) {
	t.applyEngines([]string{id})
}

func (t *Translator) applyEngines(next []string) {
	resolved := translation.ResolveSelectedEngines(settings.Capabilities.Get(), next)
	if len(resolved) == 0 {
		return
	}
	t.Engines = slices.Clone(resolved)
	t.Engine = resolved[0]
	logx.Info("[translate-view] engines chosen", "engines", strings.Join(resolved, ","))
	go func(list []string) {
		if err := settings.SaveTranslationPrefs(settings.TranslationPrefs{Engines: list}); err != nil {
			logx.Warn("[translate-view] save engine prefs failed", "err", err)
		}
	}(slices.Clone(resolved))

	if strings.TrimSpace(t.Text) == "" {
		return
	}
	// Keep existing runs that are still selected, cancel removed ones, and start newly added engines.
	existing := make(map[string]*EngineRun, len(t.Runs))
	for _, r := range t.Runs {
		if !slices.Contains(resolved, r.Engine) {
			t.stopRun(r)
			continue
		}
		existing[r.Engine] = r
	}
	allowFallback := len(resolved) == 1
	updated := make([]*EngineRun, 0, len(resolved))
	var toStart []*EngineRun
	for _, id := range resolved {
		if r, ok := existing[id]; ok && (r.Status != "success" || r.Result.Engine == "" || r.Result.Engine == id) {
			updated = append(updated, r)
			continue
		} else if ok {
			t.stopRun(r)
		}
		nr := &EngineRun{Engine: id, Status: "loading", Result: translation.Result{Engine: id}}
		updated = append(updated, nr)
		toStart = append(toStart, nr)
	}
	t.Runs = updated
	t.syncAggregate()
	for _, r := range toStart {
		t.startRun(r, 0, allowFallback)
	}
}

// Retranslate runs again with the current choices.
func (t *Translator) Retranslate() { t.Run(t.Text, 0) }

// Busy reports whether any engine is still translating or streaming.
func (t *Translator) Busy() bool {
	if len(t.Runs) > 0 {
		for _, r := range t.Runs {
			if r.Status == "loading" || r.Status == "streaming" {
				return true
			}
		}
		return false
	}
	return t.Status == "loading" || t.Status == "streaming" || t.Status == "working"
}

func (t *Translator) primaryCopyText() string {
	for _, r := range t.Runs {
		if r.Status == "success" && r.Result.TranslatedText != "" {
			return r.Result.TranslatedText
		}
	}
	for _, r := range t.Runs {
		if r.Status == "streaming" && r.Result.TranslatedText != "" {
			return r.Result.TranslatedText
		}
	}
	if len(t.Runs) == 0 && t.Status == "success" {
		return t.Result.TranslatedText
	}
	return ""
}

// CanCopy reports whether a translation is ready to copy.
func (t *Translator) CanCopy() bool { return t.primaryCopyText() != "" }

// Copy puts the primary translation on the clipboard.
func (t *Translator) Copy() {
	txt := t.primaryCopyText()
	if txt == "" {
		return
	}
	mygo.Clipboard.WriteText(txt)
	t.copiedAt = time.Now()
}

func (t *Translator) copyRun(r *EngineRun) {
	if r.Result.TranslatedText == "" {
		return
	}
	mygo.Clipboard.WriteText(r.Result.TranslatedText)
	r.CopiedAt = time.Now()
}

func (t *Translator) justCopied() bool { return time.Since(t.copiedAt) < 1500*time.Millisecond }

func runJustCopied(r *EngineRun) bool { return time.Since(r.CopiedAt) < 1500*time.Millisecond }

func languageOptions(withAuto bool) []Option {
	var out []Option
	for _, l := range translation.Languages() {
		if l.Code == "auto" && !withAuto {
			continue
		}
		out = append(out, Option{l.Code, l.Label})
	}
	return out
}

// engineOptions are the engines turned on in the settings; the ones turned off are not offered.
func engineOptions() []Option {
	out := []Option{}
	for _, id := range translation.EnabledEngines(settings.Capabilities.Get()) {
		out = append(out, Option{id, translation.EngineLabels[id]})
	}
	return out
}

func engineSummaryLabel(selected []string) (short, full string) {
	if len(selected) == 0 {
		s := i18n.T("inputTr.engine")
		return s, s
	}
	names := make([]string, len(selected))
	for i, id := range selected {
		lbl := translation.EngineLabels[id]
		if lbl == "" {
			lbl = id
		}
		names[i] = lbl
	}
	full = strings.Join(names, " · ")
	switch len(names) {
	case 1:
		return names[0], full
	case 2:
		return names[0] + " · " + names[1], full
	default:
		return fmt.Sprintf("%s · %s +%d", names[0], names[1], len(names)-2), full
	}
}

// Toolbar shows the languages, which retranslate as they change.
func (t *Translator) Toolbar(c *ui.Context) {
	th := c.Theme()
	source := t.Source
	if source == "" {
		source = "auto"
	}
	target := t.Target
	if target == "auto" || target == "" {
		if t.Result.TargetLanguage != "" {
			target = t.Result.TargetLanguage
		} else {
			guess := t.Source
			if guess == "auto" || guess == "" {
				guess = translation.GuessSourceLanguage(t.Text)
			}
			target = translation.AutoTarget(settings.Capabilities.Get(), guess)
		}
	}
	ui.Row(c).Gap(2).AlignItems(ui.Center).Children(func() {
		if Picker(c.Key("source"), &source, languageOptions(true), "source").Changed() {
			t.Source = source
			t.Retranslate()
		}
		ui.Text(c, "→").FontSize(12).TextColor(th.TextMuted).Padding(0, 2)
		if Picker(c.Key("target"), &target, languageOptions(false), "target").Changed() {
			t.Target = target
			t.Retranslate()
		}
	})
}

// enginePicker is a multi-select popover letting the user pick one or several translation engines at once.
func (t *Translator) enginePicker(c *ui.Context) {
	th := c.Theme()
	opts := engineOptions()
	selected := t.SelectedEngines()
	shortLabel, fullLabel := engineSummaryLabel(selected)

	trigger := ui.ButtonBase(c.Key("engine")).Gap(4).Padding(3, 8).Radius(6).
		Label(i18n.T("inputTr.engine")).AlignItems(ui.Center).Transition(hoverColors).
		Disabled(len(opts) == 0)
	if len(selected) > 1 {
		trigger.Tooltip(fullLabel)
	}
	if trigger.Hovered() || t.engineOpen {
		trigger.Background(HoverFill(th))
	}
	trigger.Children(func() {
		ui.Text(c, shortLabel).FontSize(12).SingleLine()
		ui.Icon(c, icons.Get("chevron-down")).FontSize(11).TextColor(th.TextMuted)
	})
	if trigger.Clicked() {
		t.engineOpen = !t.engineOpen
	}

	ui.PopoverBase(c, trigger, &t.engineOpen, func(panel ui.Element) {
		_, h := c.Size()
		panel.Transition(popIn).Margin(6, 0, 0, 0).Radius(8).Background(th.Background).Border(0.5, Hairline(th)).Clip().
			Shadow(0, 6, 18, 0, ui.RGBA(0, 0, 0, 0.18)).MinWidth(168)
		ui.Scroll(c).MaxHeight(max(140, min(320, h-54))).Children(func() {
			ui.Column(c).Padding(4).Gap(1).Children(func() {
				for _, o := range opts {
					checked := slices.Contains(selected, o.Value)
					locked := checked && len(selected) == 1
					row := ui.Row(c.Key("eng-row-" + o.Value)).Radius(5).AlignItems(ui.Center).Transition(hoverColors)
					hovered := row.Hovered()
					if hovered {
						row.Background(HoverFill(th))
					}
					row.Children(func() {
						tog := ui.ButtonBase(c.Key("eng-tog-"+o.Value)).Grow(1).Gap(8).Padding(5, 4, 5, 8).
							AlignItems(ui.Center).Justify(ui.Start).Label(o.Label)
						tog.Children(func() {
							box := ui.Box(c).Size(14, 14).Radius(3.5).Center().Transition(hoverColors)
							if checked {
								alpha := float32(1)
								if locked {
									alpha = 0.72
								}
								box.Background(th.Accent.Alpha(alpha))
								box.Children(func() {
									ui.Icon(c, icons.Get("check")).FontSize(10).TextColor(th.AccentText)
								})
							} else {
								box.Border(1, th.TextMuted.Alpha(0.38))
							}
							ui.Text(c, o.Label).FontSize(12).TextColor(th.Text).Grow(1).SingleLine()
						})
						if tog.Clicked() && !locked {
							t.toggleEngine(o.Value)
						}
						if len(opts) > 1 {
							only := ui.ButtonBase(c.Key("eng-only-"+o.Value)).Padding(2, 6).Margin(0, 4, 0, 0).
								Radius(4).Center().Label(i18n.T("tr.engine.only")).Disabled(locked)
							showOnly := hovered && !locked
							if !showOnly {
								only.Opacity(0)
							} else if only.Hovered() {
								only.Background(SelectedFill(th))
							}
							onlyColor := th.TextMuted
							if showOnly && only.Hovered() {
								onlyColor = th.Accent
							}
							only.Children(func() {
								ui.Text(c, i18n.T("tr.engine.only")).FontSize(11).TextColor(onlyColor).SingleLine()
							})
							if showOnly && only.Clicked() {
								t.selectOnlyEngine(o.Value)
								t.engineOpen = false
							}
						}
					})
				}
			})
		})
	})
}

// Footer shows the engine selector and the actions: read aloud, copy, retranslate.
func (t *Translator) Footer(c *ui.Context, languages bool) {
	th := c.Theme()
	onlyWord := len(t.Runs) <= 1 && t.Result.Word != nil && (t.Status == "success" || (len(t.Runs) == 1 && t.Runs[0].Status == "success"))
	busy := t.Busy()
	ui.Row(c).Gap(4).AlignItems(ui.Center).Children(func() {
		t.enginePicker(c)
		if languages {
			// The launcher's card keeps the languages next to the engine, in one row.
			ui.Box(c).Width(0.5).Height(14).Margin(0, 4).Background(Hairline(th))
			t.Toolbar(c)
		}
		ui.Spacer(c)
		if !onlyWord {
			payload := t.speechPayload()
			speaking := speech.Speaking() != ""
			icon, label := "volume-2", i18n.T("tr.speak")
			if speaking {
				icon, label = "square", i18n.T("tr.stopSpeak")
			}
			if actionButton(c, "speak", icon, label, false).Disabled(payload == nil && !speaking).Clicked() {
				t.toggleSpeak(payload)
			}
		}
		icon, label := "copy", i18n.T("tr.copy")
		if t.justCopied() {
			icon, label = "check", i18n.T("tr.copied")
			c.After(1500 * time.Millisecond)
		}
		if actionButton(c, "copy", icon, label, false).Disabled(!t.CanCopy()).Clicked() {
			t.Copy()
		}
		if actionButton(c, "retranslate", "refresh-cw", i18n.T("tr.retranslate"), true).Disabled(busy || t.Text == "").Clicked() {
			t.Retranslate()
		}
	})
}

// actionButton is a small labeled button of a footer; primary is in the accent color.
func actionButton(c *ui.Context, key, icon, label string, primary bool) ui.Element {
	t := c.Theme()
	b := ui.ButtonBase(c.Key(key)).Gap(4).Padding(4, 8).Radius(6).AlignItems(ui.Center).Transition(hoverColors)
	color := t.TextMuted
	if primary {
		color = t.Accent
		b.Background(t.Accent.Alpha(0.1))
	}
	if b.Hovered() {
		b.Background(HoverFill(t))
		if !primary {
			color = t.Text
		}
	}
	return b.Children(func() {
		ui.Icon(c, icons.Get(icon)).FontSize(13).TextColor(color)
		ui.Text(c, label).FontSize(12).TextColor(color)
	})
}

// miniIconButton is a compact 22×22 icon button for per-engine cards.
func miniIconButton(c *ui.Context, key, icon, tip string, active bool) ui.Element {
	t := c.Theme()
	b := ui.ButtonBase(c.Key(key)).Size(22, 22).Radius(5).Center().Label(tip).Tooltip(tip).Transition(hoverColors)
	color := t.TextMuted
	if active {
		color = t.Accent
	}
	if b.Pressed() {
		b.Background(SelectedFill(t))
	} else if b.Hovered() {
		b.Background(HoverFill(t))
		if !active {
			color = t.Text
		}
	}
	return b.Children(func() { ui.Icon(c, icons.Get(icon)).FontSize(12.5).TextColor(color) })
}

type speechPayload struct{ text, lang, role string }

func resultSpeechPayload(r translation.Result, fallbackSrc, rolePrefix string) *speechPayload {
	src := translation.Trim(r.SourceText)
	if src == "" {
		src = translation.Trim(fallbackSrc)
	}
	detected := r.DetectedSourceLanguage
	if detected == "" {
		detected = r.SourceLanguage
	}
	if src != "" && (translation.Family(detected) == "en" || translation.GuessSourceLanguage(src) == "en") {
		return &speechPayload{src, "en-US", rolePrefix + "source"}
	}
	if out := translation.Trim(r.TranslatedText); out != "" && translation.Family(r.TargetLanguage) == "en" {
		return &speechPayload{out, "en-US", rolePrefix + "translated"}
	}
	return nil
}

// speechPayload is what the footer's "read aloud" reads: English source text, else an English translation.
func (t *Translator) speechPayload() *speechPayload {
	for _, r := range t.Runs {
		if r.Status == "success" {
			if p := resultSpeechPayload(r.Result, t.Text, ""); p != nil {
				return p
			}
		}
	}
	if len(t.Runs) == 0 && t.Status == "success" {
		return resultSpeechPayload(t.Result, t.Text, "")
	}
	return nil
}

func (t *Translator) runSpeechPayload(r *EngineRun) *speechPayload {
	if r.Status != "success" {
		return nil
	}
	return resultSpeechPayload(r.Result, t.Text, "run-"+r.Engine+"-")
}

func (t *Translator) toggleSpeak(p *speechPayload) {
	if speech.Speaking() != "" {
		speech.Stop()
		return
	}
	if p != nil {
		speech.Speak(p.text, p.lang, p.role, func() { t.Update(func() {}) })
	}
}

func (t *Translator) toggleRunSpeak(r *EngineRun, p *speechPayload) {
	cur := speech.Speaking()
	if cur != "" {
		speech.Stop()
		if p == nil || cur == p.role {
			return
		}
	}
	if p != nil {
		speech.Speak(p.text, p.lang, p.role, func() { t.Update(func() {}) })
	}
}

// Body shows the result(s): loading, an error, a dictionary entry, single streaming/completed text, or
// stacked cards when multiple engines translate simultaneously.
func (t *Translator) Body(c *ui.Context, showSource bool) {
	if len(t.Runs) > 1 {
		t.multiBody(c, showSource)
		return
	}
	if len(t.Runs) == 1 {
		t.singleRunBody(c, t.Runs[0], showSource)
		return
	}
	// Legacy / notice / working / headless test state without active Runs.
	th := c.Theme()
	switch t.Status {
	case "idle", "":
		Muted(c, i18n.T("translate.placeholder"))
	case "notice":
		Muted(c, t.Err)
	case "working":
		ui.Row(c.Key("tr-working")).Children(func() { Working(c, t.Err+"…", 12) })
	case "loading":
		ui.Row(c.Key("tr-loading")).Children(func() { Working(c, i18n.T("tr.loading")+"…", 12) })
	case "error":
		ui.Column(c).Gap(4).Children(func() {
			ui.Text(c, i18n.T("translation.error.generic")).TextColor(th.Danger).FontWeight(600)
			ui.Text(c, t.Err).FontSize(12).TextColor(th.TextMuted).Selectable()
		})
	case "streaming", "success":
		if w := t.Result.Word; w != nil {
			ui.Column(c.Key(fmt.Sprint("tr-word-", t.seq))).Transition(fadeIn).Children(func() { wordEntry(c, w) })
			return
		}
		ui.Column(c.Key(fmt.Sprint("tr-result-", t.seq))).Transition(fadeIn).Gap(8).Selectable().Children(func() {
			t.renderResultText(c, nil, t.Result, t.Status == "streaming", 15, 500, 0)
			t.renderSourceFooter(c, t.Result.SourceText, t.Result.Markdown, showSource)
		})
	}
}

func (t *Translator) singleRunBody(c *ui.Context, r *EngineRun, showSource bool) {
	th := c.Theme()
	switch {
	case r.Status == "loading" || (r.Status == "streaming" && r.Result.TranslatedText == "" && r.Result.Word == nil):
		ui.Row(c.Key("tr-loading")).Children(func() { Working(c, i18n.T("tr.loading")+"…", 12) })
	case r.Status == "error" && r.Result.TranslatedText == "":
		ui.Column(c).Gap(4).Children(func() {
			ui.Text(c, i18n.T("translation.error.generic")).TextColor(th.Danger).FontWeight(600)
			ui.Text(c, r.Err).FontSize(12).TextColor(th.TextMuted).Selectable()
		})
	case r.Result.Word != nil:
		ui.Column(c.Key(fmt.Sprint("tr-word-", r.Engine, "-", r.seq))).Transition(fadeIn).Children(func() {
			wordEntry(c, r.Result.Word)
		})
	default:
		ui.Column(c.Key(fmt.Sprint("tr-result-", r.Engine, "-", r.seq))).Transition(fadeIn).Gap(8).Selectable().Children(func() {
			t.renderResultText(c, r, r.Result, r.Status == "streaming", 15, 500, 0)
			if r.Status == "error" && r.Err != "" {
				ui.Text(c, r.Err).FontSize(12).TextColor(th.Danger).Selectable()
			}
			src := r.Result.SourceText
			if src == "" {
				src = t.Text
			}
			t.renderSourceFooter(c, src, r.Result.Markdown, showSource)
		})
	}
}

func (t *Translator) multiBody(c *ui.Context, showSource bool) {
	th := c.Theme()
	ui.Column(c).Gap(8).Children(func() {
		anyMarkdown := false
		for _, r := range t.Runs {
			r := r
			anyMarkdown = anyMarkdown || r.Result.Markdown
			label := translation.EngineLabels[r.Engine]
			if label == "" {
				label = r.Engine
			}
			ui.Column(c.Key("tr-card-"+r.Engine)).Padding(8, 11, 10, 11).Gap(6).Radius(8).
				Background(CardFill(th)).Border(0.5, Hairline(th)).Transition(fadeIn).Children(func() {
				ui.Row(c).Height(22).Gap(6).AlignItems(ui.Center).Children(func() {
					ui.Text(c, label).FontSize(11.5).FontWeight(600).TextColor(th.TextMuted)
					if r.Status == "streaming" && r.Result.TranslatedText != "" {
						ui.Spinner(c).Size(11, 11)
					}
					ui.Spacer(c)
					if r.Status == "error" {
						if miniIconButton(c, "retry-"+r.Engine, "refresh-cw", i18n.T("tr.retranslate"), false).Clicked() {
							t.startRun(r, 0, false)
							t.syncAggregate()
						}
					} else if r.Result.Word == nil {
						if p := t.runSpeechPayload(r); p != nil {
							speaking := speech.Speaking() == p.role
							icon, tip := "volume-2", i18n.T("tr.speak")
							if speaking {
								icon, tip = "square", i18n.T("tr.stopSpeak")
							}
							if miniIconButton(c, "speak-"+r.Engine, icon, tip, speaking).Clicked() {
								t.toggleRunSpeak(r, p)
							}
						}
						if r.Result.TranslatedText != "" {
							icon, tip := "copy", i18n.T("tr.copy")
							copied := runJustCopied(r)
							if copied {
								icon, tip = "check", i18n.T("tr.copied")
								c.After(1500 * time.Millisecond)
							}
							if miniIconButton(c, "copy-"+r.Engine, icon, tip, copied).Clicked() {
								t.copyRun(r)
							}
						}
					}
				})
				switch {
				case r.Status == "loading" || (r.Status == "streaming" && r.Result.TranslatedText == "" && r.Result.Word == nil):
					ui.Row(c.Key("loading-" + r.Engine)).Children(func() { Working(c, i18n.T("tr.loading")+"…", 12) })
				case r.Status == "error" && r.Result.TranslatedText == "":
					ui.Text(c, r.Err).FontSize(12).TextColor(th.Danger).Selectable()
				case r.Result.Word != nil:
					wordEntry(c, r.Result.Word)
				default:
					ui.Column(c.Key(fmt.Sprint("content-", r.Engine, "-", r.seq))).Gap(4).Selectable().Children(func() {
						t.renderResultText(c, r, r.Result, r.Status == "streaming", 13.5, 400, 22)
						if r.Status == "error" && r.Err != "" {
							ui.Text(c, r.Err).FontSize(12).TextColor(th.Danger).Selectable()
						}
					})
				}
			})
		}
		t.renderSourceFooter(c, t.Text, anyMarkdown || translation.LooksLikeMarkdown(t.Text), showSource)
	})
}

func (t *Translator) renderResultText(c *ui.Context, run *EngineRun, res translation.Result, streaming bool, fontSize float32, weight int, extraInset float32) {
	th := c.Theme()
	streamed := run != nil && run.Streamed && translation.IsStreamingEngine(res.Engine)
	if res.Markdown || streamed {
		opts := t.markdownOptions()
		w, _ := c.Size()
		inset := t.Inset
		if inset == 0 {
			inset = 28
		}
		if res.Markdown {
			opts.Theme = fitTables(MarkdownTheme(th), res.TranslatedText, w-inset-extraInset)
		} else {
			opts.Theme = PlainMarkdownTheme(th, fontSize)
		}
		useStream := streaming
		if streamed {
			if streaming && res.TranslatedText != "" {
				run.streamPrimed = true
			} else if !streaming && !run.streamPrimed && res.TranslatedText != "" {
				// Prime revealState on the first painted frame if the entire SSE burst arrived before a frame painted.
				run.streamPrimed = true
				useStream = true
			}
		}
		if useStream {
			markdown.Stream(c, res.TranslatedText, opts)
		} else {
			markdown.View(c, res.TranslatedText, opts)
		}
		return
	}
	txt := ui.Text(c, res.TranslatedText).FontSize(fontSize).LineHeight(1.55)
	if weight > 400 {
		txt.FontWeight(weight)
	}
}

func (t *Translator) renderSourceFooter(c *ui.Context, sourceText string, isMarkdown, showSource bool) {
	if !showSource || strings.TrimSpace(sourceText) == "" {
		return
	}
	th := c.Theme()
	ui.Divider(c).Background(Hairline(th))
	src := ui.Text(c, sourceText).FontSize(12).TextColor(th.TextMuted).LineHeight(1.45).Selectable()
	if isMarkdown || len(t.Runs) > 1 {
		src.MaxLines(6)
	}
}

func wordEntry(c *ui.Context, w *translation.WordEntry) {
	th := c.Theme()
	ui.Column(c).Gap(10).Selectable().Children(func() {
		ui.Row(c).Gap(10).AlignItems(ui.Baseline).Wrap().Children(func() {
			ui.Text(c, w.Headword).FontSize(18).FontWeight(600)
			if translation.IsEnglishWord(w.Headword) {
				icon := "volume-2"
				if speech.Speaking() == "headword" {
					icon = "square"
				}
				if IconButton(c, icon, i18n.T("tr.speak")).Clicked() {
					if speech.Speaking() != "" {
						speech.Stop()
					} else {
						speech.Speak(w.Headword, "en-US", "headword", nil)
					}
				}
			}
			for _, p := range w.Phonetics {
				ui.RichText(c,
					ui.Span{Text: p.Label + " ", Color: th.TextMuted, Size: 11},
					ui.Span{Text: "/" + p.Value + "/", Size: 12})
			}
		})
		ui.Column(c).Gap(4).Children(func() {
			for _, d := range w.Definitions {
				ui.Row(c).Gap(6).AlignItems(ui.Start).Children(func() {
					if d.Part != "" {
						ui.Text(c, d.Part).FontSize(11).TextColor(th.Accent).Padding(1, 5).Radius(4).Background(th.Accent.Alpha(0.12))
					}
					ui.Text(c, d.Meaning).Grow(1)
				})
			}
		})
		if len(w.Forms) > 0 {
			wordSection(c, i18n.T("translate.word.forms"), func() {
				ui.Row(c).Gap(6).Wrap().Children(func() {
					for _, f := range w.Forms {
						ui.Text(c, f.Label+" "+f.Value).FontSize(11).Padding(2, 6).Radius(4).Background(HoverFill(th))
					}
				})
			})
		}
		if len(w.Phrases) > 0 {
			wordSection(c, i18n.T("translate.word.phrases"), func() {
				for _, p := range w.Phrases {
					ui.Row(c).Gap(8).Children(func() {
						ui.Text(c, p.Text).FontSize(12).FontWeight(500)
						ui.Text(c, p.Meaning).FontSize(12).TextColor(th.TextMuted).Grow(1)
					})
				}
			})
		}
		if len(w.Examples) > 0 {
			wordSection(c, i18n.T("translate.word.examples"), func() {
				for _, e := range w.Examples {
					ui.Column(c).Gap(1).Children(func() {
						ui.Text(c, e.Source).FontSize(12)
						ui.Text(c, e.Translated).FontSize(12).TextColor(th.TextMuted)
					})
				}
			})
		}
	})
}

func wordSection(c *ui.Context, title string, body func()) {
	ui.Column(c).Gap(4).Children(func() {
		ui.Text(c, title).FontSize(11).FontWeight(600).TextColor(c.Theme().TextMuted)
		body()
	})
}

type fitKey struct {
	th          *markdown.Theme
	cols, width int
}

var (
	fitMu     sync.Mutex
	fitThemes = map[fitKey]*markdown.Theme{}
)

// fitTables returns th with its tables' columns kept narrow enough for the widest table of text to fit in
// width, its cells wrapping instead of running off the side.
func fitTables(th *markdown.Theme, text string, width float32) *markdown.Theme {
	cols := 0
	for _, line := range strings.Split(text, "\n") {
		l := strings.TrimSpace(line)
		if strings.HasPrefix(l, "|") && strings.Contains(l, "---") {
			cols = max(cols, strings.Count(strings.Trim(l, "|"), "|")+1)
		}
	}
	if cols == 0 || width <= 0 {
		return th
	}
	key := fitKey{th, cols, int(width)}
	fitMu.Lock()
	defer fitMu.Unlock()
	if out := fitThemes[key]; out != nil {
		return out
	}
	out := *th
	fs := th.FontSize
	maxCol := (width/float32(cols) - 2*th.TableCellPadding[0]*fs - 2) / fs
	out.TableMaxColumn = max(4, min(th.TableMaxColumn, maxCol))
	fitThemes[key] = &out
	return &out
}

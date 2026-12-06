package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gioui.org/app"
	"gioui.org/font/gofont"
	"gioui.org/io/clipboard"
	"gioui.org/io/key"
	"gioui.org/io/system"
	"gioui.org/layout"
	"gioui.org/text"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"
)

// rowView is an immutable snapshot of one volume, built by the scanner and
// only read afterwards, so the render goroutine can use it without locks.
type rowView struct {
	p           Partition
	title       string
	sub         string
	mountedText string
	rwLabel     string // opt-in checkbox for risky write modes, "" if none
	suggest     string // default mount target
	system      bool   // backs a mountpoint of the running system
}

// rowWidgets holds the interactive state of one row, keyed by device path
// and kept across scans. Only the UI goroutine touches it.
type rowWidgets struct {
	btn    widget.Clickable
	target widget.Enum
	rw     widget.Bool
}

type actionResult struct {
	msg   string
	isErr bool
	ok    bool
}

type actionReq struct {
	p      Partition
	target string
	rw     bool
}

type UI struct {
	theme   *material.Theme
	window  *app.Window
	list    widget.List
	refresh widget.Clickable
	copyLog widget.Clickable

	// UI-goroutine-only state.
	widgets     map[string]*rowWidgets
	quitArmedAt time.Time

	// mu guards everything below it up to the next blank line. Workers write,
	// the UI goroutine reads a snapshot once per frame.
	mu         sync.RWMutex
	rows       []rowView
	targets    []mountTarget
	targetsErr string
	scanStatus string
	scanErr    string
	action     actionResult      // result of the last mount/unmount; only actions change it
	inFlight   map[string]string // device path → "Mounting…" / "Unmounting…"
	clip       []byte            // log contents waiting to be put on the clipboard

	scanReq     chan struct{} // capacity 1: requests during a scan coalesce into one more scan
	trigger     chan struct{} // debounced hot-plug signals
	busy        atomic.Bool   // a scan is running
	ops         atomic.Int32  // actions running or queued
	opMu        sync.Mutex    // serialises privileged actions
	lastScanLog string        // scanner goroutine only

	modalMu      sync.Mutex
	modalPending *modalReq
	modal        modalState // UI goroutine only
}

func newUI() *UI {
	th := material.NewTheme()
	th.Shaper = text.NewShaper(text.WithCollection(gofont.Collection()))
	th.Palette = material.Palette{
		Bg:         rgb(0x14, 0x17, 0x1f),
		Fg:         rgb(0xe6, 0xe9, 0xef),
		ContrastBg: colorAccent,
		ContrastFg: colorWhite,
	}
	u := &UI{
		theme:    th,
		widgets:  map[string]*rowWidgets{},
		inFlight: map[string]string{},
		scanReq:  make(chan struct{}, 1),
		trigger:  make(chan struct{}, 1),
		// Sentinel so the first scan is always logged, even with no drives.
		lastScanLog: "\x00",
	}
	u.list.Axis = layout.Vertical
	u.modal.editor.SingleLine = true
	u.modal.editor.Submit = true
	u.modal.editor.Mask = '•'
	return u
}

// start launches the scanner, the debouncer and the hot-plug watchers.
// Call after u.window is set.
func (u *UI) start() {
	go u.scanLoop()
	go u.debounce(u.trigger, debounceWait, debounceMaxWait)
	u.startHotplug()
	u.requestScan()
}

func (u *UI) invalidate() {
	if u.window != nil {
		u.window.Invalidate()
	}
}

// requestScan asks for a scan right away. A request made while a scan runs
// is kept (not dropped) and produces exactly one more scan afterwards.
func (u *UI) requestScan() {
	select {
	case u.scanReq <- struct{}{}:
	default:
	}
}

func (u *UI) scanLoop() {
	for range u.scanReq {
		u.busy.Store(true)
		u.invalidate()
		u.scanOnce()
		u.busy.Store(false)
		u.invalidate()
	}
}

func (u *UI) scanOnce() {
	parts, scanErr := scan()
	mounts, err := activeMounts()
	if err != nil {
		logf("scan: read mountinfo: %v", err)
	}
	targets, terr := mountTargets(mounts)
	targetsErr := ""
	if terr != nil {
		targetsErr = fmt.Sprintf("Cannot list %s: %v", mntRoot, terr)
		logf("scan: %s", targetsErr)
	}

	if scanErr != nil {
		u.mu.Lock()
		u.scanErr = scanErr.Error()
		u.targets, u.targetsErr = targets, targetsErr
		u.mu.Unlock()
		return
	}

	if s := summarize(parts); s != u.lastScanLog {
		logf("scan: %d external volume(s)%s", len(parts), s)
		u.lastScanLog = s
	}

	claimed := map[string]bool{}
	rows := make([]rowView, 0, len(parts))
	for _, p := range parts {
		rv := rowView{
			p:       p,
			title:   p.Title(),
			sub:     p.Path + "   •   " + p.ParentDesc,
			rwLabel: riskyRWLabel(p.FSType),
			system:  p.systemMount(),
		}
		if p.Mounted() {
			rv.mountedText = "Mounted at " + strings.Join(p.Mountpoints, ", ")
			if rv.system {
				rv.mountedText += " — used by the running system"
			}
		} else if !p.Locked {
			rv.suggest = guessTarget(p, targets, claimed)
			if rv.suggest != "" {
				claimed[rv.suggest] = true
			}
		}
		rows = append(rows, rv)
	}

	u.mu.Lock()
	u.rows = rows
	u.targets, u.targetsErr = targets, targetsErr
	u.scanErr = ""
	u.scanStatus = fmt.Sprintf("Scanned %s • %d external volume(s)", time.Now().Format("15:04:05"), len(rows))
	u.mu.Unlock()
}

type frameState struct {
	rows       []rowView
	targets    []mountTarget
	targetsErr string
	scanStatus string
	scanErr    string
	action     actionResult
	inFlight   map[string]string
	clip       []byte
}

func (u *UI) snapshot() frameState {
	u.mu.Lock()
	defer u.mu.Unlock()
	fs := frameState{
		rows:       u.rows,
		targets:    u.targets,
		targetsErr: u.targetsErr,
		scanStatus: u.scanStatus,
		scanErr:    u.scanErr,
		action:     u.action,
		clip:       u.clip,
	}
	u.clip = nil
	if len(u.inFlight) > 0 {
		fs.inFlight = make(map[string]string, len(u.inFlight))
		for k, v := range u.inFlight {
			fs.inFlight[k] = v
		}
	}
	return fs
}

func (u *UI) setAction(r actionResult) {
	u.mu.Lock()
	u.action = r
	u.mu.Unlock()
	u.invalidate()
}

func (u *UI) layout(gtx layout.Context) layout.Dimensions {
	paintBg(gtx, u.theme.Palette.Bg)

	modal := u.pendingModal()
	main := gtx
	if modal != nil {
		// Nothing behind the modal may react: no clicks, chips or hover.
		main = gtx.Disabled()
	}

	fs := u.snapshot()
	if fs.clip != nil {
		gtx.Execute(clipboard.WriteCmd{Type: "application/text", Data: io.NopCloser(bytes.NewReader(fs.clip))})
		logf("copyLog: %d bytes copied to clipboard", len(fs.clip))
		fs.action = actionResult{msg: fmt.Sprintf("Copied this session's log (%d bytes) to the clipboard", len(fs.clip)), ok: true}
		u.setAction(fs.action)
	}

	if modal == nil {
		u.handleQuitKeys(gtx)
	}
	if u.refresh.Clicked(main) {
		u.requestScan()
	}
	if u.copyLog.Clicked(main) {
		go u.readLogForClipboard()
	}

	free := map[string]bool{}
	for _, t := range fs.targets {
		if !t.InUse {
			free[t.Path] = true
		}
	}
	seen := make(map[string]bool, len(fs.rows))
	for i := range fs.rows {
		rv := &fs.rows[i]
		seen[rv.p.Path] = true
		w := u.widgetsFor(rv.p.Path)
		// Drop a remembered target that vanished or got taken meanwhile.
		if !free[w.target.Value] {
			w.target.Value = rv.suggest
		}
		if w.btn.Clicked(main) && fs.inFlight[rv.p.Path] == "" {
			u.startAction(rv, w)
		}
	}
	for path := range u.widgets {
		if !seen[path] {
			delete(u.widgets, path)
		}
	}

	busy := u.busy.Load()
	dims := layout.Inset{Top: unit.Dp(18), Bottom: unit.Dp(18), Left: unit.Dp(24), Right: unit.Dp(24)}.Layout(main, func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions { return u.header(gtx, busy) }),
			layout.Rigid(spacerY(8)),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions { return u.subheader(gtx, &fs) }),
			layout.Rigid(spacerY(16)),
			layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
				if len(fs.rows) == 0 {
					return u.empty(gtx, busy, fs.scanErr)
				}
				return material.List(u.theme, &u.list).Layout(gtx, len(fs.rows), func(gtx layout.Context, i int) layout.Dimensions {
					return layout.Inset{Bottom: unit.Dp(12)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
						return u.card(gtx, &fs.rows[i], &fs)
					})
				})
			}),
			layout.Rigid(spacerY(10)),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				p := logPath
				if p == "" {
					p = "(no log file)"
				}
				lbl := material.Caption(u.theme, "Log: "+p)
				lbl.Color = colorMuted
				return lbl.Layout(gtx)
			}),
		)
	})

	if modal != nil {
		u.drawModal(gtx, modal)
	}
	return dims
}

// handleQuitKeys quits on q / Esc, but asks for a second press while a
// mount or unmount is still running.
func (u *UI) handleQuitKeys(gtx layout.Context) {
	for {
		ev, ok := gtx.Event(key.Filter{Name: "Q"}, key.Filter{Name: key.NameEscape})
		if !ok {
			return
		}
		ke, ok := ev.(key.Event)
		if !ok || ke.State != key.Press {
			continue
		}
		if u.ops.Load() > 0 && time.Since(u.quitArmedAt) > 3*time.Second {
			u.quitArmedAt = time.Now()
			u.setAction(actionResult{msg: "A mount/unmount is still running. Press " + string(ke.Name) + " again to quit anyway.", isErr: true})
			continue
		}
		logf("key: %q pressed, quitting", ke.Name)
		u.window.Perform(system.ActionClose)
	}
}

func (u *UI) readLogForClipboard() {
	b, err := readLog()
	if err != nil {
		logf("copyLog: failed to read log: %v", err)
		u.setAction(actionResult{msg: "Could not read log: " + err.Error(), isErr: true})
		return
	}
	u.mu.Lock()
	u.clip = b
	u.mu.Unlock()
	u.invalidate()
}

func (u *UI) widgetsFor(path string) *rowWidgets {
	w, ok := u.widgets[path]
	if !ok {
		w = &rowWidgets{}
		u.widgets[path] = w
	}
	return w
}

// startAction runs on the UI goroutine: it captures the widget values the
// action needs (so workers never read widget state) and marks the row busy.
func (u *UI) startAction(rv *rowView, w *rowWidgets) {
	req := actionReq{p: rv.p, target: w.target.Value, rw: rv.rwLabel != "" && w.rw.Value}
	label := "Mounting…"
	if rv.p.Mounted() {
		label = "Unmounting…"
	}
	u.mu.Lock()
	u.inFlight[rv.p.Path] = label
	u.mu.Unlock()
	u.ops.Add(1)
	go u.handleAction(req)
}

func (u *UI) handleAction(req actionReq) {
	defer func() {
		u.mu.Lock()
		delete(u.inFlight, req.p.Path)
		u.mu.Unlock()
		u.ops.Add(-1)
		nudge(u.trigger) // debounced rescan; absorbs the mountinfo event too
		u.invalidate()
	}()
	u.opMu.Lock()
	defer u.opMu.Unlock()

	p := req.p
	logf("action: dev=%s mounted=%v target=%q fstype=%q rw=%v", p.Path, p.Mounted(), req.target, p.FSType, req.rw)
	var (
		out string
		err error
		res mountResult
	)
	if p.Mounted() {
		u.setAction(actionResult{msg: "Unmounting " + p.Path + "…"})
		out, err = u.umount(p.Path)
	} else {
		if msg := checkTarget(req.target); msg != "" {
			logf("action: %s", msg)
			u.setAction(actionResult{msg: msg, isErr: true})
			return
		}
		u.setAction(actionResult{msg: fmt.Sprintf("Mounting %s on %s…", p.Path, req.target)})
		res, out, err = u.mountAt(p, req.target, req.rw)
	}

	switch {
	case errors.Is(err, errAuthCancelled):
		u.setAction(actionResult{msg: "Cancelled."})
	case err != nil:
		msg := strings.TrimSpace(out)
		if msg == "" {
			msg = err.Error()
		}
		u.setAction(actionResult{msg: msg, isErr: true})
	case p.Mounted():
		u.setAction(actionResult{msg: fmt.Sprintf("Unmounted %s from %s", p.Path, p.Mountpoint()), ok: true})
	default:
		msg := fmt.Sprintf("Mounted %s on %s (%s)", p.Path, req.target, p.FSType)
		if res.note != "" {
			msg += " — " + res.note
		}
		u.setAction(actionResult{msg: msg, ok: true, isErr: strings.HasPrefix(res.note, "warning")})
	}
}

// checkTarget re-validates the mount target against the live system right
// before mounting. Returns "" if it is usable.
func checkTarget(target string) string {
	if target == "" {
		return "Pick a mount target under " + mntRoot
	}
	fi, err := os.Stat(target)
	if err != nil || !fi.IsDir() {
		return target + " no longer exists. Press Rescan."
	}
	mounts, err := activeMounts()
	if err != nil {
		return ""
	}
	resolved := target
	if r, err := filepath.EvalSymlinks(target); err == nil {
		resolved = r
	}
	if mounts[target] || mounts[resolved] {
		return target + " is already in use by another mount."
	}
	return ""
}

func (u *UI) header(gtx layout.Context, busy bool) layout.Dimensions {
	return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			t := material.H5(u.theme, "External Storage")
			t.Color = u.theme.Palette.Fg
			return t.Layout(gtx)
		}),
		layout.Flexed(1, flexSpacer),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return u.button(gtx, &u.copyLog, "Copy log", colorBadge, colorBadgeText)
		}),
		layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			label := "Rescan"
			if busy {
				label = "Scanning…"
			}
			return u.button(gtx, &u.refresh, label, colorAccent, colorWhite)
		}),
	)
}

// subheader shows the scan state and, on its own line, the result of the
// last action, so a rescan can never hide a mount error.
func (u *UI) subheader(gtx layout.Context, fs *frameState) layout.Dimensions {
	scanTxt, scanCol := fs.scanStatus, colorMuted
	if fs.scanErr != "" {
		scanTxt, scanCol = "Scan failed: "+fs.scanErr, colorWarn
	}
	if scanTxt == "" {
		scanTxt = "Mount USB / SD / removable drives into " + mntRoot
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			lbl := material.Body2(u.theme, scanTxt)
			lbl.Color = scanCol
			return lbl.Layout(gtx)
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			if fs.action.msg == "" {
				return layout.Dimensions{}
			}
			col := colorBadgeText
			switch {
			case fs.action.isErr:
				col = colorWarn
			case fs.action.ok:
				col = colorOk
			}
			return layout.Inset{Top: unit.Dp(4)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				lbl := material.Body2(u.theme, fs.action.msg)
				lbl.Color = col
				return lbl.Layout(gtx)
			})
		}),
	)
}

func (u *UI) empty(gtx layout.Context, busy bool, scanErr string) layout.Dimensions {
	msg := "No external drives detected.\nPlug one in and press Rescan."
	switch {
	case busy:
		msg = "Scanning block devices…"
	case scanErr != "":
		msg = scanErr
	}
	return layout.Center.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		lbl := material.Body1(u.theme, msg)
		lbl.Color = colorMuted
		lbl.Alignment = text.Middle
		return lbl.Layout(gtx)
	})
}

func (u *UI) card(gtx layout.Context, rv *rowView, fs *frameState) layout.Dimensions {
	return roundedBox(gtx, 12, colorCard, colorCardEdge, layout.UniformInset(unit.Dp(16)), func(gtx layout.Context) layout.Dimensions {
		return u.cardBody(gtx, rv, u.widgetsFor(rv.p.Path), fs)
	})
}

func (u *UI) cardBody(gtx layout.Context, rv *rowView, w *rowWidgets, fs *frameState) layout.Dimensions {
	p := rv.p
	kind := pillUnmounted
	switch {
	case p.Locked:
		kind = pillLocked
	case p.Mounted():
		kind = pillMounted
	}
	busyLabel := fs.inFlight[p.Path]
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					t := material.Body1(u.theme, rv.title)
					t.Color = u.theme.Palette.Fg
					return t.Layout(gtx)
				}),
				layout.Rigid(layout.Spacer{Width: unit.Dp(10)}.Layout),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions { return badge(gtx, u.theme, p.Size) }),
				layout.Rigid(layout.Spacer{Width: unit.Dp(6)}.Layout),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions { return badge(gtx, u.theme, p.FSType) }),
				layout.Flexed(1, flexSpacer),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions { return statusPill(gtx, u.theme, kind) }),
			)
		}),
		layout.Rigid(spacerY(6)),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			lbl := material.Body2(u.theme, rv.sub)
			lbl.Color = colorMuted
			return lbl.Layout(gtx)
		}),
		layout.Rigid(spacerY(12)),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			switch {
			case p.Locked:
				lbl := material.Body2(u.theme, "Encrypted (LUKS). Unlock it first, e.g. in your file manager or with cryptsetup open.")
				lbl.Color = colorMuted
				return lbl.Layout(gtx)
			case p.Mounted():
				lbl := material.Body2(u.theme, rv.mountedText)
				lbl.Color = colorOk
				return lbl.Layout(gtx)
			}
			return u.targetPicker(gtx, w, fs)
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			if p.Mounted() || p.Locked || rv.rwLabel == "" {
				return layout.Dimensions{}
			}
			return layout.Inset{Top: unit.Dp(6)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				cb := material.CheckBox(u.theme, &w.rw, rv.rwLabel)
				cb.Color = colorWarn
				cb.IconColor = colorWarn
				return cb.Layout(gtx)
			})
		}),
		layout.Rigid(spacerY(12)),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			if p.Locked || rv.system {
				return layout.Dimensions{}
			}
			label, bg := "Mount", colorAccent
			if p.Mounted() {
				label, bg = "Unmount", colorWarn
			}
			if busyLabel != "" {
				label = busyLabel
			}
			if busyLabel != "" || (!p.Mounted() && w.target.Value == "") {
				gtx = gtx.Disabled()
			}
			return u.button(gtx, &w.btn, label, bg, colorWhite)
		}),
	)
}

func (u *UI) targetPicker(gtx layout.Context, w *rowWidgets, fs *frameState) layout.Dimensions {
	if fs.targetsErr != "" || len(fs.targets) == 0 {
		msg := fs.targetsErr
		if msg == "" {
			msg = "No directories under " + mntRoot + ". Create one to mount here."
		}
		lbl := material.Body2(u.theme, msg)
		lbl.Color = colorWarn
		return lbl.Layout(gtx)
	}
	// Process chip clicks once, before drawing, so all chips agree on the
	// selection in this frame.
	w.target.Update(gtx)
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			lbl := material.Body2(u.theme, "Mount target")
			lbl.Color = colorMuted
			return lbl.Layout(gtx)
		}),
		layout.Rigid(spacerY(6)),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return wrapH(gtx, len(fs.targets), func(gtx layout.Context, i int) layout.Dimensions {
				t := fs.targets[i]
				return layout.Inset{Right: unit.Dp(8), Bottom: unit.Dp(6)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					return radioChip(gtx, u.theme, &w.target, t.Path, filepath.Base(t.Path), t.InUse)
				})
			})
		}),
	)
}

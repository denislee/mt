package main

import (
	"fmt"
	"image"
	"image/color"
	"path/filepath"
	"strings"

	"gioui.org/io/event"
	"gioui.org/io/key"
	"gioui.org/io/pointer"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/clip"
	"gioui.org/op/paint"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"
)

const maxChoices = 4

// modalReq is one blocking question to the user: a password prompt, or a
// choice between up to maxChoices buttons (Cancel is always offered).
type modalReq struct {
	password bool
	title    string
	body     string
	errMsg   string   // shown in red (e.g. "Incorrect password.")
	choices  []string // for choice prompts; the last one is the primary button
	reply    chan modalReply
}

type modalReply struct {
	ok     bool
	choice int
	pw     string
}

// modalState holds the widgets of the modal. Only the UI goroutine touches
// it; workers talk to it through modalReq.
type modalState struct {
	editor   widget.Editor
	submit   widget.Clickable
	cancel   widget.Clickable
	choices  [maxChoices]widget.Clickable
	shown    *modalReq // request drawn last frame, to reset on change
	backdrop int       // pointer tag that swallows clicks behind the modal
}

// ask shows req and blocks the calling (worker) goroutine until the user
// answers. Privileged actions are serialised by opMu, so only one modal can
// be pending; a second one is refused rather than overwriting the first.
func (u *UI) ask(req *modalReq) modalReply {
	req.reply = make(chan modalReply, 1)
	u.modalMu.Lock()
	if u.modalPending != nil {
		u.modalMu.Unlock()
		logf("modal: refused %q, another prompt is open", req.title)
		return modalReply{}
	}
	u.modalPending = req
	u.modalMu.Unlock()
	u.invalidate()

	rep := <-req.reply

	u.modalMu.Lock()
	u.modalPending = nil
	u.modalMu.Unlock()
	u.invalidate()
	return rep
}

func (u *UI) pendingModal() *modalReq {
	u.modalMu.Lock()
	defer u.modalMu.Unlock()
	return u.modalPending
}

// askPassword prompts for the sudo password. errMsg (e.g. from a rejected
// attempt) belongs to this request only, so it never leaks into an
// unrelated later prompt.
func (u *UI) askPassword(prompt, errMsg string) (string, bool) {
	logf("askPassword: prompting user for: %s", prompt)
	rep := u.ask(&modalReq{password: true, title: "Authentication required", body: prompt, errMsg: errMsg})
	return rep.pw, rep.ok
}

// askChoice shows a question with the given buttons plus Cancel. Returns the
// chosen index, or -1 on cancel.
func (u *UI) askChoice(title, body string, choices []string) int {
	if len(choices) > maxChoices {
		choices = choices[:maxChoices]
	}
	logf("askChoice: %s %q", title, choices)
	rep := u.ask(&modalReq{title: title, body: body, choices: choices})
	if !rep.ok {
		logf("askChoice: cancelled")
		return -1
	}
	logf("askChoice: picked %q", choices[rep.choice])
	return rep.choice
}

func humanizeCmd(args []string) string {
	if len(args) == 0 {
		return ""
	}
	switch filepath.Base(args[0]) {
	case "mount":
		if len(args) >= 3 {
			return fmt.Sprintf("Mount %s at %s", args[len(args)-2], args[len(args)-1])
		}
	case "umount":
		if len(args) >= 2 {
			return fmt.Sprintf("Unmount %s", args[1])
		}
	case "chown":
		if len(args) >= 3 {
			return fmt.Sprintf("Take ownership of %s", args[2])
		}
	case "dmesg":
		return "Read the kernel log to explain the failed mount"
	}
	return strings.Join(args, " ")
}

func reply(req *modalReq, r modalReply) {
	select {
	case req.reply <- r:
	default:
	}
}

// drawModal overlays a dimming backdrop that swallows pointer input, and a
// centred card. It also drives the modal's events (Enter, Esc, buttons).
func (u *UI) drawModal(gtx layout.Context, req *modalReq) {
	m := &u.modal
	if m.shown != req {
		// New request: start with an empty field and focus it.
		m.editor.SetText("")
		if req.password {
			gtx.Execute(key.FocusCmd{Tag: &m.editor})
		}
		m.shown = req
	}

	full := image.Rectangle{Max: gtx.Constraints.Max}
	bd := clip.Rect(full).Push(gtx.Ops)
	event.Op(gtx.Ops, &m.backdrop)
	paint.Fill(gtx.Ops, color.NRGBA{A: 0xb4})
	bd.Pop()
	for {
		if _, ok := gtx.Event(pointer.Filter{Target: &m.backdrop, Kinds: pointer.Press | pointer.Release | pointer.Move | pointer.Drag | pointer.Scroll | pointer.Enter | pointer.Leave}); !ok {
			break
		}
	}

	cancel := m.cancel.Clicked(gtx)
	for {
		ev, ok := gtx.Event(key.Filter{Name: key.NameEscape})
		if !ok {
			break
		}
		if ke, ok := ev.(key.Event); ok && ke.State == key.Press {
			cancel = true
		}
	}
	if cancel {
		reply(req, modalReply{})
		m.editor.SetText("")
		return
	}

	if req.password {
		submit := m.submit.Clicked(gtx)
		for {
			ev, ok := m.editor.Update(gtx)
			if !ok {
				break
			}
			if _, isSubmit := ev.(widget.SubmitEvent); isSubmit {
				submit = true
			}
		}
		if submit {
			reply(req, modalReply{ok: true, pw: m.editor.Text()})
			m.editor.SetText("")
			return
		}
	} else {
		for i := range req.choices {
			if m.choices[i].Clicked(gtx) {
				reply(req, modalReply{ok: true, choice: i})
				return
			}
		}
	}

	layout.Center.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		w := min(gtx.Dp(unit.Dp(460)), gtx.Constraints.Max.X-gtx.Dp(unit.Dp(24)))
		gtx.Constraints.Min.X = w
		gtx.Constraints.Max.X = w
		return u.modalCard(gtx, req)
	})
}

func (u *UI) modalCard(gtx layout.Context, req *modalReq) layout.Dimensions {
	m := &u.modal
	return roundedBox(gtx, 14, colorCard, colorCardEdge, layout.UniformInset(unit.Dp(22)), func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				t := material.H6(u.theme, req.title)
				t.Color = u.theme.Palette.Fg
				return t.Layout(gtx)
			}),
			layout.Rigid(spacerY(6)),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				lbl := material.Body2(u.theme, req.body)
				lbl.Color = colorMuted
				return lbl.Layout(gtx)
			}),
			layout.Rigid(spacerY(16)),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				if !req.password {
					return layout.Dimensions{}
				}
				return u.passwordField(gtx)
			}),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				if req.errMsg == "" {
					return layout.Spacer{Height: unit.Dp(18)}.Layout(gtx)
				}
				return layout.Inset{Top: unit.Dp(10), Bottom: unit.Dp(10)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					lbl := material.Body2(u.theme, req.errMsg)
					lbl.Color = colorWarn
					return lbl.Layout(gtx)
				})
			}),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				children := []layout.FlexChild{
					layout.Flexed(1, func(gtx layout.Context) layout.Dimensions { return layout.Dimensions{Size: gtx.Constraints.Min} }),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return u.button(gtx, &m.cancel, "Cancel", colorBadge, colorBadgeText)
					}),
				}
				if req.password {
					children = append(children,
						layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return u.button(gtx, &m.submit, "Authenticate", colorAccent, colorWhite)
						}))
				}
				for i, c := range req.choices {
					bg, fg := colorBadge, colorBadgeText
					if i == len(req.choices)-1 {
						bg, fg = colorAccent, colorWhite
					}
					children = append(children,
						layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return u.button(gtx, &m.choices[i], c, bg, fg)
						}))
				}
				return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx, children...)
			}),
		)
	})
}

func (u *UI) passwordField(gtx layout.Context) layout.Dimensions {
	return roundedBox(gtx, 8, rgb(0x12, 0x15, 0x1c), colorCardEdge, layout.UniformInset(unit.Dp(12)), func(gtx layout.Context) layout.Dimensions {
		ed := material.Editor(u.theme, &u.modal.editor, "Password")
		ed.Color = u.theme.Palette.Fg
		ed.HintColor = colorMuted
		return ed.Layout(gtx)
	})
}

// roundedBox draws w inside inset on a rounded, bordered background.
func roundedBox(gtx layout.Context, radiusDp float32, bg, edge color.NRGBA, inset layout.Inset, w layout.Widget) layout.Dimensions {
	radius := gtx.Dp(unit.Dp(radiusDp))
	macro := op.Record(gtx.Ops)
	dims := inset.Layout(gtx, w)
	call := macro.Stop()

	rect := image.Rectangle{Max: dims.Size}
	stack := clip.UniformRRect(rect, radius).Push(gtx.Ops)
	paint.Fill(gtx.Ops, bg)
	stack.Pop()

	border := clip.Stroke{Path: clip.UniformRRect(rect, radius).Path(gtx.Ops), Width: float32(gtx.Dp(unit.Dp(1)))}.Op()
	paint.FillShape(gtx.Ops, edge, border)

	call.Add(gtx.Ops)
	return dims
}

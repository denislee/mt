package main

import (
	"image"
	"image/color"

	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/clip"
	"gioui.org/op/paint"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"
)

func rgb(r, g, b uint8) color.NRGBA { return color.NRGBA{R: r, G: g, B: b, A: 0xff} }

var (
	colorCard      = rgb(0x1d, 0x21, 0x2d)
	colorCardEdge  = rgb(0x2a, 0x30, 0x40)
	colorMuted     = rgb(0x8a, 0x90, 0xa1)
	colorAccent    = rgb(0x4f, 0x8c, 0xff)
	colorOk        = rgb(0x4a, 0xc7, 0x8c)
	colorWarn      = rgb(0xe0, 0x8a, 0x4a)
	colorBadge     = rgb(0x2a, 0x30, 0x40)
	colorBadgeText = rgb(0xc8, 0xce, 0xdb)
	colorWhite     = rgb(0xff, 0xff, 0xff)
	colorDisabled  = rgb(0x5a, 0x60, 0x70)
)

func spacerY(dp int) layout.Widget {
	return func(gtx layout.Context) layout.Dimensions {
		return layout.Spacer{Height: unit.Dp(float32(dp))}.Layout(gtx)
	}
}

func flexSpacer(gtx layout.Context) layout.Dimensions {
	return layout.Dimensions{Size: gtx.Constraints.Min}
}

func (u *UI) button(gtx layout.Context, c *widget.Clickable, label string, bg, fg color.NRGBA) layout.Dimensions {
	btn := material.Button(u.theme, c, label)
	btn.Background = bg
	btn.Color = fg
	btn.CornerRadius = unit.Dp(8)
	btn.Inset = layout.Inset{Top: unit.Dp(8), Bottom: unit.Dp(8), Left: unit.Dp(16), Right: unit.Dp(16)}
	return btn.Layout(gtx)
}

// wrapH lays out `count` widgets in a flowing horizontal row, wrapping to
// the next line when the running width would exceed gtx.Constraints.Max.X.
func wrapH(gtx layout.Context, count int, child func(gtx layout.Context, i int) layout.Dimensions) layout.Dimensions {
	maxW := gtx.Constraints.Max.X
	gtx2 := gtx
	gtx2.Constraints.Min = image.Point{}

	type placed struct {
		call op.CallOp
		x, y int
	}
	items := make([]placed, 0, count)
	var lineW, lineH, totalH, totalW int
	for i := range count {
		macro := op.Record(gtx.Ops)
		dims := child(gtx2, i)
		call := macro.Stop()
		w, h := dims.Size.X, dims.Size.Y
		if lineW+w > maxW && lineW > 0 {
			totalH += lineH
			lineW = 0
			lineH = 0
		}
		items = append(items, placed{call: call, x: lineW, y: totalH})
		lineW += w
		lineH = max(lineH, h)
		totalW = max(totalW, lineW)
	}
	totalH += lineH
	for _, it := range items {
		tr := op.Offset(image.Point{X: it.x, Y: it.y}).Push(gtx.Ops)
		it.call.Add(gtx.Ops)
		tr.Pop()
	}
	return layout.Dimensions{Size: image.Point{X: totalW, Y: totalH}}
}

// radioChip draws one selectable chip. The caller must run e.Update(gtx)
// once before drawing the chips, so every chip sees the same selection in
// this frame. A disabled chip (target already in use) can't be selected.
func radioChip(gtx layout.Context, th *material.Theme, e *widget.Enum, value, label string, disabled bool) layout.Dimensions {
	selected := !disabled && e.Value == value
	bg, fg := colorBadge, colorBadgeText
	switch {
	case selected:
		bg, fg = colorAccent, colorWhite
	case disabled:
		fg = colorDisabled
		label += " (in use)"
	}
	chip := func(gtx layout.Context) layout.Dimensions {
		return pill(gtx, th, label, 14, bg, fg, layout.Inset{Top: unit.Dp(6), Bottom: unit.Dp(6), Left: unit.Dp(12), Right: unit.Dp(12)}, material.Body2)
	}
	if disabled {
		return chip(gtx)
	}
	return e.Layout(gtx, value, chip)
}

func pill(gtx layout.Context, th *material.Theme, txt string, radiusDp float32, bg, fg color.NRGBA, inset layout.Inset, style func(*material.Theme, string) material.LabelStyle) layout.Dimensions {
	radius := gtx.Dp(unit.Dp(radiusDp))
	macro := op.Record(gtx.Ops)
	dims := inset.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		lbl := style(th, txt)
		lbl.Color = fg
		return lbl.Layout(gtx)
	})
	call := macro.Stop()
	stack := clip.UniformRRect(image.Rectangle{Max: dims.Size}, radius).Push(gtx.Ops)
	paint.Fill(gtx.Ops, bg)
	call.Add(gtx.Ops)
	stack.Pop()
	return dims
}

func badge(gtx layout.Context, th *material.Theme, txt string) layout.Dimensions {
	if txt == "" {
		return layout.Dimensions{}
	}
	return pill(gtx, th, txt, 6, colorBadge, colorBadgeText, layout.Inset{Top: unit.Dp(2), Bottom: unit.Dp(2), Left: unit.Dp(8), Right: unit.Dp(8)}, material.Caption)
}

type pillKind int

const (
	pillUnmounted pillKind = iota
	pillMounted
	pillLocked
)

func statusPill(gtx layout.Context, th *material.Theme, k pillKind) layout.Dimensions {
	txt, bg, fg := "Not mounted", rgb(0x35, 0x2a, 0x1c), colorWarn
	switch k {
	case pillMounted:
		txt, bg, fg = "Mounted", rgb(0x12, 0x2e, 0x22), colorOk
	case pillLocked:
		txt, bg, fg = "Locked", colorBadge, colorBadgeText
	}
	return pill(gtx, th, txt, 10, bg, fg, layout.Inset{Top: unit.Dp(3), Bottom: unit.Dp(3), Left: unit.Dp(10), Right: unit.Dp(10)}, material.Caption)
}

func paintBg(gtx layout.Context, c color.NRGBA) { paint.Fill(gtx.Ops, c) }

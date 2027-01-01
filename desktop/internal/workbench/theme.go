package workbench

import (
	"fmt"
	"runtime"
	"strings"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
	"github.com/egoist/mygo/ui/shader"
	"github.com/egoist/mygo/ui/syntax"
)

func pair(light, dark string) s.Color { return s.LightDark(s.Hex(light), s.Hex(dark)) }

var (
	canvas        = pair("#ffffff", "#151517")
	side          = pair("#f8f9fa", "#1b1b1c")
	surface       = pair("#ffffffeb", "#28292dea")
	glass         = pair("#fcfdfebd", "#303136b3")
	composerColor = pair("#ffffffe6", "#2c2c2ee0")
	userPill      = pair("#edf3ff", "#2c2c2e")
	subtle        = pair("#f8f9fa", "#232324")
	soft          = pair("#f5f6f7", "#2c2c2e")
	hover         = pair("#2631480f", "#ffffff14")
	tint          = pair("#ebecee", "#353538")
	ink           = pair("#0f1115", "#f5f7fa")
	secondary     = pair("#61666b", "#cfd3d6")
	quiet         = pair("#81858c", "#adb2b8")
	faint         = pair("#adb2b8", "#61666b")
	hairline      = pair("#00000012", "#ffffff0f")
	line          = pair("#0000001a", "#ffffff1f")
	heavyLine     = pair("#00000029", "#ffffff33")
	solid         = ink
	onSolid       = pair("#ffffff", "#0f1115")
	solidHover    = pair("#43454a", "#ebecee")
	accent        = pair("#416eff", "#7aaaff")
	accentHover   = pair("#345fe0", "#8db7ff")
	okColor       = pair("#2e6f52", "#6fb596")
	warnColor     = pair("#8a6732", "#c8a774")
	danger        = pair("#9f2d2d", "#e07b7b")
	errorLine     = pair("#f3d5d5", "#4b2d32")
	errorBg       = pair("#fdf4f4", "#2b1d20")
	feedback      = ui.Animate(&ui.Transition{Animation: ui.Animation{Duration: 100 * time.Millisecond}, Colors: true, Opacity: true, Shadow: true})
	muted         = s.Of(s.TextColor(secondary), s.FontSize(12))
	strong        = s.FontWeight(s.Semibold)
	flat          = s.Of(s.Background(s.Transparent), s.BorderWidth(0), s.Radius(8), s.Padding(7, 10), s.Hover(s.Background(hover)), s.Pressed(s.Background(tint)), feedback)
	actionStyle   = s.Of(flat, s.Background(solid), s.TextColor(onSolid), s.Hover(s.Background(solidHover)), s.FontSize(13), strong, s.Height(38))
	composerStyle = s.Of(s.Background(composerColor), s.Radius(28), s.BorderColor(line), s.BorderWidth(.5), s.Shadow(
		s.BoxShadow{Y: 4, Blur: 16, Color: pair("#00000008", "#0000003d")}, s.BoxShadow{Blur: 24, Color: pair("#00000008", "#00000029")}))
	raised = s.Of(s.Background(surface), s.BorderWidth(.5), s.BorderColor(line), s.Shadow(
		s.BoxShadow{Y: 3, Blur: 10, Color: pair("#0000000a", "#0000006b")}, s.BoxShadow{Blur: 20, Color: pair("#00000012", "#00000042")}))
	bar = s.Of(s.Height(52), s.Align(s.Center), s.Gap(6), s.Padding(0, 16), s.NoShrink(true))
)

func fonts() (string, string) {
	switch runtime.GOOS {
	case "windows":
		return "Segoe UI, Microsoft YaHei, Arial", "JetBrains Mono, Fira Code, Consolas, Microsoft YaHei, monospace"
	case "darwin":
		return "", "Menlo"
	default:
		return "", "monospace"
	}
}

func windowTheme(t *ui.Theme) *ui.Theme {
	color := t.Resolve
	t.Font, _ = fonts()
	t.FontSize, t.Radius = 14, 8
	t.Background, t.Surface, t.Border, t.BorderStrong = color(canvas), color(canvas), color(line), color(heavyLine)
	t.SurfaceHover, t.SurfacePressed = color(subtle), color(tint)
	t.Text, t.TextMuted = color(ink), color(secondary)
	t.Accent, t.AccentText = color(accent), color(onSolid)
	t.AccentHover, t.AccentPressed = color(accentHover), color(accentHover)
	t.MenuHighlight, t.MenuHighlightText = color(tint), color(ink)
	t.Danger, t.Warning, t.Success = color(danger), color(warnColor), color(okColor)
	t.Focus, t.Selection = color(accent).Alpha(.55), color(accent).Alpha(.24)
	t.FocusRingWidth, t.FocusRingOffset = 1, 0
	return t
}

var codeColors = func() *markdown.CodeColors {
	c := &markdown.CodeColors{Text: ink}
	set := func(color s.Color, keys ...syntax.TokenKind) {
		for _, key := range keys {
			c.Tokens[key].Color = color
		}
	}
	set(pair("#787880", "#80808a"), syntax.TokenComment)
	set(pair("#18181b", "#dedee3"), syntax.TokenKeyword, syntax.TokenOperator)
	set(pair("#27272a", "#ccccd4"), syntax.TokenFunction, syntax.TokenType)
	set(pair("#3b5d4f", "#8eb8a3"), syntax.TokenString, syntax.TokenRegexp)
	set(pair("#6b4f35", "#c9aa85"), syntax.TokenNumber, syntax.TokenConstant)
	set(pair("#3f4d63", "#9ab0cf"), syntax.TokenProperty, syntax.TokenAttribute, syntax.TokenTag)
	set(okColor, syntax.TokenInserted)
	set(danger, syntax.TokenDeleted, syntax.TokenInvalid)
	c.Tokens[syntax.TokenKeyword].Bold = true
	return c
}()

func (w *Window) markdownOptions() *markdown.Options {
	prefs := w.desktop.prefs.Peek()
	body, code := float32(prefs.BodySize), float32(prefs.CodeSize)
	font, mono := fonts()
	t := &markdown.Theme{
		Font: font, CodeFont: mono, FontSize: body, CodeSize: code / body,
		LineHeight: 1.75, CodeLineHeight: 1.65,
		Text: ink, Strong: ink, Muted: quiet, Link: accent, Code: ink,
		BlockSpacing: 14 / body, ItemSpacing: 5 / body, ListIndent: 22 / body,
		QuoteBar: heavyLine, QuoteText: secondary, Rule: line,
		InlineCodePadding: 4 / body, CodeBackground: soft, CodeBlockBackground: side, CodeBlockBorder: hairline,
		CodeBlockRadius: 12, CodeBlockPadding: 17 / body, CodeColors: codeColors,
		TableBorder: line, TableHeader: subtle,
	}
	for i, size := range []float32{21, 19, 17, 15, 14, 14} {
		t.Headings[i] = markdown.HeadingStyle{Size: size / body, Weight: s.Semibold, Top: 18 / body, Bottom: 8 / body}
	}
	return &markdown.Options{ShareSelection: true, Theme: t, CodeBlock: codeBlock, OnLink: func(dest string) bool { return w.documentLink("", dest) }}
}

// The background of a glass surface is drawn separately from its text.
type frosted struct{ color s.Color }

var frost = shader.MustCompile(`package main
var Tint vec4
func Fragment(dst vec4, pos vec2) vec4 {
    b := backdropSample(pos)
    luma := dot(b.rgb,vec3(0.213,0.715,0.072))
    saturated := mix(vec3(luma),b.rgb,1.5)
    return vec4(mix(saturated,Tint.rgb,Tint.a),1)
}
`)

func (f frosted) PaintMaterial(p *ui.Painter, r ui.Rect, radii [4]float32) {
	if !p.Accelerated() {
		// A large backdrop filter on every animation frame is expensive in software.
		p.Fill(r, canvas, radii[0])
		p.Fill(r, f.color, radii[0])
		return
	}
	frost.Draw(p, r, shader.Options{Radius: radii[0], BackdropBlur: 40, Uniforms: map[string]any{"Tint": p.Theme().Resolve(f.color)}})
}

func codeBlock(b *markdown.CodeBlockView) {
	folded := ui.NewSignal(false)
	ui.Column().Style(s.Background(side), s.Radius(12), s.BorderWidth(1), s.BorderColor(hairline), s.Overflow(s.Clip)).Children(func() {
		ui.Row().Style(s.Align(s.Center), s.Background(subtle), s.Padding(3, 6, 3, 10), s.Gap(6)).Children(func() {
			ui.Button(func() string {
				if folded.Get() {
					return "▸ " + tr("Expand code")
				}
				return "▾ " + tr("Collapse code")
			}).Style(flat, muted).OnClick(func() { folded.Set(!folded.Peek()) })
			ui.Text(b.Language).Unselectable().Style(strong, ellipsis, s.Grow(1))
			ui.Text(func() string {
				text := b.Code()
				n := strings.Count(text, "\n")
				if text != "" && !strings.HasSuffix(text, "\n") {
					n++
				}
				if n == 1 {
					return tr("1 line")
				}
				return fmt.Sprintf(tr("%d lines"), n)
			}).Unselectable().Style(muted)
			b.CopyButton()
		})
		ui.Show(func() bool { return !folded.Get() }, func() { b.Body() })
	})
}

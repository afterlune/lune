package workbench

import (
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"math"
	"time"
)

// The same 152 × 86 lunar tide as the browser client. The arc and trail
// are shared by all samples in a frame.
const (
	tideDuration = 5400 * time.Millisecond
	tideInterval = 14 * time.Second
	tideCols     = 152
	tideRows     = 86
)

func smooth(a, b, x float64) float64 {
	t := max(0., min(1., (x-a)/(b-a)))
	return t * t * (3 - 2*t)
}

func bell(x float64) float64 { return math.Exp(-x * x) }

func lunarMask(t float64) func(x, y float64) float64 {
	travel := smooth(.04, .94, t)
	arch := func(v, power float64) float64 {
		return math.Pow(math.Max(0, math.Sin(math.Min(1, v/.9)*math.Pi)), power)
	}
	height := arch(t, .78)
	cx, cy := .19+.62*travel, .80-.52*height
	sn, cs := math.Sincos(-.68 + travel*1.38)
	var spray [8][2]float64
	for i := range spray {
		j := float64(i)
		u := max(0., travel-(j+1)*.044)
		spray[i] = [2]float64{.19 + u*.62 + math.Sin(j*2.4)*.028, .78 - arch(u, .82)*.49 + float64(1-2*(i%2))*(.016+float64(i%3)*.009)}
	}
	splash := max(bell((t-.16)/.16), .9*bell((t-.8)/.17), .44*height)
	origin, wave := .28, t*.64+.035
	if t >= .5 {
		origin, wave = .72, (t-.42)*.7+.035
	}
	return func(x, y float64) float64 {
		dx, dy := (x-cx)*1.06, (y-cy)*1.44
		u, v := dx*cs+dy*sn, dy*cs-dx*sn
		outer := (1 - smooth(.182, .224, math.Hypot(u*.9, v))) * smooth(.144, .186, math.Hypot(u*.94-.068, v+.056))
		echo := (1 - smooth(.14, .175, math.Hypot(u*1.04+.032, v-.022))) * smooth(.11, .145, math.Hypot(u*1.04-.025, v+.022)) * .55
		a := max(outer, echo)
		if y > .69 {
			a *= (1 - smooth(.69, .82, y)) * .38 * (math.Sin(x*62-t*16)*.35 + .65)
		}
		if height > .1 {
			for i, d := range spray {
				if d[1] > .715 || math.Abs(x-d[0]) > .034 {
					continue
				}
				distance := math.Hypot((x-d[0])*1.15, (y-d[1])*1.48)
				a = max(a, (1-smooth(.008, .034, distance))*(.55-float64(i)*.045))
			}
		}
		if math.Abs(y-.69) < .09 {
			r := math.Abs(x - origin)
			rings := max(bell((r-wave)/.052), .7*bell((r-wave*.56)/.038), .45*bell((r-wave*.3)/.028))
			a = max(a, .92*bell((y-.69)/.026)*splash*(.26+.74*rings))
		}
		return a
	}
}

func (w *Window) ambient() {
	ui.Show(func() bool { return !w.desktop.hidden.Get() }, func() {
		var next, started time.Time
		var code, clicked bool
		scene := ui.Box().Style(s.Position(s.Absolute), s.Top(0), s.Left(0), s.Width(s.Fill), s.Height(s.Fill))
		scene.OnClick(func() {
			if started.IsZero() {
				clicked = true
				scene.Repaint()
			}
		})
		scene.Draw(func(p *ui.Painter, box ui.Rect) {
			if p.ReduceMotion() || box.W <= 0 || box.H <= 0 {
				return
			}
			now := p.Now()
			if next.IsZero() {
				next = now.Add(360 * time.Millisecond)
			}
			due := !now.Before(next)
			if due {
				next = next.Add(tideInterval)
				if next.Before(now) {
					next = now.Add(tideInterval)
				}
			}
			if started.IsZero() && (due || clicked) {
				started, code = now, !code
			}
			clicked = false
			if started.IsZero() || now.Sub(started) >= tideDuration {
				started = time.Time{}
				p.RepaintAfter(next.Sub(now))
				return
			}
			t := float64(now.Sub(started)) / float64(tideDuration)
			p.RepaintAfter(time.Second / 24)
			drawTide(p, box, t, code)
		})
	})
}

func drawTide(p *ui.Painter, box ui.Rect, t float64, code bool) {
	width := min(max(box.W*.94, 700), box.H*1.65, 1120)
	cell := width / tideCols
	left, top := box.X+(box.W-width)/2, box.Y+box.H*.36-cell*tideRows/2
	opacity := float32(min(1., t*8, (1-t)*5.5)) * .18
	mask := lunarMask(t)
	p.Clip(box, 0, func() {
		if code {
			phrases := []string{"core.run()", "subagent()", "runtime.subscribe()", "session.rewind()", "ctx.tools", "MCP.connect()", "agent.plan()", "await turn.wait()", "stream.flush()", "model.list()", "const state = idle", "// Lune Runtime"}
			seed := uint32(0x9e3779b9)
			random := func() float32 {
				seed = seed*1664525 + 1013904223
				return float32(float64(seed) / 4294967296)
			}
			_, mono := fonts()
			size := min(max(width/95, 7), 10)
			font := s.Of(s.Font(mono), s.FontSize(size), s.FontWeight(s.Medium))
			layouts := make([]*ui.TextLayout, len(phrases))
			for i, phrase := range phrases {
				layouts[i] = p.ShapeText(phrase, font, 0)
			}
			for y := size; y < cell*tideRows; y += size * 1.35 {
				ny := float64(y / (cell * tideRows))
				for x := -random() * size * 8; x < width; {
					l := layouts[min(len(layouts)-1, int(random()*float32(len(layouts))))]
					alpha := opacity * .96 * (.58 + random()*.42)
					dx := l.Width / float32(len(l.Runes))
					p.TextColored(l, left+x, top+y-l.Height/2, ink, func(i int) (s.Color, bool) {
						a := mask(float64((x+float32(i)*dx)/width), ny)
						return ink.Alpha(alpha * float32(min(1., a*1.18))), true
					})
					x += l.Width + size*(.45+random()*.7)
				}
			}
			return
		}
		for j := range tideRows {
			for i := range tideCols {
				a := float32(mask((float64(i)+.5)/tideCols, (float64(j)+.5)/tideRows))
				if a < .025 {
					continue
				}
				r := cell * .45 * (.26 + .74*a)
				p.Fill(ui.Rect{X: left + (float32(i)+.5)*cell - r, Y: top + (float32(j)+.5)*cell - r, W: r * 2, H: r * 2}, ink.Alpha(a*opacity*.88), r)
			}
		}
	})
}

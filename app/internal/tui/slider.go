package tui

import (
	"fmt"
	"math"
	"strings"
	"unicode/utf8"

	"charm.land/lipgloss/v2"
)

// continuousSliderSpec describes a stepless continuous slider for numeric
// parameters such as context window, max output tokens, compaction threshold,
// and goal token budget. Zero represents ZeroLabel ("Auto" or "Off").
type continuousSliderSpec struct {
	Unit         string // "tokens" or "percent"
	Min          int64
	Max          int64
	ZeroLabel    string // "Auto" or "Off"
	DefaultValue int64  // optional provider default shown beside Auto, e.g. Auto (272K)
}

func contextWindowSliderSpec(modelDefault, current int64) continuousSliderSpec {
	upper := int64(4_000_000)
	if modelDefault > 0 && modelDefault*2 > upper {
		upper = modelDefault * 2
	}
	if current > upper {
		upper = current
	}
	return continuousSliderSpec{
		Unit:         "tokens",
		Min:          16_000,
		Max:          upper,
		ZeroLabel:    "Auto",
		DefaultValue: modelDefault,
	}
}

func outputWindowSliderSpec(modelDefault, current int64) continuousSliderSpec {
	upper := int64(256_000)
	if modelDefault > 0 && modelDefault*2 > upper {
		upper = modelDefault * 2
	}
	if current > upper {
		upper = current
	}
	return continuousSliderSpec{
		Unit:         "tokens",
		Min:          1_000,
		Max:          upper,
		ZeroLabel:    "Auto",
		DefaultValue: modelDefault,
	}
}

func compactThresholdSliderSpec() continuousSliderSpec {
	return continuousSliderSpec{
		Unit:      "percent",
		Min:       1,
		Max:       100,
		ZeroLabel: "Off",
	}
}

func goalBudgetSliderSpec(current int64) continuousSliderSpec {
	upper := int64(5_000_000)
	if current > upper {
		upper = current
	}
	return continuousSliderSpec{
		Unit:      "tokens",
		Min:       10_000,
		Max:       upper,
		ZeroLabel: "Off",
	}
}

const sliderZeroThreshold = 0.02
const sliderRangeStart = 0.04

func sliderPosFromValue(spec continuousSliderSpec, value int64) float64 {
	if value <= 0 || spec.Max <= spec.Min {
		return 0
	}
	if value <= spec.Min {
		return sliderRangeStart
	}
	if value >= spec.Max {
		return 1.0
	}
	var frac float64
	if spec.Unit == "tokens" && spec.Min > 0 {
		lo := math.Log(float64(spec.Min))
		hi := math.Log(float64(spec.Max))
		frac = (math.Log(float64(value)) - lo) / (hi - lo)
	} else {
		frac = float64(value-spec.Min) / float64(spec.Max-spec.Min)
	}
	return sliderRangeStart + (1.0-sliderRangeStart)*max(0, min(1, frac))
}

func sliderSnapToken(value int64) int64 {
	var step int64
	switch {
	case value < 32_000:
		step = 1_000
	case value < 128_000:
		step = 4_000
	case value < 512_000:
		step = 8_000
	case value < 1_000_000:
		step = 16_000
	case value < 2_000_000:
		step = 32_000
	default:
		step = 64_000
	}
	return ((value + step/2) / step) * step
}

func sliderValueFromPos(spec continuousSliderSpec, t float64) int64 {
	if t <= sliderZeroThreshold || spec.Max <= spec.Min {
		return 0
	}
	if t <= sliderRangeStart {
		return spec.Min
	}
	if t >= 1.0 {
		return spec.Max
	}
	frac := (t - sliderRangeStart) / (1.0 - sliderRangeStart)
	var raw float64
	if spec.Unit == "tokens" && spec.Min > 0 {
		lo := math.Log(float64(spec.Min))
		hi := math.Log(float64(spec.Max))
		raw = math.Exp(lo + frac*(hi-lo))
	} else {
		raw = float64(spec.Min) + frac*float64(spec.Max-spec.Min)
	}
	v := int64(math.Round(raw))
	if spec.Unit == "tokens" {
		v = sliderSnapToken(v)
	}
	return max(spec.Min, min(spec.Max, v))
}

func sliderFineStep(spec continuousSliderSpec, current int64, delta int) int64 {
	if spec.Unit == "percent" {
		return 1
	}
	probe := current
	if probe <= 0 {
		probe = spec.Min
	}
	switch {
	case probe < 10_000:
		return 1_000
	case probe < 64_000:
		if delta < 0 && probe <= 16_000 {
			return 2_000
		}
		return 4_000
	case probe < 256_000:
		return 8_000
	case probe < 1_000_000:
		return 16_000
	case probe < 2_000_000:
		return 32_000
	default:
		return 64_000
	}
}

func sliderStepValue(spec continuousSliderSpec, current int64, delta int, coarse bool) int64 {
	if delta == 0 {
		return current
	}
	step := sliderFineStep(spec, current, delta)
	if coarse {
		step *= 5
	}
	if delta > 0 {
		if current <= 0 {
			return spec.Min
		}
		next := current + step
		if spec.Unit == "tokens" && next > spec.Min {
			next = sliderSnapToken(next)
			if next <= current {
				next = current + step
			}
		}
		return min(spec.Max, next)
	}
	if current <= 0 || current <= spec.Min {
		return 0
	}
	next := current - step
	if next < spec.Min {
		return spec.Min
	}
	if spec.Unit == "tokens" {
		next = sliderSnapToken(next)
		if next >= current {
			next = max(spec.Min, current-step)
		}
	}
	return max(0, next)
}

func formatSliderValue(spec continuousSliderSpec, value int64) string {
	if value <= 0 {
		if spec.DefaultValue > 0 && spec.Unit == "tokens" {
			return fmt.Sprintf("%s (%s)", spec.ZeroLabel, formatTokenCount(spec.DefaultValue))
		}
		return spec.ZeroLabel
	}
	if spec.Unit == "percent" {
		return fmt.Sprintf("%d%%", value)
	}
	if spec.DefaultValue > 0 && value != spec.DefaultValue {
		if value > spec.DefaultValue {
			return formatTokenCount(value) + " ↑"
		}
		return formatTokenCount(value)
	}
	return formatTokenCount(value)
}

// renderContinuousSlider renders a smooth horizontal bar ("──────●──────") with
// an exact readout label. Both filled and unfilled track segments use the exact
// same non-bold glyph so terminal advance width never shifts while sliding or
// changing focus.
func renderContinuousSlider(spec continuousSliderSpec, value int64, focused, editing bool, input, activeColor string, trackWidth int) (track string, label string) {
	if trackWidth < 6 {
		trackWidth = 6
	}
	th := activeTheme()
	filledStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(th.TextPrimary))
	thumbStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(activeColor))
	if focused {
		filledStyle = lipgloss.NewStyle().Foreground(lipgloss.Color(activeColor))
		thumbStyle = thumbStyle.Bold(true)
	}
	emptyStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(th.TextMuted)).Faint(true)
	pos := sliderPosFromValue(spec, value)
	thumb := int(math.Round(pos * float64(trackWidth-1)))
	thumb = clamp(thumb, 0, trackWidth-1)
	var b strings.Builder
	if thumb > 0 {
		b.WriteString(filledStyle.Render(strings.Repeat("─", thumb)))
	}
	b.WriteString(thumbStyle.Render("●"))
	if right := trackWidth - thumb - 1; right > 0 {
		b.WriteString(emptyStyle.Render(strings.Repeat("─", right)))
	}
	track = b.String()
	bracketStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(activeColor)).Bold(true)
	if editing {
		label = bracketStyle.Render("[") + styleTextPrimary().Bold(true).Render(input+"▏") + bracketStyle.Render("]")
	} else {
		text := "[" + formatSliderValue(spec, value) + "]"
		if focused {
			label = bracketStyle.Render(text)
		} else {
			label = styleTextMuted().Render(text)
		}
	}
	return track, label
}

func appendCappedText(base, add string, maxBytes int) string {
	for _, r := range add {
		n := utf8.RuneLen(r)
		if n < 0 || len(base)+n > maxBytes {
			break
		}
		base += string(r)
	}
	return base
}

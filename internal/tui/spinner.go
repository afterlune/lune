package tui

import (
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"github.com/afterlune/lune/internal/terminaltext"
	"github.com/charmbracelet/x/ansi"
)

type SpinnerVerbs struct {
	Mode  string   `json:"mode"`
	Verbs []string `json:"verbs"`
}

var defaultVerbs = append(strings.Fields(`
Pondering Contemplating Reflecting Considering Wondering Musing Dreaming Imagining Exploring Investigating
Reasoning Decoding Untangling Unraveling Connecting Mapping Discovering Sketching Brainstorming Meditating
Calculating Puzzling Analyzing Deliberating Speculating Synthesizing Visualizing Interpreting Cogitating Daydreaming
Brewing Crafting Forging Weaving Building Assembling Creating Composing Shaping Sculpting
Polishing Refining Distilling Mixing Kneading Baking Simmering Stirring Whisking Roasting
Tinkering Stitching Knitting Carving Painting Designing Drafting Arranging Folding Engineering
Juggling Dancing Wandering Humming Whistling Skating Hopping Bouncing Wiggling Twirling
Skipping Galloping Surfing Diving Floating Gliding Sailing Swooping Zooming Grooving
Spinning Shuffling Swaying Waltzing Strolling Snooping Scurrying Sprinting Warming Stretching
Moonwalking Orbiting Stargazing Launching Drifting Cruising Docking Landing Beaming Pulsing
Radiating Shimmering Glittering Twinkling Glowing Sparkling Soaring Ascending Descending Eclipsing
Gravitating Rotating Revolving Accelerating Igniting Blazing Navigating Scanning Charting Teleporting
Conjuring Enchanting Summoning Transmuting Manifesting Channeling Bewitching Charming Levelling Transforming
Crystallizing Materializing Disappearing Reappearing Whispering Casting Divining Scrying Morphing Alchemizing
`), "Reversing entropy", "Consulting the Moon", "Herding bytes", "Feeding the hamsters", "Counting stars", "Chasing comets", "Aligning planets", "Hatching ideas", "Catching photons", "Folding spacetime")

func (cfg SpinnerVerbs) words() []string {
	var words []string
	if cfg.Mode == "append" {
		words = slices.Clone(defaultVerbs)
	}
	if cfg.Mode == "append" || cfg.Mode == "replace" {
		for _, v := range cfg.Verbs {
			v = strings.Join(strings.Fields(terminaltext.Sanitize(ansi.Strip(v))), " ")
			v = strings.TrimSpace(strings.TrimRight(v, ".…"))
			if v != "" && !slices.Contains(words, v) {
				words = append(words, v)
			}
		}
	}
	if len(words) == 0 {
		return defaultVerbs
	}
	return words
}

type spinnerState struct {
	words, recent      []string
	current, execution string
	next               time.Time
}

func (s *spinnerState) advance(now time.Time, execution string, pick func(int) int) {
	if s.current != "" && (execution == "" || s.execution == "" || execution == s.execution) {
		if execution != "" {
			s.execution = execution
		}
		if len(s.words) == 1 || now.Before(s.next) {
			return
		}
	}
	if len(s.words) == 0 {
		s.words = defaultVerbs
	}
	n := pick(len(s.words) - len(s.recent))
	for _, word := range s.words {
		if slices.Contains(s.recent, word) {
			continue
		}
		if n == 0 {
			s.current = word
			break
		}
		n--
	}
	s.execution = execution
	s.recent = append(s.recent, s.current)
	s.recent = s.recent[max(0, len(s.recent)-min(10, len(s.words)-1)):]
	s.next = now.Add(time.Duration(5+pick(11)) * time.Second)
}

func (m *tuiModel) syncSpinner(tick bool) {
	s := &m.spinner
	if !m.run.running || m.run.restoringSession {
		s.current, s.execution = "", ""
		m.run.spinnerTools = nil
		return
	}
	if !tick && s.current != "" && (s.execution == m.run.runningExecution || m.run.runningExecution == "") {
		return
	}
	old := s.current
	s.advance(time.Now(), m.run.runningExecution, rand.IntN)
	if old != s.current {
		m.view.invalidateLive()
	}
}

func (m *tuiModel) workingLabel(width int) string {
	label := "Working"
	switch {
	case m.run.restoringSession:
		label = "Restoring"
	case m.activeApproval != nil:
		label = "Awaiting approval"
	case m.activeQuestion != nil || m.activePlanReview != nil:
		label = "Awaiting input"
	case m.activeRecovery != nil && !m.activeRecovery.RetryNotBefore.IsZero():
		label = "Retrying"
	case m.activeRecovery != nil || m.activeToolRecovery != nil:
		label = "Recovery"
	case m.usage.compacting:
		label = "Compacting"
	case m.run.taskActivity != "":
		label = m.run.taskActivity
	case len(m.run.spinnerTools) > 1:
		label = "Running tools"
	case len(m.run.spinnerTools) == 1:
		for _, name := range m.run.spinnerTools {
			label = "Running " + name
		}
	case m.spinner.current != "":
		label = m.spinner.current + "…"
	case m.run.thinking:
		label = "Thinking"
	}
	return sanitizeAndTruncateLine(label, max(2, width))
}

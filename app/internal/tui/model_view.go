package tui

import (
	"slices"
	"strings"
	"time"

	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	tuiMarkdown "github.com/afterlune/lune/app/internal/tui/markdown"
	"github.com/charmbracelet/x/ansi"
)

// updateLayout recalculates viewport and composer dimensions based on terminal window size.
func (m *tuiModel) updateLayout() {
	if m.width <= 0 || m.height <= 0 {
		return
	}

	if m.width < 24 || m.height < 10 {
		return
	}
	contentWidth := max(20, m.width-4)
	// renderComposerBand insets the composer content by one leading column.
	m.input.composer.SetWidth(contentWidth - 1)

	// Measure bottom components height:
	// - Blank line gap before composer: 1 line
	// - Composer band: composer height (1 to 5) + 2 padding rows
	// - Footer: 2 lines
	// - Queued band if present
	// - Pinned working band (spacer and status line)
	// - Popup / Question / Approval / Plan review / Recovery if open
	gapHeight := 1
	if m.activePlanReview != nil {
		// Only plan review renders a second gap above the panel.
		gapHeight++
	}
	composerBandHeight := m.input.composer.Height() + 2
	footerHeight := 2

	queuedHeight := 0
	if band := renderQueuedBand(m, contentWidth); band != "" {
		queuedHeight = lipgloss.Height(band)
	}
	workingHeight := 0
	if m.showWorkingBand() {
		workingHeight = 2
	}

	baseOccupied := gapHeight + composerBandHeight + footerHeight + queuedHeight + workingHeight
	m.overlayMaxRows = max(0, m.height-baseOccupied-1)
	m.layoutReady = true
	_, modalHeight := m.overlaySection(contentWidth)
	occupied := baseOccupied + modalHeight
	vpHeight := max(1, m.height-occupied)

	widthChanged := (contentWidth != m.viewport.Width())
	heightChanged := (vpHeight != m.viewport.Height())

	if widthChanged {
		m.viewport.SetWidth(contentWidth)
	}
	if heightChanged {
		m.viewport.SetHeight(vpHeight)
		if m.view.windowedTail || m.view.livePartial {
			m.view.invalidateLive()
			m.view.transcriptDirty = true
		}
	}

	entriesChanged := (len(m.entries) != m.view.cachedEntryCount)
	needRefresh := widthChanged || entriesChanged || m.view.cachedDirty || m.view.transcriptDirty || m.view.liveDirty || m.trailingRoundViewChanged()
	if needRefresh {
		m.refreshViewportContent()
	}
	if heightChanged && !m.view.windowedTail && !m.view.toolRevealWindowed {
		m.positionTranscript()
	}
	if !m.run.processing && (m.view.windowedTail || m.view.livePartial) {
		m.restoreTranscriptWindow()
	}
}

// overlaySection returns the one overlay the layout must reserve space for, its
// rendered text and the rows it occupies. Modal overlays come from modalState; the
// memory input prompt, the MCP authentication panel, the task cards and the
// autocomplete popup follow in the same priority order so the reserved height and
// the rendered text can never disagree.
func (m *tuiModel) overlaySection(contentWidth int) (string, int) {
	active := m.modals.active()
	var view string
	switch {
	case active == modalShortcuts:
		view = renderShortcutsPanel(contentWidth)
	case active == modalAgents:
		view = m.renderAgentsPanel(contentWidth)
	case active == modalRewind:
		view = m.renderRewind(contentWidth)
	case active == modalSessions:
		view = renderSessionsModal(m, contentWidth)
	case active == modalMCPPicker:
		view = renderMCPServerPicker(m, contentWidth)
	case active == modalTheme:
		view = renderThemePicker(m, contentWidth)
	case active == modalModel:
		view = renderModelPicker(m, contentWidth)
	case active == modalRecoveryPicker:
		view = m.renderRecoveryPicker(contentWidth)
	case active == modalPermission:
		view = renderPermissionPicker(m, contentWidth)
	case active == modalProcess:
		view = renderProcessPicker(m, contentWidth)
	case m.modals.mcp.authName != "":
		view = renderMCPAuthPanel(m, contentWidth)
	case active == modalToolPager:
		view = renderToolPagerModal(m, contentWidth)
	case active == modalDiff:
		view = renderDiffModal(m, contentWidth)
	case active == modalTitle:
		view = renderTitleModal(m, contentWidth)
	case active == modalExport:
		view = renderExportModal(m, contentWidth)
	case active == modalGoal:
		view = renderGoalModal(m, contentWidth)
	case active == modalToolchains:
		view = renderToolchainsModal(m, contentWidth)
	case active == modalInspector:
		view = renderInspectorModal(m, contentWidth)
	case active == modalHelp:
		view = renderHelpModal(m, contentWidth)
	case active == modalMemory:
		view = renderMemoryModal(m, contentWidth)
	case active == modalQueue:
		view = renderQueueModal(m, contentWidth)
	case m.activeCardKind() != cardNone:
		switch m.activeCardKind() {
		case cardRecovery:
			view = renderRecoveryPanel(m.activeRecovery, contentWidth)
		case cardToolRecovery:
			view = renderToolRecoveryPanel(m.activeToolRecovery, contentWidth)
		case cardApproval:
			view = renderApprovalPanel(m.activeApproval, contentWidth)
		case cardQuestion:
			view = renderQuestionPanel(m.activeQuestion, contentWidth)
		case cardOrchestrator:
			view = renderOrchestrator(m, contentWidth)
		case cardEffort:
			view = renderEffortPicker(m, contentWidth)
		case cardPlanReview:
			view = renderPlanReviewPanel(m.activePlanReview, contentWidth)
		}
	case m.input.autocompleteOpen && len(m.input.autocompleteItems) > 0:
		rows := maxVisibleAutocomplete
		if m.layoutReady {
			rows = min(rows, m.overlayMaxRows)
		}
		view = renderAutocompletePopup(m.input.autocompleteItems, m.input.autocompleteIndex, contentWidth, rows)
	default:
		return "", 0
	}
	if m.layoutReady {
		view = fitOverlayHeight(view, m.overlayMaxRows)
	}
	if view == "" {
		return "", 0
	}
	return view, lipgloss.Height(view)
}

func fitOverlayHeight(view string, maxRows int) string {
	if view == "" || maxRows <= 0 {
		return ""
	}
	lines := strings.Split(view, "\n")
	if len(lines) <= maxRows {
		return view
	}
	selected := -1
	for i, line := range lines {
		if strings.Contains(ansi.Strip(line), "›") {
			selected = i
			break
		}
	}
	if selected < 0 {
		return strings.Join(lines[:maxRows], "\n")
	}
	if maxRows < 4 {
		priority := []int{selected}
		if maxRows >= 2 && selected != 0 {
			priority = append(priority, 0)
		}
		if maxRows >= 3 && selected != len(lines)-1 {
			priority = append(priority, len(lines)-1)
		}
		for i := 0; len(priority) < maxRows && i < len(lines); i++ {
			if !slices.Contains(priority, i) {
				priority = append(priority, i)
			}
		}
		slices.Sort(priority)
		result := make([]string, 0, len(priority))
		for _, index := range priority[:min(maxRows, len(priority))] {
			result = append(result, lines[index])
		}
		return strings.Join(result, "\n")
	}
	keep := map[int]struct{}{0: {}, 1: {}, selected: {}, len(lines) - 1: {}}
	for distance := 1; len(keep) < maxRows; distance++ {
		added := false
		for _, index := range []int{selected - distance, selected + distance} {
			if index >= 2 && index < len(lines)-1 {
				if _, exists := keep[index]; !exists {
					keep[index] = struct{}{}
					added = true
					if len(keep) == maxRows {
						break
					}
				}
			}
		}
		if !added || distance > len(lines) {
			break
		}
	}
	indices := make([]int, 0, len(keep))
	for index := range keep {
		indices = append(indices, index)
	}
	slices.Sort(indices)
	if len(indices) > maxRows {
		indices = indices[:maxRows]
	}
	result := make([]string, 0, len(indices))
	previous := -1
	spareRows := maxRows - len(indices)
	for _, index := range indices {
		// Omission markers must never displace the rows selected above.
		if previous >= 0 && index > previous+1 && spareRows > 0 {
			result = append(result, "…")
			spareRows--
		}
		result = append(result, lines[index])
		previous = index
	}
	return strings.Join(result, "\n")
}

// refreshViewportContent builds the entire transcript text and updates the viewport.
func (m *tuiModel) refreshViewportContent() {
	if m.input.selecting || m.input.composerSelecting {
		m.view.animateTools = false
		return
	}
	contentWidth := max(20, m.width-4)
	previousLive := m.view.liveContent
	m.refreshLiveContent(contentWidth)
	liveChanged := previousLive != m.view.liveContent
	if !m.view.cachedDirty && !m.view.transcriptDirty && m.view.cachedWidth == contentWidth &&
		m.view.cachedThemeBg == activeTheme().CardBg && len(m.entries) == m.view.cachedEntryCount && !m.trailingRoundViewChanged() && !liveChanged {
		return
	}
	viewportWidth := max(1, m.viewport.Width()-m.viewport.Style.GetHorizontalFrameSize())
	if m.viewport.LeftGutterFunc != nil {
		viewportWidth = max(1, viewportWidth-ansi.StringWidth(m.viewport.LeftGutterFunc(viewport.GutterContext{})))
	}
	// Live deltas leave the immutable historical line cache and hit ranges intact.
	if !m.view.cachedDirty && !m.view.transcriptDirty && m.view.cachedWidth == contentWidth &&
		m.view.cachedThemeBg == activeTheme().CardBg && len(m.entries) == m.view.cachedEntryCount &&
		!m.trailingRoundViewChanged() && m.view.toolReveal == nil {
		m.noteBlockWrap(m.view.liveContent, viewportWidth)
		m.viewport.SoftWrap = m.view.needsSoftWrap
		m.composeTranscriptLines()
		m.publishTranscript()
		return
	}
	animateTools := m.view.animateTools
	m.view.animateTools = false
	var projectedRound *toolRoundReveal

	// If empty state (no entries, not running), keep viewport completely empty (no central dot matrix)
	if len(m.entries) == 0 && !m.run.processing && m.run.currentStreamText == "" && m.run.currentReasoningText == "" {
		m.view.cachedBlocks = nil
		m.view.cachedEntryCount = 0
		m.view.cachedDirty = false
		m.view.dirtyEntries = nil
		m.view.transcriptDirty = false
		m.view.cachedHasTrailingRound = false
		m.view.windowedTail = false
		m.view.entryLineRanges = nil
		m.view.transcriptLines = nil
		m.view.historyLines = nil
		m.viewport.SoftWrap = false
		m.viewport.SetContent("")
		return
	}

	curThemeBg := activeTheme().CardBg
	if m.view.cachedWidth != 0 && (m.view.cachedWidth != contentWidth || m.view.cachedThemeBg != curThemeBg || len(m.entries) < m.view.cachedEntryCount) {
		m.view.toolReveal = nil
		m.view.toolRevealGeneration++
		m.view.toolRevealPending = false
		m.view.toolRevealWindowed = false
		m.view.toolRevealWindowStart = 0
		animateTools = false
	}
	rebuildEntryCache := m.view.cachedDirty || m.view.cachedWidth != contentWidth || m.view.cachedThemeBg != curThemeBg || len(m.entries) < m.view.cachedEntryCount
	if rebuildEntryCache {
		m.viewport.SoftWrap = false
		m.view.needsSoftWrap = false
		m.view.roundBlocks = nil
		m.view.cachedBlocks = make([]string, len(m.entries))
		for i, entry := range m.entries {
			if !isRoundMember(m.entries, i) {
				m.view.cachedBlocks[i] = renderEntry(entry, contentWidth)
				m.noteBlockWrap(m.view.cachedBlocks[i], viewportWidth)
			}
		}
		m.view.cachedEntryCount = len(m.entries)
		m.view.cachedWidth = contentWidth
		m.view.cachedThemeBg = curThemeBg
		m.view.cachedDirty = false
		m.view.dirtyEntries = nil
	} else {
		cachedEntryCount := m.view.cachedEntryCount
		if len(m.entries) > cachedEntryCount {
			for i := cachedEntryCount; i < len(m.entries); i++ {
				if !isRoundMember(m.entries, i) {
					m.view.cachedBlocks = append(m.view.cachedBlocks, renderEntry(m.entries[i], contentWidth))
					m.noteBlockWrap(m.view.cachedBlocks[len(m.view.cachedBlocks)-1], viewportWidth)
				} else {
					m.view.cachedBlocks = append(m.view.cachedBlocks, "")
				}
			}
			m.view.cachedEntryCount = len(m.entries)
		}
		for index := range m.view.dirtyEntries {
			if index >= cachedEntryCount || index >= len(m.entries) {
				continue
			}
			if isRoundMember(m.entries, index) {
				m.view.cachedBlocks[index] = ""
			} else {
				m.view.cachedBlocks[index] = renderEntry(m.entries[index], contentWidth)
				m.noteBlockWrap(m.view.cachedBlocks[index], viewportWidth)
			}
		}
		m.view.dirtyEntries = nil
	}

	m.view.entryLineRanges = make([]entryLineRange, 0, len(m.entries)+4)
	blocks := make([]string, 0, len(m.entries)+3)
	currentLine := 0
	pendingRule := false

	// Blocks are joined with a blank line. appendBlock owns that accounting so
	// entryLineRanges stays exact after separators are inserted.
	appendBlock := func(block string) {
		if block == "" {
			return
		}
		if len(blocks) > 0 {
			currentLine += 2 // "\n\n" separator adds 1 blank line + moves to next line
		}
		currentLine += strings.Count(block, "\n")
		blocks = append(blocks, block)
	}
	nextBlockStart := func() int {
		if len(blocks) > 0 {
			return currentLine + 2
		}
		return currentLine
	}
	// flushRule emits the pending horizontal rule in front of real content and
	// never leaves a dangling rule at the end of the transcript.
	flushRule := func() {
		if !pendingRule {
			return
		}
		pendingRule = false
		if len(blocks) == 0 {
			return
		}
		appendBlock(m.transcriptRule(contentWidth))
	}
	appendRendered := func(block string, relRanges []entryLineRange) {
		if block == "" {
			return
		}
		flushRule()
		start := nextBlockStart()
		for _, rr := range relRanges {
			m.view.entryLineRanges = append(m.view.entryLineRanges, entryLineRange{
				EntryIndex:    rr.EntryIndex,
				StartLine:     start + rr.StartLine,
				EndLine:       start + rr.EndLine,
				IsRoundHeader: rr.IsRoundHeader,
				IsRoundFooter: rr.IsRoundFooter,
			})
		}
		appendBlock(block)
	}
	trailingEnd := len(m.entries)
	for trailingEnd > 0 && m.entries[trailingEnd-1].Kind == KindQueued {
		trailingEnd--
	}

	for i := 0; i < len(m.entries); {
		if m.entries[i].Kind == KindQueued {
			// Queued turns stay pinned above the composer instead of scrolling
			// away with the transcript.
			i++
			continue
		}
		if isRoundMember(m.entries, i) {
			end := i + 1
			for end < len(m.entries) && isRoundMember(m.entries, end) {
				end++
			}
			roundSlice := m.entries[i:end]
			live := m.roundLive(i, end)
			expanded := m.roundExpanded(i, live)
			animated := expanded && live && end == trailingEnd && m.canRevealTools()

			if cached, ok := m.view.roundBlock(i, end, expanded, live, contentWidth, curThemeBg, animated); ok {
				m.noteBlockWrap(cached.block, viewportWidth)
				appendRendered(cached.block, cached.ranges)
				i = end
				continue
			}

			if expanded {
				block, relRanges := renderExpandedToolRound(roundSlice, i, live, contentWidth)
				if animated {
					r := m.view.toolReveal
					if r == nil || r.start != i {
						m.view.toolRevealGeneration++
						m.view.toolRevealPending = false
						r = &toolRoundReveal{start: i}
						m.view.toolReveal = r
					}
					animate := animateTools || len(r.queue) > 0
					for _, entry := range roundSlice {
						if entry.ToolFailed {
							animate = false
							break
						}
					}
					r.sync(block, relRanges, roundSlice, animate, time.Now())
					flushRule()
					prefix := strings.Join(blocks, "\n\n")
					r.prefixLines = nil
					if prefix != "" {
						r.prefixLines = strings.Split(prefix, "\n")
					}
					r.prefixRanges = append(r.prefixRanges[:0], m.view.entryLineRanges...)
					r.offset = nextBlockStart()
					rows, ranges := r.project()
					block, relRanges = strings.Join(rows, "\n"), ranges
					projectedRound = r
				}
				appendRendered(block, relRanges)
				if !animated {
					m.noteBlockWrap(block, viewportWidth)
					m.view.storeRoundBlock(i, end, expanded, live, contentWidth, curThemeBg, block, relRanges)
				}
			} else {
				block := renderCollapsedToolRound(roundSlice, contentWidth)
				m.noteBlockWrap(block, viewportWidth)
				if block != "" {
					ranges := []entryLineRange{{
						EntryIndex:    i,
						EndLine:       strings.Count(block, "\n"),
						IsRoundHeader: true,
					}}
					appendRendered(block, ranges)
					m.view.storeRoundBlock(i, end, expanded, live, contentWidth, curThemeBg, block, ranges)
				}
			}
			i = end
			continue
		}

		block := m.view.cachedBlocks[i]
		if block == "" {
			block = renderEntry(m.entries[i], contentWidth)
			m.view.cachedBlocks[i] = block
			m.noteBlockWrap(block, viewportWidth)
		}
		if block == "" {
			i++
			continue
		}
		// Every user turn starts a new task, so it gets its own solid rule.
		if m.entries[i].Kind == KindUser && len(blocks) > 0 {
			pendingRule = true
		}
		appendRendered(block, []entryLineRange{{
			EntryIndex: i,
			EndLine:    strings.Count(block, "\n"),
		}})
		i++
	}

	if !m.viewport.SoftWrap {
		m.noteBlockWrap(m.view.liveContent, viewportWidth)
		m.viewport.SoftWrap = m.view.needsSoftWrap
	}
	history := strings.Join(blocks, "\n\n")
	m.view.historyLines = nil
	if history != "" {
		m.view.historyLines = strings.Split(history, "\n")
	}
	m.composeTranscriptLines()
	if projectedRound != nil {
		m.publishToolReveal(len(projectedRound.queue) > 0 || m.view.toolRevealWindowed)
	} else {
		if m.view.toolReveal != nil {
			m.view.toolRevealGeneration++
			m.view.toolRevealPending = false
		}
		m.view.toolReveal = nil
		m.view.toolRevealWindowed = false
		m.view.toolRevealWindowStart = 0
		m.publishTranscript()
	}
	m.view.transcriptDirty = false
	m.view.cachedHasTrailingRound = len(m.entries) > 0 && isRoundMember(m.entries, len(m.entries)-1)
	if m.view.cachedHasTrailingRound {
		m.view.cachedTrailingRunning = m.run.processing
		m.view.cachedTrailingTextEmpty = m.run.streamTextEmpty()
	}
}

// composeTranscriptLines reuses storage and never copies historical message bytes.
func (m *tuiModel) composeTranscriptLines() {
	lines := m.view.transcriptLines[:0]
	lines = append(lines, m.view.historyLines...)
	if m.view.liveContent != "" {
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, strings.Split(m.view.liveContent, "\n")...)
	}
	m.view.transcriptLines = lines
}

// publishTranscript hands the composed transcript to the viewport. While a turn is
// live and the view follows the bottom, only the trailing screenful is measured:
// the complete document stays in transcriptLines for scrolling, selection and copy,
// and restoreTranscriptWindow puts it back before any interaction that needs
// absolute rows. A tail window always starts at total-height, so restoring to the
// bottom keeps every screen row pointing at the same document row.
func (m *tuiModel) publishTranscript() {
	lines := m.view.transcriptLines
	height := m.viewport.Height()
	live := m.run.processing || m.view.liveContent != ""
	if live && !m.view.liveForceFull && !m.awayFromBottom() && !m.input.selecting && !m.hasSelection() && !m.viewport.SoftWrap && height > 0 && len(lines) > height*2 {
		if line := m.answerLine(); line < 0 || line >= len(lines)-height {
			m.view.windowedTail = true
			m.viewport.SetContentLines(lines[len(lines)-height:])
			m.viewport.SetYOffset(0)
			return
		}
	}
	m.view.windowedTail = false
	m.viewport.SetContentLines(lines)
	m.positionTranscript()
}

// restoreTranscriptWindow replaces a tail window with the complete document. Any
// handler that maps a screen row to a document row must call it first.
func (m *tuiModel) restoreTranscriptWindow() {
	if !m.view.windowedTail && !m.view.livePartial {
		return
	}
	m.view.windowedTail = false
	if m.view.livePartial {
		// Re-render the live block from the whole message, then re-publish it with
		// the complete document.
		m.view.liveForceFull = true
		m.view.liveDirty = true
		m.view.transcriptDirty = true
		m.refreshViewportContent()
		m.view.liveForceFull = false
	} else {
		m.viewport.SetContentLines(m.view.transcriptLines)
	}
	m.positionTranscript()
}

// A trailing round's live presentation depends on task and stream state even
// when no transcript entry changed. Keep this check constant-time so stream
// deltas do not force a history scan or redraw.
func (m *tuiModel) trailingRoundViewChanged() bool {
	if !m.view.cachedHasTrailingRound {
		return false
	}
	return m.view.cachedTrailingRunning != m.run.processing ||
		m.view.cachedTrailingTextEmpty != m.run.streamTextEmpty()
}

// livePreviewUsesTail reports whether the live block may be rendered from the
// retained tail instead of the whole message. Any state that shows more than the
// bottom of the transcript falls back to the complete text.
func (m *tuiModel) livePreviewUsesTail() bool {
	if m.view.liveForceFull || m.run.planFound || !m.run.processing || m.liveAnswer() {
		return false
	}
	if m.scrolledUp || m.input.selecting || m.input.composerSelecting || m.hasSelection() {
		return false
	}
	return true
}

func (m *tuiModel) refreshLiveContent(width int) {
	if !m.view.liveDirty && width == m.view.cachedWidth {
		if m.view.liveContent != "" || m.view.workingLine != "" || m.scrolledUp ||
			(!m.run.processing && m.run.streamTextEmpty() && m.run.currentReasoningText == "" && len(m.run.subagentStreamOrder) == 0) {
			return
		}
	}
	// Keep the reserved live band stable while a mouse selection is in progress.
	// Its pending updates are rendered when the selection finishes.
	if m.input.selecting || m.input.composerSelecting || m.input.workingSelecting {
		return
	}
	// While the first screen stays put, subsequent deltas only extend the
	// canonical buffer. Restore the complete text before measuring or scrolling.
	if m.answer.held && m.liveAnswer() && m.run.processing &&
		!m.view.liveForceFull && width == m.view.cachedWidth && !m.view.transcriptDirty &&
		!m.view.cachedDirty && m.view.liveHeight == m.viewport.Height() {
		m.view.livePartial = true
		m.view.liveDirty = false
		m.view.workingLine = m.renderWorkingLine(width)
		return
	}
	m.run.ensureLiveTails()
	// While the view follows a live turn, the visible block is re-rendered from the
	// retained tail: markdown rendering costs about 7.5 MB/s, so re-rendering the
	// whole message for every delta would make long replies progressively slower.
	// The complete text is restored as soon as the view stops following or a plan
	// block appears (its layout depends on the whole message).
	tailPreview := m.livePreviewUsesTail()
	m.view.livePartial = tailPreview
	reasoningText := m.visibleStreamText(true, tailPreview)
	assistantText := m.visibleStreamText(false, tailPreview)
	var blocks []string
	m.view.liveAnswerLine = -1
	if reasoningText != "" && !m.run.reasoningLiveCollapsed {
		blocks = append(blocks, renderStreamingEntry(TranscriptEntry{
			Kind: KindReasoning, Text: reasoningText,
			ReasoningDuration: time.Since(m.run.reasoningStartTime),
			ReasoningExpanded: true, ReasoningLive: true,
		}, width))
	}
	if assistantText != "" {
		first := len(blocks)
		appendAssistant := func(text string) {
			if strings.TrimSpace(text) != "" {
				blocks = append(blocks, renderStreamingEntry(TranscriptEntry{Kind: KindAssistant, Text: text}, width))
			}
		}
		if m.run.planFound {
			stream := tuiMarkdown.SplitProposedPlanStream(m.run.currentStreamText)
			appendAssistant(stream.Before)
			plan := stream.Plan
			if tuiMarkdown.HasPlanContent(tuiMarkdown.CleanProposedPlanTags(plan)) {
				blocks = append(blocks, renderStreamingEntry(TranscriptEntry{Kind: KindPlan, Text: plan}, width))
			}
			appendAssistant(stream.After)
		} else {
			appendAssistant(assistantText)
		}
		if len(blocks) > first {
			m.view.liveAnswerLine = 0
			if first > 0 {
				m.view.liveAnswerLine = strings.Count(blocks[0], "\n") + 2
			}
		}
	}
	if m.showWorkingBand() {
		m.view.workingLine = m.renderWorkingLine(width)
	} else {
		m.view.workingLine = ""
		m.input.clearWorkingSelection()
	}
	for _, agentID := range m.run.subagentStreamOrder {
		stream := m.run.subagentStreams[agentID]
		if stream == nil || stream.tail == nil {
			continue
		}
		idx := stream.entryIndex
		if !m.validSubagentEntryIndex(idx, agentID) {
			idx = m.findSubagentEntryIndex(agentID)
		}
		if idx < 0 || !m.entries[idx].SubagentExpanded || !m.entries[idx].SubagentRunning {
			continue
		}
		blocks = append(blocks, renderLiveSubagentOutput(stream.agentName, agentID, stream.text.String(), width))
	}
	content := strings.Join(blocks, "\n\n")
	m.view.liveContent = content
	m.view.liveLines = strings.Count(content, "\n") + 1
	m.view.liveHeight = m.viewport.Height()
	m.view.liveDirty = false
}

// blockNeedsSoftWrap reports whether one rendered block has a line wider than the
// viewport, which is when the viewport's own soft wrap is required.
func blockNeedsSoftWrap(block string, width int) bool {
	if width <= 0 {
		return true
	}
	for start := 0; start < len(block); {
		relativeEnd := strings.IndexByte(block[start:], '\n')
		end := len(block)
		if relativeEnd >= 0 {
			end = start + relativeEnd
		}
		if ansi.StringWidth(block[start:end]) > width {
			return true
		}
		if relativeEnd < 0 {
			break
		}
		start = end + 1
	}
	return false
}

// noteBlockWrap records the wrap requirement of a block rendered in this pass.
// Rendered blocks are immutable, so the accumulated flag survives refreshes and
// only new or re-rendered blocks have to be measured.
func (m *tuiModel) noteBlockWrap(block string, width int) {
	if m.view.needsSoftWrap {
		return
	}
	if blockNeedsSoftWrap(block, width) {
		m.view.needsSoftWrap = true
	}
}

// transcriptRule memoizes the full-width transcript rule, which repeats for every
// user turn in the document.
func (m *tuiModel) transcriptRule(width int) string {
	if m.view.ruleLine != "" && m.view.ruleWidth == width {
		return m.view.ruleLine
	}
	m.view.ruleLine = renderTranscriptRule(width)
	m.view.ruleWidth = width
	return m.view.ruleLine
}

func (m *tuiModel) hasSelection() bool {
	return m.input.selectStartX != m.input.selectEndX || m.input.selectStartDocRow != m.input.selectEndDocRow || (m.input.selectStartY != m.input.selectEndY && m.input.selectStartDocRow == 0 && m.input.selectEndDocRow == 0)
}

func (m *tuiModel) normalizedDocSelection() (r1, c1, r2, c2 int) {
	r1 = m.input.selectStartDocRow
	c1 = m.input.selectStartX
	r2 = m.input.selectEndDocRow
	c2 = m.input.selectEndX
	if r1 == 0 && r2 == 0 && m.input.selectStartY != m.input.selectEndY {
		r1 = m.viewport.YOffset() + max(0, m.input.selectStartY)
		r2 = m.viewport.YOffset() + max(0, m.input.selectEndY)
	}
	if r1 > r2 || (r1 == r2 && c1 > c2) {
		r1, r2 = r2, r1
		c1, c2 = c2, c1
	}
	return r1, c1, r2, c2
}

func (m *tuiModel) normalizedSelection() (r1, c1, r2, c2 int) {
	r1 = m.input.selectStartY
	c1 = m.input.selectStartX
	r2 = m.input.selectEndY
	c2 = m.input.selectEndX
	if r1 > r2 || (r1 == r2 && c1 > c2) {
		r1, r2 = r2, r1
		c1, c2 = c2, c1
	}
	return r1, c1, r2, c2
}

func (m *tuiModel) viewportAllLines() []string {
	if m.view.transcriptLines != nil {
		return m.view.transcriptLines
	}
	totalLines := m.viewport.TotalLineCount()
	if totalLines <= 0 {
		return nil
	}
	vpCopy := m.viewport
	vpCopy.SetHeight(totalLines)
	vpCopy.SetYOffset(0)
	return strings.Split(vpCopy.View(), "\n")
}

func (m *tuiModel) extractSelectedText() string {
	if !m.hasSelection() {
		return ""
	}
	r1, c1, r2, c2 := m.normalizedDocSelection()
	lines := m.viewportAllLines()
	if len(lines) == 0 {
		lines = strings.Split(m.viewport.View(), "\n")
		r1, c1, r2, c2 = m.normalizedSelection()
	}
	var selectedLines []string

	for r := r1; r <= r2 && r < len(lines); r++ {
		if r < 0 {
			continue
		}
		rawLine := lines[r]
		lineWidth := ansi.StringWidth(rawLine)
		if lineWidth == 0 {
			if r1 < r2 {
				selectedLines = append(selectedLines, "")
			}
			continue
		}

		startCol := 0
		endCol := lineWidth

		if r == r1 && r == r2 {
			startCol = max(0, min(c1, lineWidth))
			endCol = max(0, min(c2, lineWidth))
		} else if r == r1 {
			startCol = max(0, min(c1, lineWidth))
		} else if r == r2 {
			endCol = max(0, min(c2, lineWidth))
		}

		if startCol < endCol {
			selPiece := ansi.Strip(ansi.Cut(rawLine, startCol, endCol))
			selectedLines = append(selectedLines, strings.TrimRight(selPiece, " "))
		} else if r > r1 && r < r2 {
			selectedLines = append(selectedLines, "")
		}
	}
	return strings.Join(selectedLines, "\n")
}

func selectionHighlightStyle() lipgloss.Style {
	return lipgloss.NewStyle().
		Background(lipgloss.Color(activeTheme().SelectBg)).
		Foreground(lipgloss.Color(activeTheme().SelectFg))
}

func highlightLineColumns(rawLine string, c1, c2 int, styleSel lipgloss.Style) string {
	lineWidth := ansi.StringWidth(rawLine)
	if lineWidth == 0 {
		return rawLine
	}
	startCol := max(0, min(c1, lineWidth))
	endCol := max(0, min(c2, lineWidth))
	if startCol >= endCol {
		return rawLine
	}
	prefix := ansi.Cut(rawLine, 0, startCol)
	selText := ansi.Strip(ansi.Cut(rawLine, startCol, endCol))
	suffix := ansi.Cut(rawLine, endCol, lineWidth)
	return prefix + styleSel.Render(selText) + suffix
}

func (m *tuiModel) showWorkingBand() bool { return m.run.processing || m.usage.compacting }

func (m *tuiModel) renderWorkingLine(width int) string {
	if m.usage.compacting {
		var elapsed time.Duration
		if !m.usage.compactionStartedAt.IsZero() {
			elapsed = time.Since(m.usage.compactionStartedAt)
		}
		interruptible := m.run.processing && m.run.runningExecution != "" && !m.run.compactInFlight
		return renderCompactionLine(width, elapsed, interruptible)
	}
	elapsed := time.Since(m.run.taskStartedAt)
	summary := m.subagentsStatusSummary()
	available := width - ansi.StringWidth(formatDuration(elapsed)) - ansi.StringWidth("•  ( • Esc interrupt)")
	if summary != "" {
		available -= ansi.StringWidth(" · " + summary)
	}
	return renderWorkingAction(elapsed, m.workingLabel(available), summary)
}

func (m *tuiModel) currentWorkingLine(width int) string {
	if !m.showWorkingBand() {
		return ""
	}
	if m.view.workingLine != "" {
		return m.view.workingLine
	}
	return m.renderWorkingLine(width)
}

// renderWorkingBand pins the working indicator with one blank spacer row above it
// so it stays visually separated from the transcript and keeps its own copyable
// row separate from the composer gap below.
func (m *tuiModel) renderWorkingBand(width int) string {
	line := m.currentWorkingLine(width)
	if line == "" {
		return ""
	}
	if m.input.workingSelectStartX != m.input.workingSelectEndX {
		c1 := min(m.input.workingSelectStartX, m.input.workingSelectEndX)
		c2 := max(m.input.workingSelectStartX, m.input.workingSelectEndX)
		line = highlightLineColumns(line, c1, c2, selectionHighlightStyle())
	}
	return "\n" + line
}

func (m *tuiModel) workingStatusRow(contentWidth int) int {
	if !m.showWorkingBand() {
		return -1
	}
	_, composerY := composerOffsetFromSections(m.composerPrefixSections(contentWidth))
	return composerY - 3
}

func (m *tuiModel) renderViewportWithSelection() string {
	viewStr := m.viewport.View()
	if !m.hasSelection() {
		return viewStr
	}

	docR1, c1, docR2, c2 := m.normalizedDocSelection()
	lines := strings.Split(viewStr, "\n")
	styleSel := selectionHighlightStyle()

	yOffset := m.viewport.YOffset()

	for r := 0; r < len(lines); r++ {
		docR := yOffset + r
		if docR < docR1 || docR > docR2 {
			continue
		}
		rawLine := lines[r]
		lineWidth := ansi.StringWidth(rawLine)
		if lineWidth == 0 {
			continue
		}

		startCol := 0
		endCol := lineWidth

		if docR == docR1 && docR == docR2 {
			startCol = c1
			endCol = c2
		} else if docR == docR1 {
			startCol = c1
		} else if docR == docR2 {
			endCol = c2
		}

		lines[r] = highlightLineColumns(rawLine, startCol, endCol, styleSel)
	}

	return strings.Join(lines, "\n")
}

// View implements tea.Model and renders the complete screen frame.
func (m *tuiModel) View() tea.View {
	if m.connectionScreen != nil {
		return m.connectionScreen.View()
	}
	if m.width > 0 && m.height > 0 && (m.width < 24 || m.height < 10) {
		width := max(1, m.width)
		message := ansi.Truncate("Terminal too small; resize to continue", width, "…")
		return tea.NewView(message)
	}
	contentWidth := max(20, m.width-4)
	if m.view.liveDirty {
		m.refreshViewportContent()
	}

	sections := m.composerPrefixSections(contentWidth)
	cursorX, cursorY := composerOffsetFromSections(sections)

	// 5. Composer
	composerView := m.input.composer.View()
	// SetWidth and programmatic SetValue can leave the textarea viewport at its
	// old offset until the next key event. Populate its lines before asking the
	// public height setter to bring the insertion point back into view.
	if cursor := m.input.composer.Cursor(); cursor != nil && (cursor.Y < 0 || cursor.Y >= m.input.composer.Height()) {
		m.input.composer.SetHeight(m.input.composer.Height())
		composerView = m.input.composer.View()
	}
	sections = append(sections, renderComposerBand(composerView, contentWidth))

	// 6. Footer
	sections = append(sections, renderFooter(m, contentWidth))

	content := strings.Join(sections, "\n")

	view := tea.NewView(content)
	view.AltScreen = true
	view.MouseMode = tea.MouseModeCellMotion
	if m.composerOwnsKeyboard() {
		if cursor := m.input.composer.Cursor(); cursor != nil {
			cursor.X += cursorX
			cursor.Y += cursorY
			if cursor.X >= 0 && cursor.Y >= 0 && cursor.X < m.width && cursor.Y < m.height {
				view.Cursor = cursor
			}
		}
	}
	return view
}

// composerPrefixSections is shared by frame rendering and pointer hit testing,
// so overlays, queued turns and reserved gaps have one coordinate definition.
func (m *tuiModel) composerPrefixSections(contentWidth int) []string {
	var sections []string

	// 1. Viewport (Transcript / Empty State) with mouse selection overlay
	sections = append(sections, m.renderViewportWithSelection())

	// 2b. Pinned queue band: waiting turns never scroll away with the transcript.
	if band := renderQueuedBand(m, contentWidth); band != "" {
		sections = append(sections, band)
	}

	// Keep permanent gaps above and below the review. Changing the hint must
	// never move the review choices or the composer.
	copyFeedbackActive := m.input.copyFeedback != "" && time.Now().Before(m.input.copyFeedbackExpiresAt)
	planReviewGap := m.activePlanReview != nil
	gapLine := ""
	if copyFeedbackActive {
		color := activeTheme().AccentBlue
		if m.input.copyFeedbackError {
			color = activeTheme().WarningAmber
		}
		styled := lipgloss.NewStyle().Foreground(lipgloss.Color(color)).Render(m.input.copyFeedback)
		leftPad := max(0, contentWidth-lipgloss.Width(styled))
		gapLine = strings.Repeat(" ", leftPad) + styled
	} else if m.awayFromBottom() {
		gapLine = renderScrollPill(m, contentWidth)
	} else if m.hasPausedTask() && !m.run.processing && !m.autoRetrying() {
		gapLine = renderPausedBanner(contentWidth)
	}
	if planReviewGap {
		sections = append(sections, gapLine)
	}

	// 3. The one overlay that owns the screen (modal, task card or autocomplete).
	if overlay, _ := m.overlaySection(contentWidth); overlay != "" {
		sections = append(sections, overlay)
	}

	// 3b. Pinned working status band: anchored below overlays with 1 blank line above + 1 status line.
	if working := m.renderWorkingBand(contentWidth); working != "" {
		sections = append(sections, working)
	}

	// 4. Composer gap (shared with copy feedback, scroll pill, paused task banner, or blank line)
	if planReviewGap {
		sections = append(sections, "")
	} else {
		sections = append(sections, gapLine)
	}

	return sections
}

// The composer band adds one top rule row and one left padding column.
func composerOffsetFromSections(sections []string) (x, y int) {
	y = 1
	for _, section := range sections {
		y += strings.Count(section, "\n") + 1
	}
	return 1, y
}

func (m *tuiModel) composerOwnsKeyboard() bool {
	if m.modals.active() != modalNone || m.run.discardInFlight || m.activeCardKind() == cardEffort || m.activeCardKind() == cardOrchestrator {
		return false
	}
	if m.activeCardKind() == cardQuestion {
		q := m.activeQuestion
		if q.Submitting {
			return false
		}
		if m.input.composer.Value() == "" {
			if draft := q.currentDraft(); draft != nil && (draft.NotesOpen || draft.Selected == len(q.Request.Questions[q.CurrentIndex].Options)) {
				return false
			}
		}
	}
	return true
}

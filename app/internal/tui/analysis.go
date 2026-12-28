package tui

import (
	"context"
	"errors"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/afterlune/lune/app/extensions/workflow/analysis"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/terminaltext"
)

type analysisReturn struct {
	target, text, title                         string
	draft                                       core.SessionSettings
	mode, planPermission, pendingPlanPermission core.PermissionMode
	planning                                    bool
}

type analysisStartedMsg struct {
	bindingGeneration uint64
	pending           *pendingSubmission
	target            core.Session
	err               error
}

func (m *tuiModel) startAnalysis(kind, arg string) (tea.Model, tea.Cmd) {
	if m.client == nil || m.run.submissionsInFlight != 0 || m.run.streamOffline {
		return m, nil
	}
	a := analysis.Request{Kind: kind, SourceSessionID: m.sessionID}
	command := "/review"
	if kind == "review" {
		a.Path = arg
		if m.sessionID == "" {
			draft, err := m.draftSettings()
			if err != nil {
				m.addSystemEntry(err.Error())
				return m, nil
			}
			a.Draft = draft
		}
	} else {
		a.SourceExecutionID = arg
		command = "/diagnose"
	}
	p := &pendingSubmission{Source: a.Owner(m.client), Text: strings.TrimSpace(command + " " + arg), Digest: a.Digest()}
	if err := m.stageSubmission(p); err != nil {
		m.addSystemEntry("Could not save analysis request: " + err.Error())
		return m, nil
	}
	a.SubmissionID = p.ID
	service := analysis.Service{Core: m.client, Commands: m.commands, Limit: m.permissionMode}
	ctx, generation := m.boundContext, m.bindingGeneration
	m.run.submissionsInFlight++
	return m, func() tea.Msg {
		defer p.release()
		session, err := service.Start(ctx, a)
		return analysisStartedMsg{bindingGeneration: generation, target: session, pending: p, err: err}
	}
}

func (m *tuiModel) analysisStarted(msg analysisStartedMsg) (tea.Model, tea.Cmd) {
	if !m.matchesBinding(msg.bindingGeneration) {
		return m, nil
	}
	m.run.submissionsInFlight = max(0, m.run.submissionsInFlight-1)
	if msg.err != nil {
		if msg.pending != nil && m.input.composer.Value() == "" && !errors.Is(msg.err, context.Canceled) {
			m.input.composer.SetValue(msg.pending.Text)
			msg.pending.acknowledged()
		}
		m.addSystemEntry("Could not start analysis: " + terminaltext.Sanitize(msg.err.Error()))
		return m, nil
	}
	if msg.target.ID == "" {
		msg.pending.acknowledged()
		m.addSystemEntry("No text changes to review. Git-ignored and binary files are excluded.")
		return m, nil
	}
	back := &analysisReturn{target: msg.target.ID, text: m.input.composer.Value(), title: m.pendingTitle, mode: m.permissionMode, planPermission: m.planPermission, pendingPlanPermission: m.pendingPlanPermission, planning: m.planMode}
	if m.sessionID == "" {
		back.draft, _ = m.draftSettings()
	}
	if err := m.bindSessionRuntime(context.Background(), msg.target.ID); err != nil {
		m.addSystemEntry("Analysis accepted in " + msg.target.ID + " but could not open it: " + err.Error())
		return m, nil
	}
	msg.pending.acknowledged()
	m.analysisReturn = back
	m.planMode = false
	m.pendingTitle = ""
	m.input.composer.Reset()
	message := "Independent read-only analysis · /back to return without executing"
	if msg.target.Analysis.SourceSessionID != "" {
		message += " · /apply to send the verified report for execution"
	}
	m.addSystemEntry(message)
	return m, m.subscribeRuntimeEvents()
}

func (m *tuiModel) returnFromAnalysis() (tea.Model, tea.Cmd) {
	if m.client == nil {
		return m, nil
	}
	s, err := m.client.SessionMetadata(context.Background(), m.sessionID)
	if err != nil || s.Analysis == nil {
		m.addSystemEntry("Open a review or diagnosis first.")
		return m, nil
	}
	var cmd tea.Cmd
	if source := s.Analysis.SourceSessionID; source != "" {
		if err := m.bindSessionRuntime(context.Background(), source); err != nil {
			m.addSystemEntry("Source unavailable: " + err.Error())
			return m, nil
		}
		cmd = m.subscribeRuntimeEvents()
	} else {
		m.startDraftSession()
		if m.sessionID != "" {
			return m, nil
		}
	}
	m.input.composer.Reset()
	m.planMode = false
	if b := m.analysisReturn; b != nil && b.target == s.ID {
		if m.sessionID == "" {
			_ = m.adoptSettings(b.draft)
			m.pendingTitle = b.title
			m.permissionMode, m.planPermission = b.mode, b.planPermission
			m.pendingPermission = core.PermissionMode(b.draft.PermissionMode)
			m.pendingPlanPermission = b.pendingPlanPermission
		}
		m.input.composer.SetValue(b.text)
		m.planMode = b.planning
	}
	m.analysisReturn = nil
	m.updateLayout()
	return m, cmd
}

type analysisAppliedMsg struct {
	generation uint64
	pending    *pendingSubmission
	submission core.TurnSubmission
	err        error
}

func (m *tuiModel) applyAnalysis() (tea.Model, tea.Cmd) {
	if m.client == nil || m.run.streamOffline || m.taskBusy() {
		return m, nil
	}
	saved, err := m.client.SessionMetadata(m.boundContext, m.sessionID)
	if err != nil || saved.Analysis == nil || saved.Analysis.SourceSessionID == "" {
		m.addSystemEntry("No source session to receive a report.")
		return m, nil
	}
	a := saved.Analysis
	p := &pendingSubmission{Source: a.SourceSessionID, Origin: saved.ID, Text: "/apply", Digest: analysis.ApplyDigest(saved.ID, *a)}
	if err := m.stageSubmission(p); err != nil {
		m.addSystemEntry(err.Error())
		return m, nil
	}
	service := analysis.Service{Core: m.client, Commands: m.commands, Limit: m.launchLimit}
	ctx, generation := m.boundContext, m.bindingGeneration
	m.run.submissionsInFlight++
	return m, func() tea.Msg {
		defer p.release()
		sub, err := service.Apply(ctx, saved.ID, p.ID)
		return analysisAppliedMsg{generation, p, sub, err}
	}
}

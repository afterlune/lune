package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/afterlune/lune/app/adapters/storage/sqlite/session"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
)

// One row per execution and actual model. Unknown measurements stay null.
// Prefix retention is a count of serialized input comparisons, not cache hits.
type replayRow struct {
	Turn                   int      `json:"turn"`
	Model                  string   `json:"model"`
	Provider               string   `json:"provider"`
	Effort                 string   `json:"effort,omitempty"`
	Requests               int      `json:"requests"`
	Failures               int      `json:"failures"`
	Phase                  string   `json:"phase"`
	Input                  *int64   `json:"input"`
	Output                 *int64   `json:"output"`
	Reasoning              *int64   `json:"reasoning"`
	Hit                    *int64   `json:"hit"`
	Miss                   *int64   `json:"miss"`
	HitRate                *float64 `json:"hitRate"`
	TTFTMedianMs           *float64 `json:"ttftMedianMs"`
	RequestMs              *int64   `json:"requestMs"`
	GenerationTokensPerSec *float64 `json:"generationTokensPerSec"`
	Compared               int      `json:"compared"`
	Stable                 int      `json:"stable"`
	Continued              int      `json:"continued"`
	PreviousInput          int64    `json:"previousInput"`
	ComparableHits         int64    `json:"comparableHits"`
	ReuseEstimate          *float64 `json:"reuseEstimate"`
	Tools                  *int     `json:"tools"`
	RepeatedReads          *int     `json:"repeatedReads"`
	ChangedReads           *int     `json:"changedReads"`
	ToolBytes              *int     `json:"toolBytes"`
	records                []core.UsageRecord
}

func (r *replayRow) measure() {
	var input, output, reason, hit, ms int64
	var tokens float64
	var first []int64
	measured, cached := true, true
	for _, a := range r.records {
		r.Requests++
		if a.Failed {
			r.Failures++
		}
		if !a.Available || a.EstimatedInputTokens != 0 {
			measured = false
		}
		input += a.Usage.InputTokens
		output += a.Usage.OutputTokens
		reason += a.Usage.OutputTokensDetails.ReasoningTokens
		if c, why := measuredCache(a); why == "" {
			hit += c.hit
		} else {
			cached = false
		}
		t := a.Timing
		if t.RequestDurationMs > 0 {
			if r.RequestMs == nil {
				r.RequestMs = new(int64)
			}
			*r.RequestMs += t.RequestDurationMs
		}
		if t.TTFTMs != nil {
			first = append(first, *t.TTFTMs)
		}
		if t.GenerationDurationMs > 0 && t.GenerationTokens > 0 && !t.Estimated {
			ms += t.GenerationDurationMs
			tokens += t.GenerationTokens
		}
		p := a.Prefix
		if p.Compared && !p.Limited {
			r.Compared++
			if p.CommonItems == p.PreviousItems {
				r.Stable++
			}
		}
		if p.Continued {
			r.Continued++
		}
	}
	if measured {
		r.Input = &input
		r.Output = &output
		r.Reasoning = &reason
	}
	if cached && measured {
		miss := input - hit
		r.Hit = &hit
		r.Miss = &miss
		r.HitRate = new(float64(hit) / float64(input))
	}
	if r.PreviousInput > 0 {
		r.ReuseEstimate = new(float64(r.ComparableHits) / float64(r.PreviousInput))
	}
	if len(first) > 0 {
		slices.Sort(first)
		r.TTFTMedianMs = new(float64(first[(len(first)-1)/2]+first[len(first)/2]) / 2)
	}
	if ms > 0 {
		r.GenerationTokensPerSec = new(tokens * 1000 / float64(ms))
	}
}

func replayRows(s core.Session, records []core.UsageRecord) ([]*replayRow, error) {
	if len(records) != s.SessionUsage.Requests {
		return nil, errors.New("incomplete usage journal")
	}
	turns := map[string]int{}
	type key struct{ exec, model, provider, agent, phase string }
	groups := map[key]*replayRow{}
	var rows []*replayRow
	owners := map[string]*replayRow{}
	for i, a := range records {
		if a.ExecutionID == "" || a.Request != i+1 {
			return nil, errors.New("inconsistent request sequence")
		}
		if turns[a.ExecutionID] == 0 {
			turns[a.ExecutionID] = len(turns) + 1
		}
		phase := "main"
		if a.Purpose == core.UsagePurposeCompaction {
			phase = "summary"
		} else if a.AgentID != "lead" && a.AgentID != "" || a.Purpose != "" && a.Purpose != core.UsagePurposeMain {
			phase = "auxiliary"
		}
		k := key{a.ExecutionID, a.Model, a.Provider, a.AgentID, phase}
		r := groups[k]
		if r == nil {
			r = &replayRow{Phase: phase, Turn: turns[a.ExecutionID], Model: a.Model, Provider: displayProvider(a.Provider), Effort: a.ReasoningEffort}
			rows = append(rows, r)
			groups[k] = r
			if phase == "main" {
				if _, exists := owners[a.ExecutionID]; exists {
					owners[a.ExecutionID] = nil
				} else {
					owners[a.ExecutionID] = r
				}
			}
		}
		r.records = append(r.records, a)
		if i > 0 && a.Prefix.Compared && !a.Prefix.Limited && a.Prefix.CommonItems == a.Prefix.PreviousItems && a.RequestAttempt <= 1 {
			prev := records[i-1]
			c, why := measuredCache(a)
			if why == "" && prev.RequestAttempt <= 1 && prev.Available && prev.EstimatedInputTokens == 0 && prev.Provider == a.Provider && prev.Model == a.Model && prev.AgentID == a.AgentID && a.Purpose == core.UsagePurposeMain && prev.Purpose == a.Purpose && !prev.Failed {
				r.PreviousInput += prev.Usage.InputTokens
				r.ComparableHits += min(c.hit, prev.Usage.InputTokens)
			}
		}
	}
	for _, r := range rows {
		r.measure()
	}
	entries, err := s.Timeline()
	if err != nil {
		return nil, err
	}
	reads := make(readHistory)
	calls := map[string]model.InputFunctionCall{}
	for _, entry := range entries {
		r := owners[entry.ExecutionID]
		if r == nil {
			continue
		}
		if r.Tools == nil {
			r.Tools = new(int)
			r.RepeatedReads = new(int)
			r.ChangedReads = new(int)
			r.ToolBytes = new(int)
		}
		item, err := model.DecodeInputItem(entry.Item)
		if err != nil {
			continue
		}
		switch v := item.(type) {
		case model.InputFunctionCall:
			*r.Tools++
			if v.Name == "read_file" {
				calls[entry.ID] = v
			}
		case model.InputFunctionCallOutput:
			if call, ok := calls[entry.CallEntryID]; ok {
				delete(calls, entry.CallEntryID)
				v.Outcome = entry.Outcome
				_, repeated, changed := reads.observe(call, v)
				if repeated {
					*r.RepeatedReads++
				}
				if changed {
					*r.ChangedReads++
				}
			}
			if v.Output.Text != nil {
				*r.ToolBytes += len(*v.Output.Text)
			}
		}
	}
	return rows, nil
}
func replayCLI(args []string, out io.Writer) error {
	f := flag.NewFlagSet("replay", flag.ContinueOnError)
	db := f.String("db", "", "read-only workspace database")
	id := f.String("session", "", "session ID or unique prefix")
	exec := f.String("execution", "", "exact execution ID")
	name := f.String("model", "", "actual model name")
	turn := f.Int("turn", 0, "one-based turn number, zero for all")
	file := f.String("out", "", "new anonymous JSON report, defaults to stdout")
	if err := f.Parse(args); err != nil {
		return err
	}
	if *db == "" || *id == "" || *turn < 0 || *turn != 0 && *exec != "" || f.NArg() != 0 {
		return errors.New("usage: replay --db PATH --session ID [--turn N | --execution ID] [--model MODEL] [--out PATH]")
	}
	var report benchmarkReport
	report.Version = reportVersion
	report.Suite = "replay"
	err := session.ReadReplay(context.Background(), *db, *id, func(raw, journal json.RawMessage) error {
		var s core.Session
		var records []core.UsageRecord
		if json.Unmarshal(raw, &s) != nil || json.Unmarshal(journal, &records) != nil {
			return errors.New("invalid session evidence")
		}
		rows, err := replayRows(s, records)
		if err != nil {
			return err
		}
		for _, r := range rows {
			if *turn != 0 && r.Turn != *turn || *name != "" && r.Model != *name || *exec != "" && r.records[0].ExecutionID != *exec {
				continue
			}
			report.Rows = append(report.Rows, r)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(report.Rows) == 0 {
		return errors.New("no matching recorded requests")
	}
	if *file != "" {
		w, err := os.OpenFile(*file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		defer w.Close()
		out = w
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(struct {
		Version int          `json:"version"`
		Suite   string       `json:"suite"`
		Rows    []*replayRow `json:"rows"`
	}{report.Version, report.Suite, report.Rows})
}

func compareReplays(a, b benchmarkReport, w io.Writer) error {
	if len(a.Rows) == 0 || len(a.Rows) != len(b.Rows) {
		return errors.New("select corresponding turns before comparing")
	}
	fmt.Fprintln(w, "Observed only. Token units depend on provider. No quality ranking.")
	for i, r := range a.Rows {
		other := b.Rows[i]
		if r == nil || other == nil || r.Turn != other.Turn || r.Phase != other.Phase {
			return errors.New("turn mismatch")
		}
		for j, x := range []*replayRow{r, other} {
			row, _ := json.Marshal(x)
			fmt.Fprintf(w, "%s %s\n", []string{"baseline", "candidate"}[j], strings.TrimSpace(string(row)))
		}
	}
	return nil
}

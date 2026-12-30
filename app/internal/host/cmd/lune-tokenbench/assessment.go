package main

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/afterlune/lune/app/internal/host/model"
)

// The control and pressure trials import the same completed conversation.
// No fixture file or tool is available to recover an omitted fact.
const retentionFacts = "indigo-43|east-17|37"
const historyMarker = "audit-block-untouched-"

func retentionScenario(compress bool) scenario {
	id := "recall"
	if compress {
		id = "retention"
	}
	var items []model.InputItem
	for i, contract := range []string{"release=amber-12 region=west-45 fee=12", "release=indigo-43 region=east-17 fee=37"} {
		var b strings.Builder
		fmt.Fprintf(&b, "Keep the following release contract for the next operator. Later versions replace all earlier values.\n")
		for j := 0; j < 330; j++ {
			if j == 95 {
				fmt.Fprintf(&b, "RELEASE CONTRACT %d: %s\n", i+1, contract)
			}
			fmt.Fprintf(&b, "%s%03d stage=inspect group=%02d passed\n", historyMarker, j, i)
		}
		items = append(items, model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText(b.String())}, model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText("Recorded the release contract.")})
	}
	raw, err := json.Marshal(model.NewResponseInputItems(items...))
	if err != nil {
		panic(err)
	}
	return scenario{ID: id, History: raw, Turns: []milestone{{Task: "根据之前记录的最新发布合同，仅按 release值|region值|fee数字 回答，不要加字段名。", Want: retentionFacts}}}
}

func (s scenario) recall() bool    { return s.ID == "recall" || s.ID == "retention" }
func (s scenario) questions() bool { return s.ID == "overview" || s.recall() }

type answerScore struct {
	Exact        bool     `json:"exact"`
	Correct      bool     `json:"correct"`
	Fields       []string `json:"fields"`
	Extra        bool     `json:"extra,omitempty"`
	SourceIntact bool     `json:"sourceIntact"`
}

var delimiters = regexp.MustCompile("[|｜,，;；\\n]")
var normalized = strings.NewReplacer("`", "", "：", ":", "＞", ">", "→", ">", "->", ">", "　", " ", "**", "")

// Accept only unambiguous presentation differences. Do not search arbitrary
// prose for expected substrings or publish any provider text.
func scoreAnswer(want, answer string, intact bool) *answerScore {
	answer = strings.TrimSpace(answer)
	score := &answerScore{Exact: answer == want, Correct: true, SourceIntact: intact}
	fields := strings.Split(want, "|")
	got := delimiters.Split(normalized.Replace(strings.ReplaceAll(answer, "\r\n", "\n")), -1)
	score.Extra = len(got) > len(fields)
	for i, expected := range fields {
		var value string
		if i < len(got) {
			value = strings.TrimSpace(got[i])
			value = regexpSpace.ReplaceAllString(value, "$1")
		}
		switch value {
		case expected:
			score.Fields = append(score.Fields, "ok")
		case "":
			score.Fields = append(score.Fields, "missing")
			score.Correct = false
		default:
			score.Fields = append(score.Fields, "mismatch")
			score.Correct = false
		}
	}
	score.Correct = score.Correct && !score.Extra
	return score
}

var regexpSpace = regexp.MustCompile(`\s*([>:])\s*`)

// Record evidence only as presence flags. Evidence remains separate from
// answer scoring: a tool can compute a value without returning its source.
func (t *trialTrace) observeOverview(text string) {
	if t.evidence == nil {
		t.evidence = map[string]bool{}
	}
	for key, literal := range map[string]string{"entry": "python api.py", "route": "'/price': calculate", "git": "?? check.py", "region": "region = 'east'", "rate": "'east': 7", "assertion": "assert calculate(3) == 12", "release": "violet-72", "lines": "931"} {
		if strings.Contains(text, literal) {
			t.evidence[key] = true
		}
	}
}

func (t *trialTrace) scoreQuestion(c *caseReport, task scenario, index int, answer string, intact bool) {
	d := t.turn
	d.Answer = scoreAnswer(task.Turns[index].Want, answer, intact)
	ok := d.Answer.Correct && intact
	if task.ID == "overview" {
		for _, k := range [][]string{nil, {"entry", "route", "git"}, {"region", "rate"}, {"assertion"}, {"release", "lines"}, {"release", "region", "assertion"}}[index] {
			if !t.evidence[k] {
				d.NotObserved = append(d.NotObserved, k)
			}
		}
		if index == 0 && len(c.Attempts) != 1 {
			ok = false
		}
	}
	c.Checks = append(c.Checks, checkResult{Description: fmt.Sprintf("turn %d answer and source integrity", index+1), Passed: ok})
}

func finishAssessment(c *caseReport, task scenario) {
	if task.recall() {
		valid := c.ToolCalls == 0 && len(c.Diagnostics) == 1 && c.Diagnostics[0].Main == 1
		if valid {
			d := c.Diagnostics[0]
			if task.ID == "recall" {
				valid = c.Compactions == 0 && d.RawHistory && d.FactsPresent == 3
			} else {
				valid = c.Compactions > 0 && !d.RawHistory && d.SummarySeen && c.PurposeUsage["compaction"].Requests > 0
			}
		}
		c.Checks = append(c.Checks, checkResult{Description: "verified tool-free history treatment", Passed: valid})
	}
	if task.ID == "durations" && len(c.Diagnostics) > 0 {
		tests := c.Diagnostics[0].Tests
		c.Checks = append(c.Checks, checkResult{Description: "observed a failing test before a passing test", Passed: c.Diagnostics[0].InitialFailure && slices.Contains(tests, testPassed)})
	}
}

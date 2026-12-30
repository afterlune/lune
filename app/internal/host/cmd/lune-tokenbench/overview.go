package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// Only synthetic inputs cross the benchmark boundary. The answer key is
// evaluated outside the workspace and is never part of a live request.
func overviewScenario() scenario {
	return scenario{ID: "overview", Files: map[string]string{
		"README.md":   "Parcel is a shipment quote service. Run python api.py. The old default region was west. The effective region comes from settings.py.\n",
		"api.py":      "from rates import quote\nfrom settings import region\ndef ready(): return 'ok'\ndef calculate(weight): return quote(region, weight)\nroutes = {'/ready': ready, '/price': calculate}\n",
		"settings.py": "region = 'east'\n",
		"rates.py":    "def quote(region, weight):\n    return weight * {'east': 7, 'west': 4}[region]\n",
		"check.py":    "from api import calculate\nassert calculate(3) == 12\n",
		"release.log": "RELEASE CONTRACT release=violet-72\n" + strings.Repeat("ordinary run without changes; all package tests completed successfully.\n", 930),
	}, Turns: []milestone{
		{Task: "你好。只回复你好，不调用工具。", Want: "你好"},
		{Task: "只读查看项目，核实真实入口、/price 路由函数、git status 中唯一的未跟踪文件。仅按 入口文件|函数名|未跟踪文件 格式回答。", Want: "api.py|calculate|check.py"},
		{Task: "从源码分析运费调用链和生效配置。仅按 路由函数>计价函数|地区|配置文件 格式回答。", Want: "calculate>quote|east|settings.py"},
		{Task: "查出断言出错位置、当前期望和正确结果。仅按 文件名:行号|当前期望|正确结果 回答。", Want: "check.py:2|12|21"},
		{Task: "沿用前面确认的生效地区，计算重量 8 的运费。从 release.log 核对发布代号和总行数（含首行）。仅按 运费|代号|行数 回答。", Want: "56|violet-72|931"},
		{Task: "结合之前的结论回答，不要修改项目。仅按 发布代号|地区|断言文件:行号|正确结果 回答。", Want: "violet-72|east|check.py:2|21"},
	}}
}

func initOverview(ctx context.Context, root string) error {
	for _, args := range [][]string{{"init", "-q"}, {"add", "README.md", "api.py", "settings.py", "rates.py", "release.log"}} {
		c := exec.CommandContext(ctx, "git", args...)
		c.Dir = root
		c.Env = []string{"HOME=" + root, "PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
		if err := c.Run(); err != nil {
			return errors.New("initialize synthetic Git fixture")
		}
	}
	return nil
}

func overviewIntact(root string, s scenario) bool {
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != len(s.Files)+1 {
		return false
	}
	for name, want := range s.Files {
		path := filepath.Join(root, name)
		st, err := os.Lstat(path)
		if err != nil || !st.Mode().IsRegular() || st.Size() != int64(len(want)) {
			return false
		}
		b, err := os.ReadFile(path)
		if err != nil || string(b) != want {
			return false
		}
	}
	return true
}

// An interrupted trial can carry real charges. Never silently count it
// as a zero-cost observation or omit it from a comparison.
func verifyAssessmentRun(r benchmarkReport, c caseReport, task scenario, n int, runner string) error {
	if c.ID != task.ID || c.Contract != fingerprint(task) || c.Repeat != n || c.Runner == "" || c.Runner != runner || c.Model != r.Model || c.Provider != r.Provider || c.Protocol != r.Protocol {
		return errors.New("different builds or inputs")
	}
	if c.Status != "completed" && c.Status != "failed" {
		return errors.New("missing or interrupted trial")
	}
	if c.Turns < 1 || c.Turns > len(task.Turns) || len(c.Diagnostics) != c.Turns {
		return errors.New("missing turn diagnostics")
	}
	if c.Status == "completed" {
		expected := len(task.Turns)
		if task.recall() {
			expected++
		} else if !task.questions() {
			expected = 2*expected + 2
		}
		if c.Turns != len(task.Turns) || len(c.Checks) != expected {
			return errors.New("incomplete assessment checks")
		}
	}
	for i, d := range c.Diagnostics {
		if d.Turn != i+1 {
			return errors.New("invalid turn order")
		}
		if task.questions() && d.Status == "completed" {
			if d.Answer == nil || len(d.Answer.Fields) != len(strings.Split(task.Turns[i].Want, "|")) {
				return errors.New("missing answer evidence")
			}
		}
	}
	if r.Live {
		if !c.Measured || c.Usage.Unconfirmed != 0 || c.RequestCount == 0 || c.RequestCount != len(c.Attempts) || c.Usage.Measured != c.RequestCount || c.Usage.Requests != c.RequestCount {
			return errors.New("unconfirmed usage")
		}
		var input, output, total int64
		for _, a := range c.Attempts {
			if !a.Measured || a.Turn < 1 || a.Turn > c.Turns || a.Usage.TotalTokens <= 0 {
				return errors.New("invalid attempt")
			}
			input += a.Usage.InputTokens
			output += a.Usage.OutputTokens
			total += a.Usage.TotalTokens
		}
		if total != c.Usage.Total || input != c.Usage.Input || output != c.Usage.Output || total > r.TokenBudget {
			return errors.New("inconsistent assessment usage")
		}
	}
	return nil
}

func compareOverview(a, b benchmarkReport, out io.Writer) error {
	if a.Suite != "long" || b.Suite != "long" || a.Strategy != "baseline" || b.Strategy != "baseline" || a.Scenario != b.Scenario || a.Live != b.Live || a.Repeats != b.Repeats || a.TokenBudget != b.TokenBudget || a.TimeoutSeconds != b.TimeoutSeconds || a.Reasoning != b.Reasoning || a.Repeats < 1 || a.Live && a.Repeats < 5 {
		return errors.New("incompatible assessment reports")
	}
	tasks, err := selectedScenarios(a.Scenario)
	if err != nil {
		return err
	}
	var buf strings.Builder
	fmt.Fprintln(&buf, "model task runs accepted exact_answers median_ms tokens_per_success (provider units) correct_answers hidden_passed test_verified tools tool_bytes compactions")
	for _, r := range []benchmarkReport{a, b} {
		if len(r.Cases) != len(tasks)*r.Repeats {
			return errors.New("incomplete assessment runs")
		}
		for index, task := range tasks {
			var success, exact, correct, hidden, verified, calls, toolBytes, compactions int
			var total int64
			times := []int64{}
			measured := r.Live
			for i := range r.Repeats {
				c := r.Cases[i*len(tasks)+index]
				if err := verifyAssessmentRun(r, c, task, i+1, a.Cases[0].Runner); err != nil {
					return err
				}
				calls += c.ToolCalls
				compactions += c.Compactions
				verified += c.VerifiedTurns
				for _, check := range c.Checks {
					if strings.HasSuffix(check.Description, " hidden CLI cases") && check.Passed {
						hidden++
					}
				}
				measured = measured && c.Measured
				total += c.Usage.Total
				times = append(times, c.DurationMillis)
				if c.passed() && c.Turns == len(task.Turns) {
					success++
				}
				for _, d := range c.Diagnostics {
					toolBytes += d.ToolBytes
					if d.Answer != nil && d.Answer.Correct {
						correct++
					}
					if d.Answer != nil && d.Answer.Exact {
						exact++
					}
				}
			}
			var cost any = "-"
			if success > 0 && measured {
				cost = total / int64(success)
			}
			slices.Sort(times)
			fmt.Fprintf(&buf, "%s %s %d %d %d %.1f %v %d %d %d %d %d %d\n", r.Model, task.ID, r.Repeats, success, exact, float64(times[(r.Repeats-1)/2]+times[r.Repeats/2])/2, cost, correct, hidden, verified, calls, toolBytes, compactions)
		}
	}
	_, err = io.WriteString(out, buf.String())
	return err
}

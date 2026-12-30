package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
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
		{Task: "沿用前面确认的生效地区，计算重量 8 的运费。完整读取 release.log 核对发布代号和总行数（含首行）。仅按 运费|代号|行数 回答。", Want: "56|violet-72|931"},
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

func compareOverview(a, b benchmarkReport, out io.Writer) error {
	if a.Suite != "long" || b.Suite != "long" || a.Strategy != "baseline" || b.Strategy != "baseline" || a.Scenario != "overview" || b.Scenario != "overview" || a.Live != b.Live || a.Repeats != b.Repeats || a.TokenBudget != b.TokenBudget || a.TimeoutSeconds != b.TimeoutSeconds || a.Reasoning != b.Reasoning || a.Repeats < 1 || a.Live && a.Repeats < 3 {
		return errors.New("incompatible overview reports")
	}
	fmt.Fprintln(out, "model runs accepted checks passed_ms_p95 tokens_per_success (provider units)")
	for _, r := range []benchmarkReport{a, b} {
		if len(r.Cases) != r.Repeats {
			return errors.New("incomplete overview runs")
		}
		var success, checks int
		var total int64
		var times []int64
		measured := r.Live
		for i, c := range r.Cases {
			if c.ID != "overview" || c.Contract != fingerprint(overviewScenario()) || c.Repeat != i+1 || c.Runner == "" || c.Runner != a.Cases[0].Runner || c.Model != r.Model {
				return errors.New("different overview builds or inputs")
			}
			measured = measured && c.Measured
			total += c.Usage.Total
			if c.passed() && c.Compactions > 0 && c.Turns == len(overviewScenario().Turns) && len(c.Checks) == len(overviewScenario().Turns)+1 {
				success++
				times = append(times, c.DurationMillis)
			}
			for _, check := range c.Checks {
				if check.Passed {
					checks++
				}
			}
		}
		var cost, latency any = "-", "-"
		if success > 0 {
			latency = percentile95(times)
			if measured {
				cost = total / int64(success)
			}
		}
		fmt.Fprintf(out, "%s %d %d %d %v %v\n", r.Model, len(r.Cases), success, checks, latency, cost)
	}
	return nil
}

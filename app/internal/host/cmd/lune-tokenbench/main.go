package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
)

func main() {
	if err := runCLI(os.Args[1:]); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func runCLI(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: lune-tokenbench run|compare|cache|replay|fixtures|check [options]")
	}
	switch args[0] {
	case "chatgpt-stdio":
		if len(args) != 1 {
			return errors.New("chatgpt-stdio accepts no arguments")
		}
		return serveChatGPT(os.Stdin, os.Stdout)
	case "fixtures":
		if len(args) != 1 {
			return errors.New("fixtures writes the portable tasks without solutions to stdout")
		}
		return exportFixtures(os.Stdout)
	case "check":
		flags := flag.NewFlagSet("check", flag.ContinueOnError)
		id := flags.String("id", "", "fixture ID from fixtures")
		workspace := flags.String("workspace", "", "directory containing the submission")
		turn := flags.Int("turn", 1, "one-based turn number for staged projects")
		helper := flags.String("sandbox-helper", "", "Linux sandbox helper for staged projects")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if flags.NArg() != 0 || *workspace == "" || *id == "" || *turn < 1 {
			return errors.New("usage: lune-tokenbench check --id ID --workspace DIR [--turn N --sandbox-helper PATH] (pipe an exact-answer task's response on stdin)")
		}
		return checkFixture(*id, *workspace, *turn, *helper, os.Stdin, os.Stdout)
	case "run":
		flags := flag.NewFlagSet("run", flag.ContinueOnError)
		suite := flags.String("suite", "files", "files, projects, overview (six comprehension turns), assessment (overview, two recall trials and repair) or long (six isolated Linux CLI projects)")
		helper := flags.String("sandbox-helper", "", "path to the matching lune-sandbox helper for long tasks")
		paired := flags.Bool("paired", false, "run both long-task strategies in alternating order (twice as many runs); writes --out and a sibling .candidate.json")
		resume := flags.Bool("resume", false, "continue matching long reports without repeating started runs")
		live := flags.Bool("live", false, "use configured model services (may incur charges; 100000 tokens and 10 minutes per task); default runs offline file tasks")
		configPath := flags.String("config", "", "explicit benchmark config.json for live API-key runs")
		scenarioID := flags.String("scenario", "", "only run this built-in long scenario (diagnosis only)")
		auth := flags.String("auth", "", "chatgpt uses the native host login for a selected long scenario or the full paired suite")
		oauthHelper := flags.String("oauth-helper", "", "absolute path of the native lune-tokenbench executable for --auth chatgpt")
		pruneFirst := flags.Bool("prune-first", false, "begin a selected paired scenario with pruning")
		casesPath := flags.String("cases", "", "synthetic JSON case file (defaults to the built-in cases)")
		profile := flags.String("profile", "", "model profile to evaluate; defaults to models.defaultProfile")
		outputPath := flags.String("out", "tokenbench-report.json", "report output path")
		repeat := flags.Int("repeat", 1, "runs per case")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if *repeat < 1 || *repeat > 20 {
			return errors.New("repeat must be between 1 and 20")
		}
		if flags.NArg() != 0 {
			return errors.New("unexpected benchmark arguments")
		}
		if !*live && (*configPath != "" || *profile != "" || *casesPath != "") {
			return errors.New("custom cases, profiles and model configs require --live")
		}
		if *suite == "overview" || *suite == "assessment" {
			if *paired || *pruneFirst || *scenarioID != "" || *casesPath != "" {
				return errors.New("assessment suites use fixed fixtures and strategy")
			}
			if *live && *repeat < 5 {
				return errors.New("live assessment requires --repeat 5 or more")
			}
			*suite, *scenarioID = "long", *suite
		} else if *scenarioID == "overview" || *scenarioID == "assessment" {
			return errors.New("use --suite overview or assessment")
		}
		if *auth != "" || *oauthHelper != "" {
			if *auth != "chatgpt" || *oauthHelper == "" || !*live || *suite != "long" || (*scenarioID == "" && !*paired) || *configPath != "" || *profile != "" {
				return errors.New("ChatGPT requires --live --suite long --auth chatgpt --oauth-helper PATH with --scenario ID or --paired and without --config or --profile")
			}
		} else if *live && *configPath == "" {
			return errors.New("--live requires an explicit --config path")
		}
		if *scenarioID != "" && *suite != "long" || *pruneFirst && (!*paired || *scenarioID == "") {
			return errors.New("--scenario requires long tasks and --prune-first requires a selected paired task")
		}
		if *suite == "long" {
			if *casesPath != "" {
				return errors.New("long tasks use built-in projects")
			}
			ctx := context.Background()
			runner, err := newLongSuite(ctx, longOptions{live: *live, config: *configPath, profile: *profile, helper: *helper, repeat: *repeat,
				scenario: *scenarioID, oauthHelper: *oauthHelper, paired: *paired, pruneFirst: *pruneFirst})
			if err != nil {
				return err
			}
			return runner.execute(ctx, *outputPath, *resume)
		}
		if (*suite != "files" && *suite != "projects") || *helper != "" || *resume || *paired {
			return errors.New("expected --suite files, projects or long; --paired, --resume and --sandbox-helper are for long tasks")
		}
		if *suite == "projects" && *casesPath != "" {
			return errors.New("project tasks use the shared fixtures")
		}
		if !*live && *suite == "files" {
			return runOffline(*outputPath, *repeat, nil)
		}
		return runBenchmark(*suite, *configPath, *casesPath, *profile, *outputPath, *repeat, nil)
	case "replay":
		return replayCLI(args[1:], os.Stdout)
	case "cache":
		flags := flag.NewFlagSet("cache", flag.ContinueOnError)
		flags.Usage = func() {
			fmt.Fprintln(flags.Output(), "usage: lune-tokenbench cache --db <workspace.db> [--requests]")
			fmt.Fprintln(flags.Output(), "Show measured cache hits weighted by input tokens for unarchived root sessions. Separate same-turn, cross-turn, resumed and compaction requests.")
			fmt.Fprintln(flags.Output(), "Windows count consecutive main requests from the start. Gaps, retries, auxiliary requests and model changes end the sample.")
			fmt.Fprintln(flags.Output(), "Skipped counts apply to full sessions. Complete shorter windows still count.")
			fmt.Fprintln(flags.Output(), "Phase totals cover the entire usage journal. Unknown cache counts are excluded from hit and miss. Common bytes compare serialized input items only. full.* explains transport fallback, not provider cache misses.")
			flags.PrintDefaults()
		}
		requests := flags.Bool("requests", false, "show anonymous per-attempt counters, prefix changes and timing in session order")
		path := flags.String("db", "", "workspace database to open read-only")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if *path == "" || flags.NArg() != 0 {
			return errors.New("usage: lune-tokenbench cache --db <workspace.db> [--requests]")
		}
		if *requests {
			return reportRequests(context.Background(), *path, os.Stdout)
		}
		return reportCache(context.Background(), *path, os.Stdout)
	case "compare":
		flags := flag.NewFlagSet("compare", flag.ContinueOnError)
		baselinePath := flags.String("baseline", "", "baseline report JSON")
		candidatePath := flags.String("candidate", "", "candidate report JSON")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if *baselinePath == "" || *candidatePath == "" {
			return errors.New("compare requires --baseline and --candidate")
		}
		return compareReports(*baselinePath, *candidatePath, os.Stdout)
	default:
		return fmt.Errorf("unknown command %q; use run, compare, cache, fixtures or check", args[0])
	}
}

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
		return errors.New("usage: lune-tokenbench run|compare|cache [options]")
	}
	switch args[0] {
	case "run":
		flags := flag.NewFlagSet("run", flag.ContinueOnError)
		suite := flags.String("suite", "files", "files or long (six isolated Linux CLI projects)")
		helper := flags.String("sandbox-helper", "", "path to the matching lune-sandbox helper for long tasks")
		paired := flags.Bool("paired", false, "run both long-task strategies in alternating order (twice as many runs); writes --out and a sibling .candidate.json")
		resume := flags.Bool("resume", false, "continue matching long reports without repeating started runs")
		live := flags.Bool("live", false, "use configured model services (may incur charges; 100000 tokens and 10 minutes per task); default runs offline file tasks")
		configPath := flags.String("config", "", "path to the project config.json")
		casesPath := flags.String("cases", "", "synthetic JSON case file (defaults to the built-in cases)")
		profile := flags.String("profile", "", "model profile to evaluate; defaults to config defaultModel")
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
		if *suite == "long" {
			if *casesPath != "" || *live && *configPath == "" {
				return errors.New("long tasks use built-in projects and require an explicit --config when live")
			}
			ctx := context.Background()
			runner, err := newLongSuite(ctx, *live, *configPath, *profile, *helper, *repeat)
			if err != nil {
				return err
			}
			runner.report.Paired = *paired
			return runner.execute(ctx, *outputPath, *resume)
		}
		if *suite != "files" || *helper != "" || *resume || *paired {
			return errors.New("expected --suite files or --suite long; --paired, --resume and --sandbox-helper are for long tasks")
		}
		if !*live {
			return runOffline(*outputPath, *repeat)
		}
		if *configPath == "" {
			*configPath = "config.json"
		}
		return runBenchmark(*configPath, *casesPath, *profile, *outputPath, *repeat)
	case "cache":
		flags := flag.NewFlagSet("cache", flag.ContinueOnError)
		flags.Usage = func() {
			fmt.Fprintln(flags.Output(), "usage: lune-tokenbench cache --db <workspace.db> [--requests]")
			fmt.Fprintln(flags.Output(), "Show measured cache hits weighted by input tokens for unarchived root sessions.")
			fmt.Fprintln(flags.Output(), "Windows count consecutive main requests from the start. Gaps, retries, auxiliary requests and model changes end the sample.")
			fmt.Fprintln(flags.Output(), "Skipped counts apply to full sessions. Complete shorter windows still count.")
			fmt.Fprintln(flags.Output(), "Phase totals cover the entire usage journal. Unknown cache counts are excluded from hit and miss. Common bytes compare serialized input items only.")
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
		return fmt.Errorf("unknown command %q; use run, compare or cache", args[0])
	}
}

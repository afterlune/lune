package app

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/afterlune/lune/adapters/storage/sqlite"
	core "github.com/afterlune/lune/core"
	"github.com/afterlune/lune/internal/settings"
)

func runMigration(args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("lune migrate", flag.ContinueOnError)
	flags.SetOutput(stderr)
	stateDir := flags.String("state-dir", "", "existing Lune state directory (all Lune instances must be stopped)")
	userData := flags.Bool("user-data", false, "copy existing user data to ~/.lune (all Lune instances must be stopped)")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || *userData == (*stateDir != "") {
		return errors.New("usage: lune migrate --user-data or lune migrate --state-dir <directory>; state migration discards unfinished tasks after backup")
	}
	if *userData {
		target, err := settings.MigrateUserData(context.Background())
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(stdout, "User data copied to %s. The old data remains available as a backup.\n", target)
		return err
	}
	report, err := sqlite.UpgradeState(context.Background(), *stateDir, core.MigrateSessionPayload)
	if err != nil {
		return err
	}
	if report.AlreadyCurrent {
		_, err = fmt.Fprintln(stdout, "Execution storage is already current.")
		return err
	}
	_, err = fmt.Fprintf(stdout, "Execution storage upgraded. Discarded %d unfinished task(s); history, settings, and recorded usage were preserved.\nBackup: %s\nLegacy checkpoint files were left untouched.\n", report.DiscardedTasks, report.BackupDirectory)
	return err
}

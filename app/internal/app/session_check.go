package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/afterlune/lune/app/adapters/storage/sqlite"
	"github.com/afterlune/lune/app/adapters/storage/sqlite/session"
	workspacefs "github.com/afterlune/lune/app/extensions/workspace"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/storage"
)

func runSessionCheck(args []string, out io.Writer) error {
	usage := errors.New("usage: lune session check <id> [--repair-usage] [-C workspace]")
	id, workspace := "", "."
	repair := false
	for len(args) > 0 {
		arg := args[0]
		args = args[1:]
		switch arg {
		case "--repair-usage":
			repair = true
		case "-C", "--workspace":
			if len(args) == 0 {
				return usage
			}
			workspace = args[0]
			args = args[1:]
		default:
			if id != "" || strings.HasPrefix(arg, "-") {
				return usage
			}
			id = arg
		}
	}
	if id == "" {
		return usage
	}
	workspace, err := workspacefs.CanonicalPath(workspace)
	if err != nil {
		return err
	}
	dir, err := workspacefs.StateDir(workspace)
	if err != nil {
		return err
	}
	action := "session check passed"
	err = session.Inspect(context.Background(), filepath.Join(dir, sqlite.DatabaseFile), workspace, id, func(s storage.RecoverySnapshot) (json.RawMessage, error) {
		if !repair {
			return nil, core.CheckSession(s)
		}
		data, err := core.RebuildUsage(s)
		if data != nil {
			action = "usage projection rebuilt"
		}
		return data, err
	}, repair)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, action)
	return err
}

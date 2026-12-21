package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/afterlune/lune/adapters/storage/sqlite"
	core "github.com/afterlune/lune/core"
	"github.com/afterlune/lune/internal/settings"
)

func runMigration(args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("lune migrate", flag.ContinueOnError)
	flags.SetOutput(stderr)
	stateDir := flags.String("state-dir", "", "existing Lune state directory (all Lune instances must be stopped)")
	userData := flags.Bool("user-data", false, "copy existing user data to ~/.lune (all Lune instances must be stopped)")
	configPath := flags.String("config", "", "config.json file whose legacy fields should move into extensions")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	modes := 0
	if *userData {
		modes++
	}
	if *stateDir != "" {
		modes++
	}
	if *configPath != "" {
		modes++
	}
	if flags.NArg() != 0 || modes != 1 {
		return errors.New("usage: lune migrate --user-data, --state-dir <directory>, or --config <path>")
	}
	if *configPath != "" {
		backup, changed, err := migrateConfigFile(*configPath)
		if err != nil {
			return err
		}
		if !changed {
			_, err = fmt.Fprintf(stdout, "Config %s is already current.\n", *configPath)
			return err
		}
		_, err = fmt.Fprintf(stdout, "Config %s migrated to extensions format.\nBackup: %s\n", *configPath, backup)
		return err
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

func migrateConfigFile(path string) (backupPath string, changed bool, err error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", false, fmt.Errorf("read config %s: %w", path, err)
	}
	var root map[string]json.RawMessage
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if err := decoder.Decode(&root); err != nil {
		return "", false, fmt.Errorf("decode config %s: %w", path, err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return "", false, fmt.Errorf("decode config %s: expected one JSON object", path)
	}
	if root == nil {
		return "", false, fmt.Errorf("decode config %s: expected a JSON object", path)
	}

	extensions := map[string]json.RawMessage{}
	if existingExt := bytes.TrimSpace(root["extensions"]); len(existingExt) > 0 && string(existingExt) != "null" {
		if err := json.Unmarshal(existingExt, &extensions); err != nil {
			return "", false, fmt.Errorf("decode extensions in %s: %w", path, err)
		}
	}
	ensureObject := func(key string) (map[string]json.RawMessage, error) {
		obj := map[string]json.RawMessage{}
		trimmed := bytes.TrimSpace(extensions[key])
		if len(trimmed) > 0 && string(trimmed) != "null" {
			if err := json.Unmarshal(trimmed, &obj); err != nil {
				return nil, fmt.Errorf("decode extensions.%s in %s: %w", key, path, err)
			}
		}
		return obj, nil
	}

	if mcpRaw, ok := root["mcpServers"]; ok {
		trimmed := bytes.TrimSpace(mcpRaw)
		if len(trimmed) > 0 && string(trimmed) != "null" {
			existing := bytes.TrimSpace(extensions["mcp"])
			if len(existing) > 0 && string(existing) != "null" {
				return "", false, fmt.Errorf("conflict: both mcpServers and extensions.mcp exist in %s", path)
			}
			extensions["mcp"] = append(json.RawMessage(nil), trimmed...)
		}
		delete(root, "mcpServers")
		changed = true
	}

	if rtRaw, ok := root["runtime"]; ok {
		trimmed := bytes.TrimSpace(rtRaw)
		if len(trimmed) > 0 && string(trimmed) != "null" {
			var rt map[string]json.RawMessage
			if err := json.Unmarshal(trimmed, &rt); err != nil {
				return "", false, fmt.Errorf("decode runtime in %s: %w", path, err)
			}
			rtChanged := false
			teamMoves := [][2]string{
				{"maxTeamChildrenPerAgent", "maxChildrenPerAgent"},
				{"maxTeamDepth", "maxDepth"},
			}
			for _, move := range teamMoves {
				val, found := rt[move[0]]
				if !found {
					continue
				}
				valTrim := bytes.TrimSpace(val)
				if len(valTrim) > 0 && string(valTrim) != "null" {
					teamObj, err := ensureObject("team")
					if err != nil {
						return "", false, err
					}
					if _, exists := teamObj[move[1]]; exists {
						return "", false, fmt.Errorf("conflict: both runtime.%s and extensions.team.%s exist in %s", move[0], move[1], path)
					}
					teamObj[move[1]] = append(json.RawMessage(nil), valTrim...)
					encoded, err := json.Marshal(teamObj)
					if err != nil {
						return "", false, err
					}
					extensions["team"] = encoded
				}
				delete(rt, move[0])
				rtChanged = true
			}
			if val, found := rt["commandOutputMaxLines"]; found {
				valTrim := bytes.TrimSpace(val)
				if len(valTrim) > 0 && string(valTrim) != "null" {
					codingObj, err := ensureObject("coding")
					if err != nil {
						return "", false, err
					}
					if _, exists := codingObj["commandOutputMaxLines"]; exists {
						return "", false, fmt.Errorf("conflict: both runtime.commandOutputMaxLines and extensions.coding.commandOutputMaxLines exist in %s", path)
					}
					codingObj["commandOutputMaxLines"] = append(json.RawMessage(nil), valTrim...)
					encoded, err := json.Marshal(codingObj)
					if err != nil {
						return "", false, err
					}
					extensions["coding"] = encoded
				}
				delete(rt, "commandOutputMaxLines")
				rtChanged = true
			}
			if rtChanged {
				encodedRT, err := json.Marshal(rt)
				if err != nil {
					return "", false, err
				}
				root["runtime"] = encodedRT
				changed = true
			}
		}
	}

	if !changed {
		return "", false, nil
	}
	if len(extensions) > 0 {
		encodedExt, err := json.Marshal(extensions)
		if err != nil {
			return "", false, err
		}
		root["extensions"] = encodedExt
	}
	formatted, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return "", false, err
	}
	formatted = append(formatted, '\n')

	backupPath = path + ".bak"
	if err := os.WriteFile(backupPath, raw, 0600); err != nil {
		return "", false, fmt.Errorf("write backup %s: %w", backupPath, err)
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".config-migrate-*")
	if err != nil {
		return backupPath, false, err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(formatted); err != nil {
		_ = tmp.Close()
		return backupPath, false, err
	}
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return backupPath, false, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return backupPath, false, err
	}
	if err := tmp.Close(); err != nil {
		return backupPath, false, err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return backupPath, false, fmt.Errorf("replace config %s: %w", path, err)
	}
	return backupPath, true, nil
}

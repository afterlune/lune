package tool

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ProtectedPathSet holds canonical filesystem paths protected against writes.
// FileWrite blocks built-in file modification tools across all modes, while
// CommandReadOnly restricts shell sandboxes without blocking regular git work.
type ProtectedPathSet struct {
	FileWrite       []string
	CommandReadOnly []string
}

// ResolveProtectedPaths computes canonical paths for git metadata (including
// worktree shared commondir and custom core.hooksPath), Lune workspace and host
// state directories, and checkpoint storage.
func ResolveProtectedPaths(workspace, stateDir string) ProtectedPathSet {
	var fileWrite []string
	var cmdReadOnly []string

	if ws := canonicalizeExistingOrMissing(workspace); ws != "" {
		luneDir := filepath.Join(ws, ".lune")
		fileWrite = append(fileWrite, luneDir)
		cmdReadOnly = append(cmdReadOnly, luneDir)

		dotGit := filepath.Join(ws, ".git")
		gitHooksBaseline := filepath.Join(dotGit, "hooks")
		gitConfigBaseline := filepath.Join(dotGit, "config")
		fileWrite = append(fileWrite, dotGit)
		cmdReadOnly = append(cmdReadOnly, gitHooksBaseline, gitConfigBaseline)

		if info, err := os.Lstat(dotGit); err == nil {
			gitDir, commonDir := resolveGitMetadataDirs(ws, dotGit, info)
			if gitDir != "" {
				fileWrite = append(fileWrite, gitDir)
				cmdReadOnly = append(cmdReadOnly,
					filepath.Join(gitDir, "hooks"),
					filepath.Join(gitDir, "config"),
				)
			}
			if commonDir != "" && commonDir != gitDir {
				fileWrite = append(fileWrite, commonDir)
				cmdReadOnly = append(cmdReadOnly,
					filepath.Join(commonDir, "hooks"),
					filepath.Join(commonDir, "config"),
				)
			}
			for _, cfgDir := range dedupePaths([]string{commonDir, gitDir}) {
				if hooksPath := parseGitHooksPath(filepath.Join(cfgDir, "config")); hooksPath != "" {
					if !filepath.IsAbs(hooksPath) {
						hooksPath = filepath.Join(ws, hooksPath)
					}
					canonHooks := canonicalizeExistingOrMissing(hooksPath)
					if canonHooks != "" {
						fileWrite = append(fileWrite, canonHooks)
						cmdReadOnly = append(cmdReadOnly, canonHooks)
					}
				}
			}
		}
	}

	if sd := canonicalizeExistingOrMissing(stateDir); sd != "" {
		checkpointsDir := filepath.Join(sd, "checkpoints")
		fileWrite = append(fileWrite, sd, checkpointsDir)
		cmdReadOnly = append(cmdReadOnly, sd, checkpointsDir)
	}

	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		if canonHome := canonicalizeExistingOrMissing(home); canonHome != "" {
			userLune := filepath.Join(canonHome, ".lune")
			fileWrite = append(fileWrite, userLune)
			cmdReadOnly = append(cmdReadOnly, userLune)
		}
	}

	return ProtectedPathSet{
		FileWrite:       dedupePaths(fileWrite),
		CommandReadOnly: dedupePaths(cmdReadOnly),
	}
}

func resolveGitMetadataDirs(workspace, dotGit string, info os.FileInfo) (gitDir, commonDir string) {
	if info.IsDir() {
		gitDir = canonicalizeExistingOrMissing(dotGit)
		return gitDir, gitDir
	}
	if !info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
		return "", ""
	}
	// Resolve regular file (worktree .git pointer) or symlinked .git dir.
	if resolved, err := filepath.EvalSymlinks(dotGit); err == nil {
		if st, err := os.Stat(resolved); err == nil && st.IsDir() {
			return resolved, resolved
		}
	}
	raw, err := os.ReadFile(dotGit)
	if err != nil {
		return "", ""
	}
	line := strings.TrimSpace(string(raw))
	const prefix = "gitdir:"
	if !strings.HasPrefix(strings.ToLower(line), prefix) {
		return "", ""
	}
	target := strings.TrimSpace(line[len(prefix):])
	if target == "" {
		return "", ""
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(workspace, target)
	}
	gitDir = canonicalizeExistingOrMissing(target)
	if gitDir == "" {
		return "", ""
	}
	commonDir = gitDir
	if commonRaw, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil {
		relCommon := strings.TrimSpace(string(commonRaw))
		if relCommon != "" {
			if !filepath.IsAbs(relCommon) {
				relCommon = filepath.Join(gitDir, relCommon)
			}
			if canonCommon := canonicalizeExistingOrMissing(relCommon); canonCommon != "" {
				commonDir = canonCommon
			}
		}
	}
	return gitDir, commonDir
}

func parseGitHooksPath(configPath string) string {
	file, err := os.Open(configPath)
	if err != nil {
		return ""
	}
	defer file.Close()

	inCore := false
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section := strings.TrimSpace(line[1 : len(line)-1])
			inCore = strings.EqualFold(section, "core")
			continue
		}
		if !inCore {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(key), "hooksPath") {
			val = strings.TrimSpace(val)
			if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
				val = val[1 : len(val)-1]
			}
			return strings.TrimSpace(val)
		}
	}
	return ""
}

// canonicalizeExistingOrMissing resolves symlinks on the nearest existing
// ancestor of path and rejoins any non-existent trailing segments cleanly.
func canonicalizeExistingOrMissing(path string) string {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return ""
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return filepath.Clean(trimmed)
	}
	abs = filepath.Clean(abs)
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	var tail []string
	cur := abs
	for {
		parent := filepath.Dir(cur)
		base := filepath.Base(cur)
		if parent == cur {
			break
		}
		tail = append(tail, base)
		if resolved, err := filepath.EvalSymlinks(parent); err == nil {
			out := resolved
			for i := len(tail) - 1; i >= 0; i-- {
				out = filepath.Join(out, tail[i])
			}
			return filepath.Clean(out)
		}
		cur = parent
	}
	return abs
}

func dedupePaths(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if p == "" {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	return out
}

// IsProtectedWriteTarget reports whether target matches or resides inside any
// protected path after resolving symlinks on existing path components.
func IsProtectedWriteTarget(target string, protected []string) (string, bool) {
	if len(protected) == 0 || strings.TrimSpace(target) == "" {
		return "", false
	}
	canonTarget := canonicalizeExistingOrMissing(target)
	for _, root := range protected {
		if root == "" {
			continue
		}
		canonRoot := canonicalizeExistingOrMissing(root)
		if pathWithin(canonRoot, canonTarget) {
			return canonRoot, true
		}
	}
	return "", false
}

type sensitiveCredentialMatcher struct {
	homeRoots     []string
	userLuneRoots []string
	exactRoots    []string
	externalRoots []string
}

func newSensitiveCredentialMatcher() sensitiveCredentialMatcher {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return sensitiveCredentialMatcher{}
	}
	var rawHomes []string
	cleanHome := filepath.Clean(home)
	if filepath.IsAbs(cleanHome) {
		rawHomes = append(rawHomes, cleanHome)
	}
	if canonHome := canonicalizeExistingOrMissing(home); canonHome != "" {
		rawHomes = append(rawHomes, canonHome)
	}
	homeRoots := dedupePaths(rawHomes)
	if len(homeRoots) == 0 {
		return sensitiveCredentialMatcher{}
	}

	var luneCandidates []string
	for _, h := range homeRoots {
		l := filepath.Join(h, ".lune")
		luneCandidates = append(luneCandidates, l)
		if cl := canonicalizeExistingOrMissing(l); cl != "" {
			luneCandidates = append(luneCandidates, cl)
		}
	}
	userLuneRoots := dedupePaths(luneCandidates)

	var rootCandidates []string
	for _, h := range homeRoots {
		rootCandidates = append(rootCandidates,
			filepath.Join(h, ".ssh"),
			filepath.Join(h, ".codex", "auth.json"),
			filepath.Join(h, ".git-credentials"),
			filepath.Join(h, ".config", "gh", "hosts.yml"),
			filepath.Join(h, ".npmrc"),
			filepath.Join(h, ".pgpass"),
			filepath.Join(h, ".my.cnf"),
			filepath.Join(h, ".aws"),
			filepath.Join(h, ".kube"),
			filepath.Join(h, ".docker", "config.json"),
			filepath.Join(h, ".netrc"),
			filepath.Join(h, ".gnupg"),
			filepath.Join(h, ".config", "gcloud"),
		)
	}
	for _, l := range userLuneRoots {
		rootCandidates = append(rootCandidates,
			filepath.Join(l, "config.json"),
			filepath.Join(l, "settings.db"),
			filepath.Join(l, "settings.db-wal"),
			filepath.Join(l, "settings.db-shm"),
			filepath.Join(l, "model-credentials"),
			filepath.Join(l, "auth.json"),
			filepath.Join(l, "credentials.json"),
		)
		if entries, err := os.ReadDir(l); err == nil {
			for _, entry := range entries {
				name := entry.Name()
				if strings.HasPrefix(name, "auth") || strings.HasPrefix(name, "credentials") {
					rootCandidates = append(rootCandidates, filepath.Join(l, name))
				}
			}
		}
	}

	var exactList []string
	for _, r := range rootCandidates {
		exactList = append(exactList, filepath.Clean(r))
		if cr := canonicalizeExistingOrMissing(r); cr != "" {
			exactList = append(exactList, cr)
		}
	}
	exactRoots := dedupePaths(exactList)

	var external []string
	for _, r := range append(append([]string(nil), exactRoots...), userLuneRoots...) {
		insideHome := false
		for _, h := range homeRoots {
			if pathWithin(h, r) {
				insideHome = true
				break
			}
		}
		if !insideHome {
			external = append(external, r)
		}
	}

	return sensitiveCredentialMatcher{
		homeRoots:     homeRoots,
		userLuneRoots: userLuneRoots,
		exactRoots:    exactRoots,
		externalRoots: dedupePaths(external),
	}
}

// Matches reports whether target resolves into a sensitive credential path.
// Both original logical paths and symlink-resolved canonical paths are checked.
func (m sensitiveCredentialMatcher) Matches(target string, resolveSymlink bool) (string, bool) {
	if len(m.homeRoots) == 0 || strings.TrimSpace(target) == "" {
		return "", false
	}
	clean := filepath.Clean(target)
	if !resolveSymlink && filepath.IsAbs(clean) && !m.withinScope(clean) {
		return "", false
	}
	candidates := make([]string, 0, 2)
	if filepath.IsAbs(clean) {
		candidates = append(candidates, clean)
	}
	if resolveSymlink || !filepath.IsAbs(clean) {
		if canon := canonicalizeExistingOrMissing(clean); canon != "" && canon != clean {
			candidates = append(candidates, canon)
		} else if len(candidates) == 0 && canon != "" {
			candidates = append(candidates, canon)
		}
	}
	for _, candidate := range candidates {
		for _, root := range m.exactRoots {
			if pathWithin(root, candidate) {
				return root, true
			}
		}
		for _, luneRoot := range m.userLuneRoots {
			if pathWithin(luneRoot, candidate) && candidate != luneRoot {
				if rel, err := filepath.Rel(luneRoot, candidate); err == nil {
					top, _, _ := strings.Cut(filepath.ToSlash(rel), "/")
					if strings.HasPrefix(top, "auth") || strings.HasPrefix(top, "credentials") {
						return filepath.Join(luneRoot, top), true
					}
				}
			}
		}
	}
	return "", false
}

func (m sensitiveCredentialMatcher) withinScope(absTarget string) bool {
	for _, h := range m.homeRoots {
		if pathWithin(h, absTarget) {
			return true
		}
	}
	for _, ext := range m.externalRoots {
		if pathWithin(ext, absTarget) {
			return true
		}
	}
	return false
}

// OverlapsSensitiveRoot reports whether dir lies inside or is an ancestor of
// any sensitive credential path (logical or canonicalized).
func (m sensitiveCredentialMatcher) OverlapsSensitiveRoot(dir string) bool {
	if len(m.homeRoots) == 0 || strings.TrimSpace(dir) == "" {
		return false
	}
	if _, matched := m.Matches(dir, true); matched {
		return true
	}
	var candidates []string
	cleanDir := filepath.Clean(dir)
	if filepath.IsAbs(cleanDir) {
		candidates = append(candidates, cleanDir)
	}
	if canonDir := canonicalizeExistingOrMissing(dir); canonDir != "" {
		candidates = append(candidates, canonDir)
	}
	candidates = dedupePaths(candidates)
	for _, cand := range candidates {
		for _, root := range m.exactRoots {
			if pathWithin(cand, root) {
				return true
			}
		}
		for _, luneRoot := range m.userLuneRoots {
			if pathWithin(cand, luneRoot) {
				return true
			}
		}
	}
	return false
}

// SensitiveRoots returns all logical and canonical credential paths for OS sandbox masking/denial.
func (m sensitiveCredentialMatcher) SensitiveRoots() []string {
	if len(m.homeRoots) == 0 {
		return nil
	}
	return dedupePaths(m.exactRoots)
}

// IsSensitiveCredentialPath reports whether target resolves into a known host
// credential directory or file under the user's home directory.
func IsSensitiveCredentialPath(target string) (string, bool) {
	return newSensitiveCredentialMatcher().Matches(target, true)
}

func resolveRequestedFileTarget(workspace, rawPath string, kind pathKind) (string, error) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		if kind == pathDirectory || kind == pathEntry {
			trimmed = "."
		} else {
			return "", errors.New("path must not be empty")
		}
	}
	if filepath.IsAbs(trimmed) {
		return canonicalizeExistingOrMissing(trimmed), nil
	}
	root := canonicalizeExistingOrMissing(workspace)
	if root == "" {
		return "", errors.New("workspace is unavailable")
	}
	joined := filepath.Clean(filepath.Join(root, trimmed))
	return canonicalizeExistingOrMissing(joined), nil
}

func extractTargetPathArgument(raw json.RawMessage) (string, error) {
	if len(raw) == 0 {
		return "", nil
	}
	var args struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	return args.Path, nil
}

func protectedWriteError(path, matchedRoot string) error {
	return fmt.Errorf("path %q is inside protected path %q and cannot be modified", path, matchedRoot)
}

// Package worktree creates isolated Git worktrees for coding sessions.
package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

const worktreeRoot = ".brigade/coder/worktrees"

var (
	ErrNoCommit      = errors.New("В проекте ещё нет коммитов. Сделайте первый коммит и отправьте уточнение, чтобы запустить цель.")
	filterConfigKey  = regexp.MustCompile(`^filter\.[A-Za-z0-9][A-Za-z0-9.-]*\.(?:clean|smudge|process|required)$`)
	includeConfigKey = regexp.MustCompile(`^include.*\.path$`)
)

// Prepare creates a new branch and worktree from the project's current HEAD.
// The returned path is relative to workspace.
func Prepare(ctx context.Context, workspace, projectPath, sessionID, id string) (string, error) {
	input, err := open(ctx, workspace, projectPath, sessionID, id)
	if err != nil {
		return "", err
	}
	if err := requireHead(ctx, input.project); err != nil {
		return "", err
	}
	if err := makeDirectoryPath(input.workspace, worktreeRoot, input.sessionID); err != nil {
		return "", err
	}
	if _, err := os.Lstat(input.path); err == nil {
		return "", fmt.Errorf("worktree already exists: %s", input.relative)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("inspect worktree path: %w", err)
	}
	if _, err := git(ctx, input.project, "worktree", "add", "-b", input.branch, input.path, "HEAD"); err != nil {
		return "", fmt.Errorf("create worktree: %w", err)
	}
	return input.relative, nil
}

// Verify confirms that an existing worktree belongs to the project and branch.
// The returned path is relative to workspace.
func Verify(ctx context.Context, workspace, projectPath, sessionID, id string) (string, error) {
	input, err := open(ctx, workspace, projectPath, sessionID, id)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(input.path)
	if err != nil {
		return "", fmt.Errorf("inspect worktree path: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("worktree path is not a directory: %s", input.relative)
	}
	worktree, err := canonicalPath(input.path)
	if err != nil || worktree != input.path {
		return "", fmt.Errorf("worktree path must not contain symlinks: %s", input.relative)
	}
	top, err := git(ctx, input.path, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("inspect worktree repository: %w", err)
	}
	top, err = canonicalPath(strings.TrimSpace(top))
	if err != nil || top != input.path {
		return "", fmt.Errorf("worktree does not identify its own Git worktree: %s", input.relative)
	}
	if err := verifyGitDirectory(ctx, input.workspace, input.path); err != nil {
		return "", fmt.Errorf("inspect worktree Git metadata: %w", err)
	}
	common, err := gitDirectory(ctx, input.path, "--git-common-dir")
	if err != nil || common != input.commonDir {
		return "", fmt.Errorf("worktree does not belong to project: %s", input.relative)
	}
	branch, err := git(ctx, input.path, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil || strings.TrimSpace(branch) != input.branch {
		return "", fmt.Errorf("worktree is not on branch %q", input.branch)
	}
	return input.relative, nil
}

type input struct {
	workspace string
	project   string
	commonDir string
	sessionID string
	branch    string
	path      string
	relative  string
}

func open(ctx context.Context, workspace, projectPath, sessionID, id string) (input, error) {
	if err := validateSessionID(sessionID); err != nil {
		return input{}, err
	}
	if err := validateID(id); err != nil {
		return input{}, err
	}
	workspace, err := canonicalPath(workspace)
	if err != nil {
		return input{}, fmt.Errorf("resolve workspace: %w", err)
	}
	workspaceInfo, err := os.Stat(workspace)
	if err != nil || !workspaceInfo.IsDir() {
		return input{}, fmt.Errorf("workspace is not a directory: %s", workspace)
	}
	if projectPath == "" {
		projectPath = "."
	}
	if !filepath.IsLocal(projectPath) || len(projectPath) > 4096 || strings.ContainsRune(projectPath, 0) {
		return input{}, fmt.Errorf("projectPath must be workspace-relative")
	}
	project, err := canonicalPath(filepath.Join(workspace, projectPath))
	if err != nil {
		return input{}, fmt.Errorf("resolve projectPath: %w", err)
	}
	if !within(workspace, project) {
		return input{}, fmt.Errorf("projectPath escapes workspace")
	}
	projectInfo, err := os.Stat(project)
	if err != nil || !projectInfo.IsDir() {
		return input{}, fmt.Errorf("projectPath is not a directory")
	}
	top, err := git(ctx, project, "rev-parse", "--show-toplevel")
	if err != nil {
		return input{}, fmt.Errorf("Не удалось открыть Git-репозиторий проекта: %w", err)
	}
	top, err = canonicalPath(strings.TrimSpace(top))
	if err != nil || top != project {
		return input{}, fmt.Errorf("projectPath must identify a Git worktree root inside workspace")
	}
	if err := verifyGitDirectory(ctx, workspace, project); err != nil {
		return input{}, fmt.Errorf("inspect project Git metadata: %w", err)
	}
	commonDir, err := gitDirectory(ctx, project, "--git-common-dir")
	if err != nil {
		return input{}, fmt.Errorf("inspect project Git metadata: %w", err)
	}
	if !within(workspace, commonDir) {
		return input{}, fmt.Errorf("project Git common directory escapes workspace")
	}
	relative := filepath.ToSlash(filepath.Join(worktreeRoot, sessionID, id))
	path := filepath.Join(workspace, filepath.FromSlash(relative))
	return input{workspace: workspace, project: project, commonDir: commonDir, sessionID: sessionID, branch: "brigade/" + id, path: path, relative: relative}, nil
}

func validateSessionID(sessionID string) error {
	if sessionID == "" || len(sessionID) > 255 || sessionID == "." || sessionID == ".." || strings.ContainsAny(sessionID, `/\\`+"\x00") {
		return fmt.Errorf("sessionID must be a safe single path segment")
	}
	return nil
}

func validateID(id string) error {
	parsed, err := uuid.Parse(id)
	if err != nil || parsed.String() != id {
		return fmt.Errorf("id must be a canonical UUID")
	}
	return nil
}

func canonicalPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

func within(parent, child string) bool {
	relative, err := filepath.Rel(parent, child)
	return err == nil && (relative == "." || filepath.IsLocal(relative))
}

func makeDirectoryPath(workspace string, elements ...string) error {
	path := workspace
	for _, element := range strings.Split(filepath.Join(elements...), string(filepath.Separator)) {
		path = filepath.Join(path, element)
		if err := os.Mkdir(path, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("create worktree directory: %w", err)
		}
		info, err := os.Lstat(path)
		if err != nil {
			return fmt.Errorf("inspect worktree directory: %w", err)
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("worktree directory must not be a symlink: %s", path)
		}
	}
	return nil
}

func requireHead(ctx context.Context, project string) error {
	if _, err := git(ctx, project, "rev-parse", "--verify", "--quiet", "HEAD^{commit}"); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return ErrNoCommit
		}
		return fmt.Errorf("Проверка HEAD: %w", err)
	}
	return nil
}

func verifyGitDirectory(ctx context.Context, workspace, directory string) error {
	gitDir, err := gitDirectory(ctx, directory, "--git-dir")
	if err != nil {
		return err
	}
	if !within(workspace, gitDir) {
		return fmt.Errorf("Git directory escapes workspace")
	}
	info, err := os.Lstat(filepath.Join(directory, ".git"))
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("Git metadata must not be a symlink")
	}
	return nil
}

func gitDirectory(ctx context.Context, directory, argument string) (string, error) {
	value, err := git(ctx, directory, "rev-parse", argument)
	if err != nil {
		return "", err
	}
	path := strings.TrimSpace(value)
	if !filepath.IsAbs(path) {
		path = filepath.Join(directory, path)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	if resolved != abs {
		return "", fmt.Errorf("Git directory must not contain symlinks")
	}
	return resolved, nil
}

func git(ctx context.Context, directory string, args ...string) (string, error) {
	filterKeys, err := gitConfigKeys(ctx, directory)
	if err != nil {
		return "", err
	}
	argv := []string{"--no-pager", "--no-optional-locks", "-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null", "-c", "core.quotePath=true"}
	for _, key := range filterKeys {
		value := ""
		if strings.HasSuffix(key, ".required") {
			value = "false"
		}
		argv = append(argv, "-c", key+"="+value)
	}
	command := exec.CommandContext(ctx, "git", append(argv, args...)...)
	command.Dir = directory
	command.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_TERMINAL_PROMPT=0", "GIT_NO_REPLACE_OBJECTS=1", "GIT_NO_LAZY_FETCH=1", "LC_ALL=C"}
	command.WaitDelay = time.Second
	output, err := command.CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("git cancelled or timed out: %w", ctx.Err())
		}
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(string(output)))
	}
	return string(output), nil
}

func gitConfigKeys(ctx context.Context, directory string) ([]string, error) {
	command := exec.CommandContext(ctx, "git", "--no-pager", "config", "--no-includes", "--null", "--name-only", "--get-regexp", `^(filter\..*\.(clean|smudge|process|required)|include.*\.path)$`)
	command.Dir = directory
	command.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_TERMINAL_PROMPT=0", "LC_ALL=C"}
	command.WaitDelay = time.Second
	output, err := command.Output()
	if err != nil {
		var exitError *exec.ExitError
		if errors.As(err, &exitError) && exitError.ExitCode() == 1 {
			return nil, nil
		}
		return nil, fmt.Errorf("enumerate Git filters: %w", err)
	}
	var keys []string
	for _, key := range strings.Split(strings.TrimSuffix(string(output), "\x00"), "\x00") {
		if key == "" {
			continue
		}
		if includeConfigKey.MatchString(key) {
			return nil, fmt.Errorf("Git config includes are unsupported")
		}
		if !filterConfigKey.MatchString(key) {
			return nil, fmt.Errorf("unsafe Git filter configuration key %q", key)
		}
		keys = append(keys, key)
	}
	return keys, nil
}

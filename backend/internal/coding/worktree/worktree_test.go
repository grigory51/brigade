package worktree

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestPrepareAndVerify(t *testing.T) {
	workspace := t.TempDir()
	project := filepath.Join(workspace, "project")
	if err := os.Mkdir(project, 0700); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, project, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(project, "file.txt"), []byte("base\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, project, "add", "file.txt")
	gitFixture(t, project, "commit", "-m", "base")
	id := uuid.NewString()
	want := filepath.ToSlash(filepath.Join(worktreeRoot, "session-1", id))
	path, err := Prepare(context.Background(), workspace, "project", "session-1", id)
	if err != nil || path != want {
		t.Fatalf("Prepare() = %q, %v; want %q", path, err, want)
	}
	if branch := gitFixture(t, filepath.Join(workspace, filepath.FromSlash(path)), "branch", "--show-current"); branch != "brigade/"+id {
		t.Fatalf("branch = %q", branch)
	}
	if verified, err := Verify(context.Background(), workspace, "project", "session-1", id); err != nil || verified != want {
		t.Fatalf("Verify() = %q, %v; want %q", verified, err, want)
	}
	if _, err := Prepare(context.Background(), workspace, "project", "session-1", id); err == nil {
		t.Fatal("Prepare accepted an existing worktree")
	}
	gitFixture(t, filepath.Join(workspace, filepath.FromSlash(path)), "checkout", "--detach")
	if _, err := Verify(context.Background(), workspace, "project", "session-1", id); err == nil {
		t.Fatal("Verify accepted a worktree detached from its Brigade branch")
	}
}

func TestPrepareRejectsUnbornRepositoryAndUnsafePaths(t *testing.T) {
	workspace := t.TempDir()
	gitFixture(t, workspace, "init", "-b", "main")
	id := uuid.NewString()
	if _, err := Prepare(context.Background(), workspace, ".", "session", id); !errors.Is(err, ErrNoCommit) {
		t.Fatalf("unborn repository error = %v", err)
	}
	for _, sessionID := range []string{"", ".", "..", "nested/session", `nested\\session`} {
		if _, err := Prepare(context.Background(), workspace, ".", sessionID, id); err == nil {
			t.Errorf("accepted unsafe sessionID %q", sessionID)
		}
	}
	if _, err := Prepare(context.Background(), workspace, "../outside", "session", id); err == nil {
		t.Fatal("accepted escaping projectPath")
	}
	if _, err := Prepare(context.Background(), workspace, ".", "session", "not-a-uuid"); err == nil {
		t.Fatal("accepted invalid id")
	}
}

func TestPrepareDisablesFiltersAndRejectsExternalGitDirectory(t *testing.T) {
	workspace := t.TempDir()
	project := filepath.Join(workspace, "project")
	if err := os.Mkdir(project, 0700); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, project, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(project, "file.txt"), []byte("base\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, project, "add", "file.txt")
	gitFixture(t, project, "commit", "-m", "base")
	if err := os.WriteFile(filepath.Join(project, ".gitattributes"), []byte("*.txt filter=unsafe\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, project, "add", ".gitattributes")
	gitFixture(t, project, "commit", "-m", "filter")
	gitFixture(t, project, "config", "filter.unsafe.smudge", "touch filter-ran; cat")
	gitFixture(t, project, "config", "filter.unsafe.required", "true")
	path, err := Prepare(context.Background(), workspace, "project", "session", uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(workspace, path, "filter-ran")); !os.IsNotExist(err) {
		t.Fatalf("Git filter executed: %v", err)
	}

	external := t.TempDir()
	gitFixture(t, external, "init", "-b", "main")
	unsafe := filepath.Join(workspace, "unsafe")
	if err := os.Mkdir(unsafe, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(external, ".git"), filepath.Join(unsafe, ".git")); err != nil {
		t.Fatal(err)
	}
	if _, err := Prepare(context.Background(), workspace, "unsafe", "session", uuid.NewString()); err == nil {
		t.Fatal("accepted Git directory outside workspace")
	}
}

func TestPrepareCanonicalizesWorkspaceSymlink(t *testing.T) {
	workspace := t.TempDir()
	canonical, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		t.Fatal(err)
	}
	if canonical == workspace {
		t.Skip("temporary directory does not use a symlinked macOS path")
	}
	gitFixture(t, workspace, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(workspace, "file.txt"), []byte("base\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, workspace, "add", "file.txt")
	gitFixture(t, workspace, "commit", "-m", "base")
	if _, err := Prepare(context.Background(), workspace, ".", "session", uuid.NewString()); err != nil {
		t.Fatal(err)
	}
}

func gitFixture(t *testing.T, directory string, args ...string) string {
	t.Helper()
	command := exec.Command("git", args...)
	command.Dir = directory
	command.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=Coder Test", "GIT_AUTHOR_EMAIL=coder@example.test", "GIT_COMMITTER_NAME=Coder Test", "GIT_COMMITTER_EMAIL=coder@example.test"}
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %q: %v\n%s", args, err, output)
	}
	return strings.TrimSpace(string(output))
}

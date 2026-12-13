package goals

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/google/uuid"
)

func (b *Board) directory() string { return filepath.Join(".brigade", "coder", "goals", b.session) }

func (b *Board) load() error {
	if b.session == "." || !filepath.IsLocal(b.session) || filepath.Base(b.session) != b.session || strings.ContainsAny(b.session, "\\\x00") {
		return errors.New("invalid session ID")
	}
	root, err := os.OpenRoot(b.workspace)
	if err != nil {
		return err
	}
	defer root.Close()
	dir, err := root.Open(b.directory())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	entries, err := dir.ReadDir(-1)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		if len(b.tasks) >= maxGoals {
			return errors.New("too many goal files")
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("invalid goal file %s", entry.Name())
		}
		f, err := root.Open(filepath.Join(b.directory(), entry.Name()))
		if err != nil {
			return err
		}
		data, err := io.ReadAll(io.LimitReader(f, 4<<20))
		f.Close()
		if err != nil {
			return err
		}
		var g goal
		if err := json.Unmarshal(data, &g); err != nil {
			return fmt.Errorf("read goal %s: %w", entry.Name(), err)
		}
		id, err := uuid.Parse(g.ID)
		if err != nil || id.String()+".json" != entry.Name() || id.String() != g.ID || !filepath.IsLocal(g.Project) || len(g.Messages) > 16 || len(g.Objective) > 4*maxText {
			return fmt.Errorf("invalid goal %s", entry.Name())
		}
		if g.Worktree != "" && g.Worktree != filepath.ToSlash(filepath.Join(".brigade", "coder", "worktrees", b.session, g.ID)) {
			return errors.New("invalid saved worktree path")
		}
		switch g.Status {
		case running, preparing, stopping:
			g.Status = stopped
			g.Error = "Запуск прерван. Отправьте уточнение, чтобы продолжить."
		case stopped, failed, review, done:
		default:
			return fmt.Errorf("invalid goal status %q", g.Status)
		}
		b.tasks = append(b.tasks, &task{goal: g})
	}
	sort.Slice(b.tasks, func(i, j int) bool { return b.tasks[i].ID > b.tasks[j].ID })
	return nil
}

// Only the session's active Coder runtime writes goal files. Replace each
// snapshot atomically so a crash cannot leave a partial conversation.
func (b *Board) save(t *task) error {
	root, err := os.OpenRoot(b.workspace)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.MkdirAll(b.directory(), 0700); err != nil {
		return err
	}
	dir, err := root.OpenRoot(b.directory())
	if err != nil {
		return err
	}
	defer dir.Close()
	name := uuid.NewString() + ".tmp"
	f, err := dir.OpenFile(name, os.O_EXCL|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer dir.Remove(name)
	err = json.NewEncoder(f).Encode(t.goal)
	if closeErr := f.Close(); err != nil || closeErr != nil {
		return errors.Join(err, closeErr)
	}
	return dir.Rename(name, t.ID+".json")
}

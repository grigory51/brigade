// Package goals runs user-requested work in independent checkouts of a session project.
package goals

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/grigory51/brigade/backend/internal/acp"
	"github.com/grigory51/brigade/backend/internal/agui"
	"github.com/grigory51/brigade/backend/internal/coding/worktree"
)

const (
	maxActive = 4
	maxSteps  = 3
	maxGoals  = 80
	maxText   = 8000
)

type phase string

const (
	preparing phase = "preparing"
	running   phase = "running"
	stopping  phase = "stopping"
	stopped   phase = "stopped"
	review    phase = "review"
	failed    phase = "failed"
	done      phase = "done"
)

type message struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

type goal struct {
	ID        string    `json:"id"`
	Project   string    `json:"projectPath"`
	Objective string    `json:"objective"`
	Worktree  string    `json:"worktree,omitempty"`
	Status    phase     `json:"status"`
	Messages  []message `json:"messages,omitempty"`
	Error     string    `json:"error,omitempty"`
	Step      int       `json:"step"`
	Pending   string    `json:"pending,omitempty"`
}

type agent interface {
	Run(context.Context, string, acp.EventSink, acp.PermissionResolver) error
	Close()
}

type task struct {
	goal
	cancel     context.CancelFunc
	permission *agui.PermissionRequest
	decision   chan string
	activity   string
}

type Request struct {
	Action     string `json:"action"`
	Project    string `json:"projectPath"`
	ID         string `json:"id"`
	Text       string `json:"text"`
	Permission string `json:"permissionId"`
	Option     string `json:"optionId"`
}

type view struct {
	goal
	Permission *agui.PermissionRequest `json:"permission,omitempty"`
	Activity   string                  `json:"activity,omitempty"`
	Awaiting   bool                    `json:"awaiting,omitempty"`
}

type response struct {
	Goals    []view `json:"goals"`
	Selected string `json:"selected,omitempty"`
}

// Board lives with the experience runtime, not the iframe or an individual tool request.
type Board struct {
	mu                 sync.Mutex
	wg                 sync.WaitGroup
	workspace, session string
	tasks              []*task
	closed             bool
	spawn              func(string, string) agent
}

func Open(parent *acp.Client) (*Board, error) {
	opts := parent.ResumeOptions()
	b := &Board{workspace: opts.Cwd, session: opts.BrigadeSessionID,
		spawn: func(cwd, id string) agent { return newWorker(parent, cwd, id) }}
	if err := b.load(); err != nil {
		return nil, err
	}
	return b, nil
}

func (b *Board) Close() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.closed = true
	for _, t := range b.tasks {
		if t.cancel != nil {
			t.cancel()
		}
	}
	b.mu.Unlock()
	b.wg.Wait()
}

func (b *Board) Handle(req Request) ([]byte, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, errors.New("Coder закрыт")
	}
	if req.Project == "" {
		req.Project = "."
	}
	if !filepath.IsLocal(req.Project) || filepath.Clean(req.Project) != req.Project || strings.ContainsAny(req.Project, "\x00\\") || len(req.Project) > 4096 {
		return nil, errors.New("Некорректный путь проекта")
	}
	text := strings.TrimSpace(req.Text)
	if req.Action == "create" || req.Action == "prompt" {
		if text == "" || len([]rune(text)) > maxText {
			return nil, fmt.Errorf("Укажите задачу до %d символов", maxText)
		}
	}
	var selected *task
	active := 0
	for _, t := range b.tasks {
		if t.Project == req.Project && t.ID == req.ID {
			selected = t
		}
		if t.cancel != nil {
			active++
		}
	}
	if req.Action != "list" && req.Action != "create" && selected == nil {
		return nil, errors.New("Цель не найдена в проекте")
	}
	switch req.Action {
	case "list":
	case "create", "prompt":
		if req.Action == "create" {
			if len(b.tasks) >= maxGoals {
				return nil, fmt.Errorf("В сессии уже %d целей. Перенесите завершённые цели в архив", maxGoals)
			}
			id, err := uuid.NewV7()
			if err != nil {
				return nil, err
			}
			selected = &task{goal: goal{ID: id.String(), Project: req.Project, Objective: text}}
		} else if selected.cancel != nil {
			if selected.Status == stopping || selected.Pending != "" {
				return nil, errors.New("Дождитесь окончания текущего шага")
			}
			selected.Pending = text
			if err := b.save(selected); err != nil {
				selected.Pending = ""
				return nil, err
			}
			break
		}
		if active >= maxActive {
			return nil, fmt.Errorf("Уже работают %d агента. Дождитесь завершения одного из них", maxActive)
		}
		old := selected.goal
		selected.Step = 0
		selected.Status = preparing
		selected.Error = ""
		selected.Pending = ""
		selected.append("user", text)
		if err := b.save(selected); err != nil {
			selected.goal = old
			return nil, err
		}
		if req.Action == "create" {
			b.tasks = append([]*task{selected}, b.tasks...)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
		selected.cancel = cancel
		b.wg.Add(1)
		go b.execute(ctx, selected)
	case "stop":
		if selected.cancel != nil {
			selected.Status = stopping
			selected.cancel()
		}
	case "finish":
		if selected.cancel != nil {
			return nil, errors.New("Сначала остановите агента")
		}
		old := selected.Status
		selected.Status = done
		if err := b.save(selected); err != nil {
			selected.Status = old
			return nil, err
		}
	case "decide":
		if err := selected.decide(req); err != nil {
			return nil, err
		}
	case "archive":
		if selected.Status != done || selected.cancel != nil {
			return nil, errors.New("Архивировать можно только завершённую цель")
		}
		root, err := os.OpenRoot(b.workspace)
		if err != nil {
			return nil, err
		}
		defer root.Close()
		base := filepath.Join(b.directory(), selected.ID)
		if err := root.Rename(base+".json", base+".archived"); err != nil {
			return nil, err
		}
		for i, t := range b.tasks {
			if t == selected {
				b.tasks = append(b.tasks[:i], b.tasks[i+1:]...)
				break
			}
		}
	default:
		return nil, errors.New("Неизвестное действие с целью")
	}
	out := response{Goals: []view{}}
	for _, t := range b.tasks {
		if t.Project != req.Project {
			continue
		}
		v := view{goal: t.goal, Activity: t.activity, Awaiting: t.permission != nil}
		if t == selected {
			out.Selected = t.ID
			v.Permission = t.permission
		} else {
			v.Messages = nil
			v.Pending = ""
			v.Error = ""
		}
		out.Goals = append(out.Goals, v)
	}
	return json.Marshal(out)
}

func (t *task) append(role, text string) {
	t.Messages = append(t.Messages, message{role, text})
	if len(t.Messages) > 16 {
		t.Messages = t.Messages[len(t.Messages)-16:]
	}
}

func (t *task) decide(req Request) error {
	if t.Status == running && t.permission != nil && req.Permission == t.permission.ID && t.decision != nil {
		for _, opt := range t.permission.Options {
			if opt.OptionID == req.Option {
				t.decision <- req.Option
				t.permission = nil
				return nil
			}
		}
	}
	return errors.New("Запрос разрешения уже неактуален")
}

func (b *Board) resolve(ctx context.Context, t *task, permission agui.PermissionRequest) (string, error) {
	answer := make(chan string, 1)
	b.mu.Lock()
	if t.Status != running || ctx.Err() != nil {
		b.mu.Unlock()
		return "", context.Canceled
	}
	if t.permission != nil {
		b.mu.Unlock()
		return "", errors.New("Уже запрошено разрешение")
	}
	permission.ID = uuid.NewString()
	t.permission = &permission
	t.decision = answer
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		if t.decision == answer {
			t.permission = nil
			t.decision = nil
		}
		b.mu.Unlock()
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case option := <-answer:
		return option, nil
	}
}

// The checkout, objective and recent messages survive process restarts. A new
// user request never resumes a native session ID supplied by the workspace.
func (b *Board) execute(ctx context.Context, t *task) {
	defer b.wg.Done()
	path := t.Worktree
	var err error
	if path == "" {
		path, err = worktree.Prepare(ctx, b.workspace, t.Project, b.session, t.ID)
	} else {
		path, err = worktree.Verify(ctx, b.workspace, t.Project, b.session, t.ID)
	}
	if err != nil {
		b.finish(t, ctx, err)
		return
	}
	b.mu.Lock()
	t.Worktree = path
	err = b.save(t)
	b.mu.Unlock()
	if err != nil || ctx.Err() != nil {
		b.finish(t, ctx, err)
		return
	}
	child := b.spawn(filepath.Join(b.workspace, path), t.ID)
	defer child.Close()
	prompt := initialPrompt(t)
	for {
		if ctx.Err() != nil {
			b.finish(t, ctx, ctx.Err())
			return
		}
		b.mu.Lock()
		if ctx.Err() != nil {
			b.finishLocked(t, ctx, ctx.Err())
			b.mu.Unlock()
			return
		}
		t.Status = running
		t.Step++
		t.append("assistant", "")
		acceptEvents := true
		b.mu.Unlock()
		err = child.Run(ctx, prompt, func(evt agui.Event) error {
			b.mu.Lock()
			defer b.mu.Unlock()
			if !acceptEvents || ctx.Err() != nil {
				return context.Canceled
			}
			switch evt.Type {
			case agui.EventToolCallStart:
				t.activity = clip(evt.ToolCallName, 160)
			case agui.EventToolCallEnd:
				t.activity = ""
			case agui.EventTextMessageStart:
				last := &t.Messages[len(t.Messages)-1]
				if last.Text != "" {
					last.Text += "\n"
				}
			case agui.EventTextMessageContent:
				last := &t.Messages[len(t.Messages)-1]
				last.Text = clip(last.Text+evt.Delta, 32000)
			}
			return nil
		}, func(ask context.Context, req agui.PermissionRequest) (string, error) {
			wait, cancel := context.WithCancel(ask)
			stop := context.AfterFunc(ctx, cancel)
			defer stop()
			defer cancel()
			return b.resolve(wait, t, req)
		})
		b.mu.Lock()
		acceptEvents = false
		t.activity = ""
		last := &t.Messages[len(t.Messages)-1]
		reply := strings.TrimSpace(last.Text)
		more := reply == "[CONTINUE]" || strings.HasSuffix(reply, "\n[CONTINUE]")
		if more {
			reply = strings.TrimSuffix(reply, "[CONTINUE]")
		}
		last.Text = strings.TrimSpace(reply)
		if err != nil || ctx.Err() != nil || (t.Pending == "" && (!more || t.Step >= maxSteps)) {
			if more && t.Step >= maxSteps && err == nil {
				err = errors.New("Лимит шагов. Проверьте результат и уточните, что ещё сделать")
			}
			b.finishLocked(t, ctx, err)
			b.mu.Unlock()
			return
		}
		if t.Pending != "" {
			prompt = t.Pending
			t.Pending = ""
			t.append("user", prompt)
			t.Step = 0
		} else {
			prompt = "Продолжай работу над исходной целью. Проверь изменения и сообщи результат."
		}
		err = b.save(t)
		b.mu.Unlock()
		if err != nil {
			b.finish(t, ctx, err)
			return
		}
	}
}

func initialPrompt(t *task) string {
	var p strings.Builder
	p.WriteString("Работай только в текущем git worktree. Не меняй другие рабочие копии. Не коммить, не отправляй и не сливай ветки без явного указания. Выполни цель и проверь результат. В конце кратко сообщи, что изменено и что проверено. Если осталась самостоятельная работа и нужен следующий шаг, закончи отдельной строкой [CONTINUE]. Если нужен ответ пользователя, задай вопрос без этой метки.\nЦель: ")
	p.WriteString(t.Objective)
	for i, m := range t.Messages {
		if i == 0 && m.Role == "user" && m.Text == t.Objective {
			continue
		}
		if m.Role == "user" {
			p.WriteString("\nУточнение пользователя: ")
		} else {
			p.WriteString("\nПредыдущий ответ агента: ")
		}
		if m.Role == "assistant" {
			p.WriteString(clip(m.Text, 4000))
		} else {
			p.WriteString(m.Text)
		}
	}
	return p.String()
}

func clip(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return "…" + strings.ToValidUTF8(s[len(s)-max:], "")
}

func (b *Board) finish(t *task, ctx context.Context, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.finishLocked(t, ctx, err)
}

func (b *Board) finishLocked(t *task, ctx context.Context, err error) {
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		t.Status = stopped
	case ctx.Err() != nil:
		t.Status = failed
		t.Error = "Агент не завершил задачу за час"
	case err != nil:
		t.Status = failed
		t.Error = clip(err.Error(), 2000)
	default:
		t.Status = review
	}
	t.cancel()
	t.cancel = nil
	t.activity = ""
	t.permission = nil
	if err := b.save(t); err != nil {
		t.Status = failed
		t.Error = "Не удалось сохранить цель: " + err.Error()
	}
}

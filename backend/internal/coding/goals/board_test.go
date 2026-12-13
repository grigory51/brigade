package goals

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/grigory51/brigade/backend/internal/acp"
	"github.com/grigory51/brigade/backend/internal/agui"
)

type testWorker func(context.Context, string, acp.EventSink, acp.PermissionResolver) error

func (run testWorker) Run(ctx context.Context, prompt string, emit acp.EventSink, ask acp.PermissionResolver) error {
	return run(ctx, prompt, emit, ask)
}
func (testWorker) Close() {}

func testBoard(t *testing.T, spawn func(string, string) agent) *Board {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.name=Coder", "-c", "user.email=coder@example.test", "commit", "--allow-empty", "-qm", "initial"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git: %v: %s", err, out)
		}
	}
	b := &Board{workspace: dir, session: "test", spawn: spawn}
	t.Cleanup(b.Close)
	return b
}

func send(t *testing.T, b *Board, req Request) response {
	t.Helper()
	raw, err := b.Handle(req)
	if err != nil {
		t.Fatal(req.Action, err)
	}
	var res response
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	return res
}

func waitGoal(t *testing.T, b *Board, id string, ready func(view) bool) view {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	var last view
	for time.Now().Before(deadline) {
		for _, v := range send(t, b, Request{Action: "list", ID: id}).Goals {
			if v.ID == id {
				if ready(v) {
					return v
				}
				last = v
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("goal did not reach expected state: %+v", last)
	return view{}
}

func TestIndependentGoals(t *testing.T) {
	type turn struct {
		dir, prompt string
		reply       chan string
	}
	turns := make(chan turn, 4)
	b := testBoard(t, func(dir, id string) agent {
		return testWorker(func(ctx context.Context, prompt string, sink acp.EventSink, _ acp.PermissionResolver) error {
			if err := os.WriteFile(filepath.Join(dir, "marker"), []byte(id), 0600); err != nil {
				return err
			}
			step := turn{dir, prompt, make(chan string, 1)}
			select {
			case turns <- step:
			case <-ctx.Done():
				return ctx.Err()
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case text := <-step.reply:
				return sink(agui.Event{Type: agui.EventTextMessageContent, Delta: text})
			}
		})
	})
	next := func() turn {
		t.Helper()
		select {
		case step := <-turns:
			return step
		case <-time.After(10 * time.Second):
			t.Fatalf("no turn: %+v", send(t, b, Request{Action: "list"}))
			return turn{}
		}
	}
	first := send(t, b, Request{Action: "create", Text: "first"}).Selected
	a := next()
	second := send(t, b, Request{Action: "create", Text: "second"}).Selected
	c := next()
	if a.dir == c.dir || filepath.Base(a.dir) != first || filepath.Base(c.dir) != second {
		t.Fatal(a.dir, c.dir)
	}
	if _, err := os.Stat(filepath.Join(b.workspace, "marker")); !os.IsNotExist(err) {
		t.Fatal("main checkout modified")
	}
	send(t, b, Request{Action: "prompt", ID: first, Text: "more"})
	if _, err := b.Handle(Request{Action: "prompt", ID: first, Text: "overwrite"}); err == nil {
		t.Fatal("overwrote queued prompt")
	}
	send(t, b, Request{Action: "stop", ID: second})
	waitGoal(t, b, second, func(v view) bool { return v.Status == stopped })
	a.reply <- "started"
	follow := next()
	if follow.dir != a.dir || follow.prompt != "more" {
		t.Fatal(follow)
	}
	follow.reply <- "checking\n[CONTINUE]"
	next().reply <- "finished"
	waitGoal(t, b, first, func(v view) bool { return v.Status == review })
	b.Close()
	restored := &Board{workspace: b.workspace, session: b.session, spawn: b.spawn}
	t.Cleanup(restored.Close)
	if err := restored.load(); err != nil {
		t.Fatal(err)
	}
	send(t, restored, Request{Action: "prompt", ID: first, Text: "again"})
	again := next()
	if again.dir != a.dir || !strings.Contains(again.prompt, "finished") || !strings.Contains(again.prompt, "again") {
		t.Fatal(again)
	}
	again.reply <- "ok"
	waitGoal(t, restored, first, func(v view) bool { return v.Status == review })
	send(t, restored, Request{Action: "finish", ID: first})
	list := send(t, restored, Request{Action: "archive", ID: first})
	if len(list.Goals) != 1 || list.Goals[0].ID != second {
		t.Fatal(list)
	}
	if _, err := os.Stat(filepath.Join(a.dir, "marker")); err != nil {
		t.Fatal(err)
	}
}

func TestGoalPermissionAndBoundedContinuation(t *testing.T) {
	b := testBoard(t, func(dir, id string) agent {
		first := true
		return testWorker(func(ctx context.Context, prompt string, sink acp.EventSink, ask acp.PermissionResolver) error {
			if first {
				first = false
				_, err := ask(ctx, agui.PermissionRequest{Title: "check", Options: []agui.PermissionOption{{OptionID: "once", Name: "Allow once"}}})
				if err != nil {
					return err
				}
			}
			return sink(agui.Event{Type: agui.EventTextMessageContent, Delta: "partial\n[CONTINUE]"})
		})
	})
	id := send(t, b, Request{Action: "create", Text: "task"}).Selected
	v := waitGoal(t, b, id, func(v view) bool { return v.Permission != nil })
	for _, invalid := range []Request{{Action: "decide", ID: id, Option: "once"}, {Action: "decide", ID: id, Permission: v.Permission.ID, Option: "unknown"}, {Action: "finish", ID: id}, {Action: "prompt", Project: "other", ID: id, Text: "x"}, {Action: "create", Project: "../outside", Text: "x"}} {
		if _, err := b.Handle(invalid); err == nil {
			t.Fatalf("accepted %+v", invalid)
		}
	}
	req := Request{Action: "decide", ID: id, Permission: v.Permission.ID, Option: "once"}
	send(t, b, req)
	if _, err := b.Handle(req); err == nil {
		t.Fatal("replayed decision")
	}
	v = waitGoal(t, b, id, func(v view) bool { return v.Status == failed || v.Status == review })
	if v.Step != maxSteps || v.Permission != nil || strings.Contains(v.Messages[len(v.Messages)-1].Text, "[CONTINUE]") {
		t.Fatal(v)
	}
}

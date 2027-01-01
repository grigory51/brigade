package session

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	v1 "github.com/grigory51/brigade/backend/gen/go/brigade/v1"
	"github.com/grigory51/brigade/backend/gen/go/brigade/v1/brigadev1connect"
	"github.com/grigory51/brigade/backend/internal/spawn"
	"github.com/grigory51/brigade/backend/internal/store"
)

type shadowTestHost struct {
	brigadev1connect.UnimplementedAgentDaemonServiceHandler
	addr            string
	starts, removes atomic.Int32
	stale, fail     atomic.Bool
	run             func(context.Context, *v1.DaemonOneShotRequest) (string, error)
	rotation        chan string
	started         chan struct{}
	abort           context.CancelFunc
}

func (h *shadowTestHost) StartDaemon(ctx context.Context, spec spawn.Spec, id, owner string) (string, error) {
	h.starts.Add(1)
	if h.started != nil {
		close(h.started)
		<-ctx.Done()
		return "", ctx.Err()
	}
	if !spec.Ephemeral || id != spec.SessionID || owner == "" || spec.HomeHost != "" {
		return "", errors.New("invalid ephemeral spec")
	}
	if h.fail.Swap(false) {
		return "", errors.New("failed to start")
	}
	return h.addr, nil
}
func (h *shadowTestHost) ShadowCurrent(context.Context, spawn.Spec) (bool, error) {
	return !h.stale.Swap(false), nil
}
func (h *shadowTestHost) RemoveShadow(_ context.Context, owner, id string) error {
	h.removes.Add(1)
	return nil
}
func (h *shadowTestHost) RunOneShot(ctx context.Context, in *connect.Request[v1.DaemonOneShotRequest]) (*connect.Response[v1.DaemonOneShotResponse], error) {
	if h.rotation != nil {
		h.rotation <- in.Msg.RunId
		select {
		case id := <-h.rotation:
			if id != in.Msg.RunId || id == "" {
				return nil, errors.New("mismatched cancellation")
			}
			return connect.NewResponse(&v1.DaemonOneShotResponse{RotatedCodexAuthJson: []byte(`{"new":true}`), Failure: "cancelled"}), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if in.Msg.ModelsOnly {
		return connect.NewResponse(&v1.DaemonOneShotResponse{ConfigOptionsJson: []byte("[]")}), nil
	}
	text := in.Msg.Prompt
	if h.run != nil {
		var err error
		text, err = h.run(ctx, in.Msg)
		if err != nil {
			return nil, err
		}
	}
	return connect.NewResponse(&v1.DaemonOneShotResponse{Text: text}), nil
}

func shadowRegistry(t *testing.T) (*Registry, *shadowTestHost, OneShotRequest) {
	t.Helper()
	r := newTestRegistry(t)
	r.mode = store.SessionModeDocker
	r.maxContainers = 1
	h := &shadowTestHost{}
	_, handler := brigadev1connect.NewAgentDaemonServiceHandler(h)
	srv := httptest.NewServer(handler)
	h.addr = srv.URL
	r.shadow = shadowPool{host: h, owner: r.previews.DaemonPublicKey(), image: "base", runtimes: make(map[shadowKey]*shadowRuntime)}
	r.ConfigureShadowRuntime(time.Minute, 4)
	t.Cleanup(srv.Close)
	t.Cleanup(r.Close)
	if _, err := r.store.DB().Exec("INSERT INTO users (id,username,password_hash,created_at) VALUES ('owner','owner','',0)"); err != nil {
		t.Fatal(err)
	}
	if err := r.store.SaveAgentConnection(t.Context(), store.AgentConnection{ID: "account", Name: "account", UserID: "owner", AgentType: "codex", AuthProfile: "api-key", Secret: "test"}); err != nil {
		t.Fatal(err)
	}
	return r, h, OneShotRequest{UserID: "owner", AgentType: "codex", AuthProfile: "account", Prompt: "inline"}
}

func (h *shadowTestHost) CancelOneShot(ctx context.Context, in *connect.Request[v1.DaemonCancelOneShotRequest]) (*connect.Response[v1.Empty], error) {
	if h.abort != nil {
		h.abort()
		return connect.NewResponse(&v1.Empty{}), nil
	}
	select {
	case h.rotation <- in.Msg.RunId:
		return connect.NewResponse(&v1.Empty{}), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestShadowShutdownCancelsColdStart(t *testing.T) {
	r, h, req := shadowRegistry(t)
	h.started = make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := r.RunOneShot(ctx, req)
		done <- err
	}()
	select {
	case <-h.started:
	case <-ctx.Done():
		t.Fatal("cold start did not begin")
	}
	r.closeShadowPool()
	if err := <-done; !errors.Is(err, context.Canceled) || h.removes.Load() != 1 {
		t.Fatalf("shutdown: err=%v removes=%d", err, h.removes.Load())
	}
}

func TestShadowShutdownSavesRotatedConnection(t *testing.T) {
	r, h, req := shadowRegistry(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	item := store.AgentConnection{ID: req.AuthProfile, UserID: req.UserID, Name: "named", AgentType: req.AgentType, AuthProfile: "chatgpt", Secret: `{"old":true}`}
	if err := r.store.SaveAgentConnection(ctx, item); err != nil {
		t.Fatal(err)
	}
	h.rotation = make(chan string)
	done := make(chan error, 1)
	go func() { _, err := r.RunOneShot(ctx, req); done <- err }()
	select {
	case <-h.rotation:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	r.closeShadowPool()
	if err := <-done; !errors.Is(err, context.Canceled) || h.removes.Load() != 1 {
		t.Fatalf("shutdown: err=%v removes=%d", err, h.removes.Load())
	}
	got, err := r.store.GetAgentConnection(ctx, req.UserID, req.AuthProfile)
	if err != nil || got.Secret != `{"new":true}` {
		t.Fatalf("lost connection rotation on shutdown: %v", err)
	}
}

func TestShadowCancelledRotation(t *testing.T) {
	r, h, req := shadowRegistry(t)
	req.AuthProfile = "chatgpt"
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := r.store.SetCodexAuthJSON(ctx, req.UserID, `{"old":true}`); err != nil {
		t.Fatal(err)
	}
	h.rotation = make(chan string)
	child, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() { _, err := r.RunOneShot(child, req); done <- err }()
	select {
	case <-h.rotation:
		stop()
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation: %v", err)
	}
	if err := r.store.RotateCodexCredential(ctx, req.UserID, req.AuthProfile, `{"old":true}`, `{"late":true}`); err != nil {
		t.Fatal(err)
	}
	settings, err := r.store.GetUserSettings(ctx, req.UserID)
	if err != nil || settings.CodexAuthJSON != `{"new":true}` {
		t.Fatalf("rotation lost: %v", err)
	}
}

func TestShadowBusinessAndInlineShareDaemon(t *testing.T) {
	r, h, req := shadowRegistry(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	entered, release := make(chan struct{}), make(chan struct{})
	h.run = func(ctx context.Context, msg *v1.DaemonOneShotRequest) (string, error) {
		if msg.Prompt == "inline" {
			return msg.Prompt, nil
		}
		if !strings.Contains(msg.Prompt, "private-message") {
			return "", errors.New("missing transcript")
		}
		close(entered)
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-release:
			return "draft", nil
		}
	}
	sess, err := r.CreateShadow(ctx, req.UserID, req.AgentType, req.AuthProfile, "", "test", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.AddSessionMessage(ctx, store.SessionMessage{ID: "contact", Author: store.MessageAuthorContact, SessionID: sess.ID, Source: "telegram-business/bot/conn/1", ExternalID: "42", Content: "private-message", IncludedInContext: true, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if h.starts.Load() != 0 {
		t.Fatal("incoming message started a runtime")
	}
	if _, err := r.StartShadowRun(ctx, sess.ID, req.UserID, nil, "contact", ""); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("draft did not start")
	}
	if !r.atContainerLimit(req.UserID, store.SessionKindACP) {
		t.Fatal("runtime not counted")
	}
	answer, err := r.RunOneShot(ctx, req)
	close(release)
	if err != nil || answer != "inline" {
		t.Fatalf("inline=%q err=%v", answer, err)
	}
	for {
		run, err := r.store.LatestSessionRun(ctx, sess.ID)
		if err != nil {
			t.Fatal(err)
		}
		if run.Status != "running" {
			if run.Status != "completed" {
				t.Fatalf("run=%+v", run)
			}
			break
		}
		time.Sleep(time.Millisecond)
	}
	messages, err := r.store.SessionMessages(ctx, sess.ID)
	if err != nil || len(messages) != 2 || messages[1].Content != "draft" || messages[1].ReplyToID != "contact" {
		t.Fatalf("messages=%+v err=%v", messages, err)
	}
	if _, err := r.ShadowModels(ctx, sess.ID, req.UserID); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := r.store.DB().QueryRow("SELECT count(*) FROM sessions").Scan(&count); err != nil || count != 1 || h.starts.Load() != 1 {
		t.Fatalf("rows=%d starts=%d err=%v", count, h.starts.Load(), err)
	}
	if err := r.ensureContainerCapacity(ctx, "other", store.SessionKindACP); err != nil || h.removes.Load() != 1 {
		t.Fatalf("ordinary session blocked by idle runtime: %v", err)
	}
}

func TestShadowConcurrentColdStartAndRecovery(t *testing.T) {
	r, h, req := shadowRegistry(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 4)
	for i := 0; i < 4; i++ {
		go func() { _, err := r.RunOneShot(ctx, req); done <- err }()
	}
	for i := 0; i < 4; i++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if h.starts.Load() != 1 {
		t.Fatal("duplicate startup")
	}
	h.stale.Store(true)
	if _, err := r.RunOneShot(ctx, req); err != nil {
		t.Fatal(err)
	}
	if err := r.store.SetAgentConnectionSecret(ctx, req.UserID, req.AuthProfile, "changed"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.RunOneShot(ctx, req); err != nil {
		t.Fatal(err)
	}
	req.Image = "other"
	if _, err := r.RunOneShot(ctx, req); err != nil {
		t.Fatal(err)
	}
	if h.starts.Load() != 4 || h.removes.Load() != 3 {
		t.Fatalf("starts=%d removes=%d", h.starts.Load(), h.removes.Load())
	}
	if err := r.store.DeleteAgentConnection(ctx, req.UserID, req.AuthProfile); err != nil {
		t.Fatal(err)
	}
	if _, err := r.RunOneShot(ctx, req); err == nil {
		t.Fatal("deleted credentials reused")
	}
}

func TestShadowIdleAndFailure(t *testing.T) {
	r, h, req := shadowRegistry(t)
	r.ConfigureShadowRuntime(40*time.Millisecond, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	h.fail.Store(true)
	if _, err := r.RunOneShot(ctx, req); err == nil {
		t.Fatal("expected start failure")
	}
	for r.atContainerLimit(req.UserID, store.SessionKindACP) {
		if ctx.Err() != nil {
			t.Fatal(ctx.Err())
		}
		time.Sleep(time.Millisecond)
	}
	entered := make(chan struct{})
	adapterCtx, abort := context.WithCancel(ctx)
	defer abort()
	h.abort = abort
	h.run = func(ctx context.Context, _ *v1.DaemonOneShotRequest) (string, error) {
		close(entered)
		<-adapterCtx.Done()
		return "", adapterCtx.Err()
	}
	child, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() { _, err := r.RunOneShot(child, req); done <- err }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	time.Sleep(80 * time.Millisecond)
	if h.removes.Load() != 1 {
		t.Fatal("evicted active runtime")
	}
	if _, err := r.RunOneShot(ctx, req); err == nil {
		t.Fatal("concurrency limit ignored")
	}
	stop()
	if err := <-done; err == nil {
		t.Fatal("expected cancellation")
	}
	for r.atContainerLimit(req.UserID, store.SessionKindACP) {
		if ctx.Err() != nil {
			t.Fatal(ctx.Err())
		}
		time.Sleep(time.Millisecond)
	}
	if h.removes.Load() != 2 {
		t.Fatal("idle runtime not removed")
	}
}

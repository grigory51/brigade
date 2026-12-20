package session

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	v1 "github.com/grigory51/brigade/backend/gen/go/brigade/v1"
	"github.com/grigory51/brigade/backend/gen/go/brigade/v1/brigadev1connect"
	"github.com/grigory51/brigade/backend/internal/acp/acpremote"
	"github.com/grigory51/brigade/backend/internal/store"
)

type recoveryDaemon struct {
	brigadev1connect.UnimplementedAgentDaemonServiceHandler
	mu           sync.Mutex
	configured   bool
	generating   bool
	statusErr    error
	configureErr error
	requests     []*v1.DaemonConfigureRequest
}

func (d *recoveryDaemon) Status(context.Context, *connect.Request[v1.Empty]) (*connect.Response[v1.DaemonStatusResponse], error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.statusErr != nil {
		return nil, d.statusErr
	}
	if !d.configured {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("daemon not configured"))
	}
	return connect.NewResponse(&v1.DaemonStatusResponse{Version: "v0.67.2", Generating: d.generating}), nil
}

func (d *recoveryDaemon) Configure(_ context.Context, req *connect.Request[v1.DaemonConfigureRequest]) (*connect.Response[v1.DaemonConfigureResponse], error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.requests = append(d.requests, req.Msg)
	if d.configureErr != nil {
		return nil, d.configureErr
	}
	d.configured = true
	return connect.NewResponse(&v1.DaemonConfigureResponse{SessionId: req.Msg.ResumeSessionId}), nil
}

func TestMissingNativeIDCannotCreateReplacement(t *testing.T) {
	r := newTestRegistry(t)
	ctx := t.Context()
	sess := store.Session{ID: "missing-id", UserID: "u1", Kind: store.SessionKindACP, Mode: store.SessionModeDocker,
		Status: store.SessionStatusRunning, AgentType: "codex", CreatedAt: time.Now()}
	if err := r.store.CreateSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	if err := r.RestoreAll(ctx); err != nil {
		t.Fatal(err)
	}
	if err := r.ReloadAgent(ctx, sess.ID, sess.UserID); !errors.Is(err, ErrMissingResumeID) {
		t.Fatalf("reload: %v", err)
	}
	if _, err := r.History(ctx, sess.ID, sess.UserID); !errors.Is(err, ErrMissingResumeID) {
		t.Fatalf("history: %v", err)
	}
	stored, err := r.Get(ctx, sess.ID, sess.UserID)
	if err != nil || stored.Status != store.SessionStatusFailed || stored.AgentSessionID != "" || r.liveCount() != 0 {
		t.Fatalf("unexpected replacement: %+v error=%v", stored, err)
	}
}

func testRetryFailedACP(t *testing.T, r *Registry, daemon *recoveryDaemon) {
	t.Helper()
	ctx := t.Context()
	sess := store.Session{ID: "recover", UserID: "u1", Kind: store.SessionKindACP, Mode: store.SessionModeDocker,
		Status: store.SessionStatusFailed, AgentType: "codex", AgentSessionID: "native",
		Cwd: "/home/agent/workspace/recover", CreatedAt: time.Now()}
	if err := r.store.CreateSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	if err := r.ReloadAgent(ctx, sess.ID, "other"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("foreign reload: %v", err)
	}
	if _, _, err := r.reloadable(ctx, sess.ID, sess.UserID, false); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("implicit reload: %v", err)
	}
	if _, err := r.History(ctx, sess.ID, sess.UserID); err == nil || errors.Is(err, store.ErrNotFound) {
		t.Fatalf("failed session reported missing: %v", err)
	}
	for _, step := range []string{"load rejected", "status rejected", "success"} {
		daemon.mu.Lock()
		daemon.configureErr = nil
		if step == "load rejected" {
			daemon.configureErr = connect.NewError(connect.CodeInternal, errors.New(step))
		}
		daemon.mu.Unlock()
		if step == "status rejected" {
			if _, err := r.store.DB().ExecContext(ctx, `CREATE TRIGGER reject_running BEFORE UPDATE OF status ON sessions BEGIN SELECT RAISE(FAIL, 'status rejected'); END`); err != nil {
				t.Fatal(err)
			}
		}
		err := r.ReloadAgent(ctx, sess.ID, sess.UserID)
		if step == "status rejected" {
			if _, err := r.store.DB().ExecContext(ctx, "DROP TRIGGER reject_running"); err != nil {
				t.Fatal(err)
			}
		}
		stored, getErr := r.Get(ctx, sess.ID, sess.UserID)
		if getErr != nil || stored.AgentSessionID != "native" || stored.Cwd != sess.Cwd {
			t.Fatalf("%s: session identity changed: %+v %v", step, stored, getErr)
		}
		client, live := r.ACPClient(sess.ID, sess.UserID)
		if step == "success" {
			if err != nil || !live || client.SessionID() != "native" || stored.Status != store.SessionStatusRunning {
				t.Fatalf("retry: live=%v status=%s error=%v", live, stored.Status, err)
			}
			_ = client.Close()
		} else if err == nil || !strings.Contains(err.Error(), step) || live || stored.Status != store.SessionStatusFailed {
			t.Fatalf("%s: live=%v status=%s error=%v", step, live, stored.Status, err)
		}
	}
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	if len(daemon.requests) != 3 {
		t.Fatalf("configure calls=%d", len(daemon.requests))
	}
	for _, req := range daemon.requests {
		if req.ResumeSessionId != "native" || req.Cwd != sess.Cwd || req.AdapterCommand != "codex-acp" {
			t.Fatalf("wrong resume target: %q %q %q", req.ResumeSessionId, req.Cwd, req.AdapterCommand)
		}
	}
}

func TestEnsureACPDaemonConfiguration(t *testing.T) {
	for _, scenario := range []string{"restarted", "ready", "generating", "unavailable", "unauthenticated", "other precondition", "configure failure", "cancelled"} {
		t.Run(scenario, func(t *testing.T) {
			r := newTestRegistry(t)
			sess := store.Session{ID: "session", UserID: "u1", Kind: store.SessionKindACP, Mode: store.SessionModeDocker,
				Status: store.SessionStatusRunning, AgentType: "claude-code", AgentSessionID: "native", AgentVersion: "v0.65.5",
				Cwd: t.TempDir(), CreatedAt: time.Now()}
			if err := r.store.CreateSession(t.Context(), sess); err != nil {
				t.Fatal(err)
			}
			daemon := &recoveryDaemon{}
			switch scenario {
			case "ready", "generating":
				daemon.configured, daemon.generating = true, scenario == "generating"
			case "unavailable":
				daemon.statusErr = connect.NewError(connect.CodeUnavailable, errors.New("offline"))
			case "unauthenticated":
				daemon.statusErr = connect.NewError(connect.CodeUnauthenticated, errors.New("token rejected"))
			case "other precondition":
				daemon.statusErr = connect.NewError(connect.CodeFailedPrecondition, errors.New("other failure"))
			case "configure failure":
				daemon.configureErr = connect.NewError(connect.CodeInternal, errors.New("adapter failed"))
			}
			_, handler := brigadev1connect.NewAgentDaemonServiceHandler(daemon)
			server := httptest.NewServer(handler)
			defer server.Close()
			remote := acpremote.New(server.URL, sess.AgentSessionID, func() (string, error) { return "", nil })
			defer remote.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if scenario == "cancelled" {
				cancel()
			}
			restored, err := r.ensureACPDaemonConfigured(ctx, sess, remote)
			wantSuccess := scenario == "restarted" || scenario == "ready" || scenario == "generating"
			if (err == nil) != wantSuccess {
				t.Fatalf("restore error=%v", err)
			}
			stored, getErr := r.store.GetSession(t.Context(), sess.ID)
			if getErr != nil || stored.AgentSessionID != "native" || stored.Status != store.SessionStatusRunning || stored.Cwd != sess.Cwd {
				t.Fatalf("session changed: %+v error=%v", stored, getErr)
			}
			if wantSuccess {
				if restored.AgentVersion != "v0.67.2" || stored.AgentVersion != restored.AgentVersion {
					t.Fatalf("version not restored: %+v %+v", restored, stored)
				}
				if _, err := r.ensureACPDaemonConfigured(ctx, restored, remote); err != nil {
					t.Fatal(err)
				}
			} else if stored.AgentVersion != sess.AgentVersion {
				t.Fatal("failed recovery persisted a new version")
			}
			daemon.mu.Lock()
			defer daemon.mu.Unlock()
			wantConfigure := scenario == "restarted" || scenario == "configure failure"
			if len(daemon.requests) != 0 && !wantConfigure || len(daemon.requests) != 1 && wantConfigure {
				t.Fatalf("configure calls=%d", len(daemon.requests))
			}
			if wantConfigure {
				req := daemon.requests[0]
				if req.Reconfigure || req.ResumeSessionId != "native" || req.Cwd != sess.Cwd || req.AdapterCommand != "claude-agent-acp" {
					t.Fatalf("incorrect recovery configuration: %+v", req)
				}
			}
		})
	}
}

func TestUnconfiguredDaemonRecoveryEntryPoints(t *testing.T) {
	for _, entry := range []string{"ensure", "same experience"} {
		t.Run(entry, func(t *testing.T) {
			r := newTestRegistry(t)
			sess := store.Session{ID: "session", UserID: "u1", Kind: store.SessionKindACP, Mode: store.SessionModeDocker,
				Status: store.SessionStatusRunning, AgentType: "claude-code", AgentSessionID: "native", Cwd: t.TempDir(), CreatedAt: time.Now()}
			if err := r.store.CreateSession(t.Context(), sess); err != nil {
				t.Fatal(err)
			}
			daemon := &recoveryDaemon{}
			_, handler := brigadev1connect.NewAgentDaemonServiceHandler(daemon)
			server := httptest.NewServer(handler)
			defer server.Close()
			remote := acpremote.New(server.URL, sess.AgentSessionID, func() (string, error) { return "", nil })
			defer remote.Close()
			r.live[sess.ID] = &live{owner: sess.UserID, kind: sess.Kind, mode: sess.Mode, client: remote}
			if entry == "ensure" {
				var wg sync.WaitGroup
				for range 3 {
					wg.Go(func() {
						if got, ok := r.EnsureACPClient(t.Context(), sess.ID, sess.UserID); !ok || got != remote {
							t.Error("EnsureACPClient failed to recover the existing daemon")
						}
					})
				}
				wg.Wait()
			} else if _, err := r.SetExperience(t.Context(), sess.ID, sess.UserID, ""); err != nil {
				t.Fatal(err)
			}
			daemon.mu.Lock()
			defer daemon.mu.Unlock()
			if len(daemon.requests) != 1 {
				t.Fatalf("configure calls=%d, want one", len(daemon.requests))
			}
		})
	}
}

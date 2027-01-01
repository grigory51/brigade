package session

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	v1 "github.com/grigory51/brigade/backend/gen/go/brigade/v1"
	"github.com/grigory51/brigade/backend/internal/agent"
	"github.com/grigory51/brigade/backend/internal/daemonrpc"
	"github.com/grigory51/brigade/backend/internal/spawn"
	"github.com/grigory51/brigade/backend/internal/store"
)

// OneShotRequest не создаёт запись сессии. Контекст каждого запроса целиком задаёт вызывающий.
type OneShotRequest struct {
	UserID, AgentType, AuthProfile, Image string
	ModelID, Instruction, Prompt          string
}

type shadowHost interface {
	StartDaemon(context.Context, spawn.Spec, string, string) (string, error)
	ShadowCurrent(context.Context, spawn.Spec) (bool, error)
	RemoveShadow(context.Context, string, string) error
}

type shadowKey struct{ user, agent, profile, image string }

// Все изменения пула защищены Registry.mu вместе с учётом обычных контейнеров.
// Docker и RPC никогда не вызываются под этой блокировкой.
type shadowPool struct {
	host         shadowHost
	image, owner string
	idle         time.Duration
	limit        int
	runtimes     map[shadowKey]*shadowRuntime
	closed       bool
	wg           sync.WaitGroup
}

type shadowRuntime struct {
	spec   spawn.Spec
	auth   [32]byte
	conn   daemonrpc.Conn
	active int
	timer  *time.Timer
	// Ненулевой барьер только на время создания или удаления контейнера.
	changing    chan struct{}
	cancelStart context.CancelFunc
	startErr    error
	stale       bool
}

func (r *Registry) ConfigureShadowRuntime(idle time.Duration, limit int) {
	r.shadow.idle, r.shadow.limit = idle, limit
}

func (r *Registry) evictIdleShadowLocked() *shadowRuntime {
	for key, rt := range r.shadow.runtimes {
		if rt.active == 0 && rt.changing == nil {
			r.retireShadowLocked(key, rt)
			return rt
		}
	}
	return nil
}

func (r *Registry) ensureContainerCapacity(ctx context.Context, userID string, kind store.SessionKind) error {
	r.mu.Lock()
	if !r.atContainerLimitLocked(userID, kind) {
		r.mu.Unlock()
		return nil
	}
	rt := r.evictIdleShadowLocked()
	if rt == nil {
		r.mu.Unlock()
		return ErrContainerLimitReached
	}
	done := rt.changing
	r.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-done:
		if r.atContainerLimit(userID, kind) {
			return ErrContainerLimitReached
		}
		return nil
	}
}

func (r *Registry) acquireShadow(ctx context.Context, key shadowKey, digest [32]byte) (*shadowRuntime, error) {
	p := &r.shadow
	for attempts := 0; ; attempts++ {
		if attempts > 8 {
			return nil, errors.New("session: shadow runtime unavailable")
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		r.mu.Lock()
		if p.closed {
			r.mu.Unlock()
			return nil, errors.New("session: registry closed")
		}
		rt := p.runtimes[key]
		if rt == nil {
			if r.atContainerLimitLocked(key.user, store.SessionKindACP) {
				// Не оставляем последний слот за неиспользуемым runtime другого профиля.
				rt = r.evictIdleShadowLocked()
				if rt == nil {
					r.mu.Unlock()
					return nil, ErrContainerLimitReached
				}
			} else {
				rt = &shadowRuntime{auth: digest, changing: make(chan struct{}), spec: spawn.Spec{
					Ephemeral: true, SessionID: uuid.NewString(), UserID: key.user, Image: key.image,
					Layers: agent.Get(key.agent).LayersFor(store.SessionKindACP),
				}}
				p.runtimes[key] = rt
				p.wg.Add(1)
				startCtx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
				rt.cancelStart = cancel
				go r.startShadow(startCtx, key, rt)
			}
		}
		if done := rt.changing; done != nil {
			r.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-done:
				if rt.startErr != nil {
					return nil, rt.startErr
				}
				continue
			}
		}
		if rt.auth != digest || rt.stale {
			rt.stale = true
			if rt.active > 0 {
				r.mu.Unlock()
				return nil, errors.New("session: предыдущий runtime завершает запросы, повторите позже")
			}
			r.retireShadowLocked(key, rt)
			r.mu.Unlock()
			continue
		}
		if p.limit > 0 && rt.active >= p.limit {
			r.mu.Unlock()
			return nil, errors.New("session: достигнут лимит параллельных запусков")
		}
		if rt.timer != nil {
			rt.timer.Stop()
			rt.timer = nil
		}
		rt.active++
		r.mu.Unlock()
		current, err := p.host.ShadowCurrent(ctx, rt.spec)
		if err != nil {
			r.releaseShadow(key, rt, false)
			return nil, err
		}
		if current {
			return rt, nil
		}
		r.releaseShadow(key, rt, true)
	}
}

// Отмена промежуточного inline-запроса не отменяет холодный старт для следующего.
func (r *Registry) startShadow(ctx context.Context, key shadowKey, rt *shadowRuntime) {
	defer r.shadow.wg.Done()
	spec := rt.spec
	spec.Hostname = r.userHostname(ctx, key.user)
	addr, err := r.shadow.host.StartDaemon(ctx, spec, spec.SessionID, r.shadow.owner)
	r.mu.Lock()
	defer r.mu.Unlock()
	rt.cancelStart()
	rt.cancelStart = nil
	rt.startErr = err
	close(rt.changing)
	rt.changing = nil
	if err != nil || r.shadow.closed {
		r.retireShadowLocked(key, rt)
		return
	}
	rt.conn = daemonrpc.Dial(addr, "shadow", r.daemonTokenFn(spec.SessionID))
	r.armShadowLocked(key, rt, r.shadow.idle)
}

func (r *Registry) armShadowLocked(key shadowKey, rt *shadowRuntime, delay time.Duration) {
	var timer *time.Timer
	timer = time.AfterFunc(delay, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if rt.timer == timer && rt.active == 0 && rt.changing == nil && r.shadow.runtimes[key] == rt {
			r.retireShadowLocked(key, rt)
		}
	})
	rt.timer = timer
}

func (r *Registry) releaseShadow(key shadowKey, rt *shadowRuntime, broken bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rt.active--
	rt.stale = rt.stale || broken
	if rt.active == 0 {
		if rt.stale || r.shadow.closed {
			r.retireShadowLocked(key, rt)
		} else {
			r.armShadowLocked(key, rt, r.shadow.idle)
		}
	}
}

func (r *Registry) retireShadowLocked(key shadowKey, rt *shadowRuntime) {
	if rt.timer != nil {
		rt.timer.Stop()
		rt.timer = nil
	}
	rt.changing = make(chan struct{})
	r.shadow.wg.Add(1)
	go func() {
		defer r.shadow.wg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		err := r.shadow.host.RemoveShadow(ctx, r.shadow.owner, rt.spec.SessionID)
		r.mu.Lock()
		defer r.mu.Unlock()
		close(rt.changing)
		rt.changing = nil
		if err == nil {
			delete(r.shadow.runtimes, key)
		} else {
			log.Printf("session: remove shadow runtime %s: %v", rt.spec.SessionID, err)
			rt.stale = true
			if !r.shadow.closed {
				r.armShadowLocked(key, rt, 10*time.Second)
			}
		}
	}()
}

// Shutdown ждёт сохранения обновлённых credentials и статуса черновика.
func (r *Registry) beginShadowRun(id string, cancel context.CancelFunc) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.shadow.closed {
		return errors.New("session: registry closed")
	}
	if r.shadowCancels == nil {
		r.shadowCancels = make(map[string]context.CancelFunc)
	}
	r.shadowCancels[id] = cancel
	r.shadow.wg.Add(1)
	return nil
}

func (r *Registry) endShadowRun(id string) {
	r.mu.Lock()
	cancel := r.shadowCancels[id]
	delete(r.shadowCancels, id)
	r.mu.Unlock()
	cancel()
	r.shadow.wg.Done()
}

func (r *Registry) closeShadowPool() {
	r.mu.Lock()
	r.shadow.closed = true
	for _, cancel := range r.shadowCancels {
		cancel()
	}
	for key, rt := range r.shadow.runtimes {
		if rt.cancelStart != nil {
			rt.cancelStart()
		} else if rt.changing == nil && rt.active == 0 {
			r.retireShadowLocked(key, rt)
		}
	}
	r.mu.Unlock()
	r.shadow.wg.Wait()
}

// RunOneShot выполняет один независимый запрос без видимой сессии и истории.
func (r *Registry) RunOneShot(ctx context.Context, req OneShotRequest) (string, error) {
	resp, err := r.oneShot(ctx, req, false)
	if err != nil {
		return "", err
	}
	if resp.Text == "" {
		return "", errors.New("session: агент не вернул текст ответа")
	}
	return resp.Text, nil
}

func (r *Registry) oneShot(ctx context.Context, req OneShotRequest, modelsOnly bool) (*v1.DaemonOneShotResponse, error) {
	if r.mode != store.SessionModeDocker || r.shadow.host == nil {
		return nil, errors.New("session: on-demand Docker runtime required")
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	runID := uuid.NewString()
	if err := r.beginShadowRun(runID, cancel); err != nil {
		cancel()
		return nil, err
	}
	defer r.endShadowRun(runID)
	if req.Image == "" {
		req.Image = r.shadow.image
	}
	key := shadowKey{req.UserID, req.AgentType, req.AuthProfile, req.Image}
	credential, err := r.shadowCredential(ctx, key)
	if err != nil {
		return nil, err
	}
	key.profile = credential.ID
	msg := &v1.DaemonOneShotRequest{
		RunId:          runID,
		AdapterCommand: agent.Get(key.agent).CommandFor(store.SessionKindACP),
		SystemPrompt:   req.Instruction, ModelId: req.ModelID, Prompt: req.Prompt, ModelsOnly: modelsOnly,
	}
	switch credential.AuthProfile {
	case "claude-token":
		msg.OauthToken = credential.Secret
	case "api-key":
		msg.CodexApiKey = credential.Secret
	case "chatgpt":
		msg.CodexAuthJson = []byte(credential.Secret)
	default:
		return nil, errors.New("session: неизвестный профиль авторизации")
	}
	digest := sha256.Sum256([]byte(credential.AuthProfile + "\x00" + credential.Secret))
	rt, err := r.acquireShadow(ctx, key, digest)
	if err != nil {
		return nil, err
	}
	broken := false
	defer func() { r.releaseShadow(key, rt, broken) }()
	// Холодный старт мог совпасть с удалением или перепривязкой подключения.
	current, err := r.shadowCredential(ctx, key)
	if err != nil || current.Secret != credential.Secret || current.AuthProfile != credential.AuthProfile {
		broken = ctx.Err() == nil
		return nil, errors.New("session: подключение агента изменилось, повторите запрос")
	}
	resp, err := rt.prompt(ctx, msg)
	if err != nil {
		// Не повторяем prompt: при обрыве связи запрос мог дойти до провайдера.
		switch connect.CodeOf(err) {
		case connect.CodeUnavailable, connect.CodeUnauthenticated, connect.CodeUnimplemented:
			broken = true
		}
		return nil, err
	}
	broken = resp.Msg.DiscardRuntime
	if next := resp.Msg.RotatedCodexAuthJson; len(next) > 0 {
		broken = true
		if credential.AuthProfile != "chatgpt" || len(next) > 1<<20 || !json.Valid(next) {
			return nil, errors.New("session: invalid rotated credential")
		}
		saveCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stop()
		if err := r.store.RotateCodexCredential(saveCtx, key.user, key.profile, credential.Secret, string(next)); err != nil {
			return nil, fmt.Errorf("session: save rotated credential: %w", err)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if resp.Msg.Failure != "" {
		return nil, errors.New(resp.Msg.Failure)
	}
	return resp.Msg, nil
}

// После отмены демон должен вернуть статус очистки и, при ротации, новый auth.json.
// Прерываем конкретный процесс, оставляя канал ответа открытым.
func (rt *shadowRuntime) prompt(ctx context.Context, msg *v1.DaemonOneShotRequest) (*connect.Response[v1.DaemonOneShotResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rpcCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	stop := context.AfterFunc(ctx, func() {
		cleanup, finish := context.WithTimeout(rpcCtx, 5*time.Second)
		defer finish()
		defer cancel()
		for {
			_, err := rt.conn.RPC.CancelOneShot(cleanup, daemonrpc.Req(rt.conn.Sign(), &v1.DaemonCancelOneShotRequest{RunId: msg.RunId}))
			if connect.CodeOf(err) != connect.CodeNotFound {
				<-cleanup.Done()
				return
			}
			// Отмена может прийти до регистрации запуска на второй HTTP-связи.
			select {
			case <-cleanup.Done():
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
	})
	defer stop()
	resp, err := rt.conn.RPC.RunOneShot(rpcCtx, daemonrpc.Req(rt.conn.Sign(), msg))
	if err != nil && rpcCtx.Err() != nil {
		// Истёк срок подтверждения отмены: состояние процесса неизвестно.
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	return resp, err
}

func (r *Registry) shadowCredential(ctx context.Context, key shadowKey) (store.AgentConnection, error) {
	var empty store.AgentConnection
	selected := agent.Get(key.agent)
	if selected.ID != key.agent || selected.CommandFor(store.SessionKindACP) == "" {
		return empty, errors.New("session: выбранный агент не поддерживает ACP")
	}
	item, err := r.store.GetAgentConnection(ctx, key.user, key.profile)
	if errors.Is(err, store.ErrNotFound) {
		settings, err := r.store.GetUserSettings(ctx, key.user)
		if err != nil {
			return empty, err
		}
		if key.profile == "" {
			key.profile = "claude-token"
			if selected.ID == agent.Codex.ID {
				key.profile = settings.CodexDefaultProfile
				if key.profile == "" {
					key.profile = "chatgpt"
					if settings.CodexAuthJSON == "" && settings.CodexAPIKey != "" {
						key.profile = "api-key"
					}
				}
			}
		}
		item = store.AgentConnection{ID: key.profile, AgentType: selected.ID, AuthProfile: key.profile}
		switch key.profile {
		case "claude-token":
			item.Secret = settings.ClaudeToken
		case "api-key":
			item.Secret = settings.CodexAPIKey
		case "chatgpt":
			item.Secret = settings.CodexAuthJSON
		default:
			return empty, errors.New("session: подключение агента не найдено")
		}
	} else if err != nil {
		return empty, err
	}
	if item.AgentType != selected.ID || item.Secret == "" || (selected.ID == agent.Claude.ID) != (item.AuthProfile == "claude-token") {
		return empty, errors.New("session: выбранное подключение агента недоступно")
	}
	return item, nil
}

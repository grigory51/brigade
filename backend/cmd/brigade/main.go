// Команда brigade — точка входа сервиса: загрузка конфига, открытие SQLite,
// сборка доменов (auth, реестр сессий, спавнер) и подъём HTTP-сервера с
// ConnectRPC-хендлерами, WS-терминалом, AG-UI-транспортом (SSE) и встроенным фронтендом.
package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"connectrpc.com/connect"
	"github.com/spf13/cobra"

	"github.com/grigory51/brigade/backend/gen/go/brigade/v1/brigadev1connect"
	"github.com/grigory51/brigade/backend/internal/acpdaemon"
	"github.com/grigory51/brigade/backend/internal/agentimage"
	"github.com/grigory51/brigade/backend/internal/auth"
	"github.com/grigory51/brigade/backend/internal/codexlogin"
	"github.com/grigory51/brigade/backend/internal/coding"
	"github.com/grigory51/brigade/backend/internal/config"
	"github.com/grigory51/brigade/backend/internal/httpaccess"
	"github.com/grigory51/brigade/backend/internal/imagebuild"
	"github.com/grigory51/brigade/backend/internal/linkpreview"
	"github.com/grigory51/brigade/backend/internal/memory"
	"github.com/grigory51/brigade/backend/internal/notify"
	"github.com/grigory51/brigade/backend/internal/plugin"
	"github.com/grigory51/brigade/backend/internal/preview"
	"github.com/grigory51/brigade/backend/internal/runtimecfg"
	"github.com/grigory51/brigade/backend/internal/secret"
	"github.com/grigory51/brigade/backend/internal/session"
	"github.com/grigory51/brigade/backend/internal/spawn"
	"github.com/grigory51/brigade/backend/internal/store"
	telegramsvc "github.com/grigory51/brigade/backend/internal/telegram"
	aguitransport "github.com/grigory51/brigade/backend/internal/transport/agui"
	connectsvc "github.com/grigory51/brigade/backend/internal/transport/connect"
	"github.com/grigory51/brigade/backend/internal/transport/filedownload"
	"github.com/grigory51/brigade/backend/internal/transport/termws"
	"github.com/grigory51/brigade/backend/internal/transport/tunnel"
	"github.com/grigory51/brigade/backend/internal/web"
)

var buildVersion = "dev"

func main() {
	configPath := defaultConfigPath()
	root := &cobra.Command{
		Use:          "brigade",
		Short:        "brigade — запуск кодинг-агентов в сессиях (сервер + встроенный фронтенд)",
		SilenceUsage: true,
		// Без подкоманды — запуск основного сервиса.
		RunE: func(_ *cobra.Command, _ []string) error {
			return runServer(configPath)
		},
	}
	root.PersistentFlags().StringVar(&configPath, "config", configPath, "path to the YAML config file")
	root.AddCommand(newDumpCommand(&configPath))
	root.AddCommand(newUserCommand(&configPath))
	root.AddCommand(newPluginCommand(&configPath))

	// Субкоманда демона ACP: pid1 контейнера сессии, durable-relay адаптера
	// (internal/acpdaemon). Тот же бинарь; конфиг демона — из env, без brigade-конфига.
	root.AddCommand(&cobra.Command{
		Use:   "acp-agent",
		Short: "durable ACP-демон: pid1 контейнера сессии (конфиг из env)",
		RunE: func(_ *cobra.Command, _ []string) error {
			os.Exit(acpdaemon.Main(buildVersion))
			return nil
		},
	})

	// Субкоманда десктоп-режима: локальный запуск «в один клик» (Brigade.app). Готовит
	// пер-пользовательский конфиг/данные и открывает нативное окно на localhost.
	root.AddCommand(&cobra.Command{
		Use:   "desktop",
		Short: "локальный запуск в нативном окне (для Brigade.app)",
		RunE: func(_ *cobra.Command, _ []string) error {
			runDesktop()
			return nil
		},
	})

	if err := root.Execute(); err != nil {
		os.Exit(1)
	}
}

func defaultConfigPath() string {
	if path := os.Getenv("BRIGADE_CONFIG"); path != "" {
		return path
	}
	return "config.yaml"
}

// runServer запускает основной сервис brigade: конфиг → SQLite → домены → HTTP-сервер
// с ConnectRPC-хендлерами, WS-терминалом, AG-UI (SSE) и встроенным фронтендом.
func runServer(configPath string) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		log.Fatalf("brigade: config: %v", err)
	}

	// Шифрование секретных полей БД (токен Claude, ключ памяти) ключом из jwt.secret.
	fieldCipher := secret.NewCipher(cfg.JWT.Secret)

	st, err := store.Open(cfg.SQLitePath, fieldCipher)
	if err != nil {
		log.Fatalf("brigade: store: %v", err)
	}
	defer st.Close()

	ctx := context.Background()

	// Авторизация: сервис JWT/refresh, сидирование стартового пользователя и
	// процессное хранилище одноразовых WS-тикетов.
	authSvc := auth.NewService(st.DB(), cfg.JWT.Secret, cfg.JWT.AccessTTL, cfg.JWT.RefreshTTL)
	if err := authSvc.EnsureSeedUser(ctx, cfg.Seed.Username, cfg.Seed.Password); err != nil {
		log.Fatalf("brigade: seed user: %v", err)
	}
	var oidcLogin *auth.OIDC
	if cfg.Auth.OIDC.Enabled() {
		oidcLogin, err = auth.NewOIDC(ctx, authSvc, auth.OIDCConfig{
			Issuer: cfg.Auth.OIDC.Issuer, ClientID: cfg.Auth.OIDC.ClientID, ClientSecret: cfg.Auth.OIDC.ClientSecret,
			RedirectURL: cfg.Auth.OIDC.RedirectURL, Scopes: cfg.Auth.OIDC.Scopes, RoleClaim: cfg.Auth.OIDC.RoleClaim,
			RequiredRole: cfg.Auth.OIDC.RequiredRole, UsernameClaim: cfg.Auth.OIDC.UsernameClaim,
		})
		if err != nil {
			log.Fatalf("brigade: OIDC: %v", err)
		}
	}
	tickets := auth.NewTicketStore()

	// Режим исполнения сессий: в серверной инсталляции — из конфига, в десктопной поверх
	// него ложатся настройки из интерфейса (файл рядом с конфигом). Спавнер создаётся один
	// раз, поэтому смена режима применяется перезапуском приложения.
	runtimeStore := runtimecfg.NewStore(desktopRuntimePath)
	dockerContext := applyRuntimeSettings(cfg, runtimeStore)
	runtimeSvc := runtimecfg.NewService(runtimeStore, string(cfg.Mode), dockerContext, spawn.PingDocker)

	// Спавнер выбирается по режиму инстанса (BRIGADE_MODE): local — pty в
	// хост-процессе, docker — контейнер на сессию. Все сессии наследуют этот режим.
	spawner, closeSpawner, err := buildSpawner(cfg.Mode, cfg.AgentImage)
	if err != nil {
		// В десктопном приложении docker может быть не установлен или не запущен, а режим
		// переключается из интерфейса. Падать нельзя: пользователь остался бы с
		// незапускающимся приложением и без доступа к настройкам, чтобы вернуть local.
		// Откатываемся, причину показывает раздел «Среда агента».
		if !runtimeStore.Editable() {
			log.Fatalf("brigade: spawner: %v", err)
		}
		log.Printf("brigade: docker недоступен (%v) — сессии идут локально", err)
		cfg.Mode = config.ModeLocal
		runtimeSvc.SetRunningMode(string(config.ModeLocal))
		spawner, closeSpawner, err = buildSpawner(config.ModeLocal, cfg.AgentImage)
		if err != nil {
			log.Fatalf("brigade: spawner: %v", err)
		}
	}
	defer closeSpawner()

	// Публикация dev-серверов сессий: HMAC-токены регистрации, реестр preview и
	// конфигурация публичных URL. Сервис создаётся всегда (даже при выключенном
	// preview) — зависимые компоненты не проверяют nil.
	previewSvc := preview.NewService(previewConfig(cfg), []byte(cfg.JWT.Secret))

	// Личная память: пер-юзерные git-репозитории заметок. Настройки/креды — из store
	// (per-user), базовый каталог рабочих копий — из конфига.
	memorySvc := memory.NewService(cfg.Memory.Dir, st, authSvc)
	// ssh-agent'ы пользователей держат их ключи в памяти процесса — гасим вместе с сервисом.
	defer memorySvc.Close()

	// Персональные push-уведомления через ntfy: настройки (топик/токен/события) — из store
	// per-user. Реестр вешает уведомление о завершении turn'а через этот сервис.
	notifySvc := notify.New(st)

	// Образы контейнера агента: пользователь может держать свои (со своими инструментами)
	// и выбирать при создании сессии. Вне docker-режима спавнер не докерный — сервис
	// отвечает «недоступно», а сессии идут на хостовом окружении.
	var imageDocker agentimage.Docker
	var imageBuilder imagebuild.Builder
	if ds, ok := spawner.(*spawn.DockerSpawner); ok {
		imageDocker = ds
		switch cfg.ImageBuild.Backend {
		case "docker":
			imageBuilder = ds
		}
	}
	imagesSvc := agentimage.New(st, imageDocker, cfg.ImageQuotaBytes)
	imageBuilds, err := agentimage.NewBuilds(st, imagesSvc, imageBuilder, cfg.ImageBuild.Timeout, cfg.ImageBuild.MaxConcurrent)
	if err != nil {
		log.Fatalf("brigade: image builds: %v", err)
	}
	defer imageBuilds.Close()

	// Реестр живых сессий поверх store и спавнера. Режим фиксируется в каждой сессии;
	// подписочный токен Claude берётся per-user из store при создании сессии.
	registry := session.NewRegistry(st, spawner, store.SessionMode(cfg.Mode), cfg.WorkDir, cfg.AgentHomeDir, cfg.MaxContainers, previewSvc, notifySvc, authSvc, memorySvc)
	registry.ConfigureShadowRuntime(cfg.Shadow.Runtime.IdleTimeout, cfg.Shadow.Runtime.MaxConcurrentRuns)
	defer registry.Close()
	pluginManager := plugin.New(cfg.PluginsDir, st)
	if err := pluginManager.RegisterBundles(ctx, cfg.Plugins.Bundles); err != nil {
		log.Fatalf("brigade: managed plugins: %v", err)
	}

	// Восстановление живых сессий после рестарта: упавшие помечаются failed и не
	// прерывают старт.
	if err := registry.RestoreAll(ctx); err != nil {
		log.Fatalf("brigade: restore sessions: %v", err)
	}

	telegramMode := cfg.Telegram.Mode
	if desktopMode {
		telegramMode = "poll"
	}
	telegramSvc := telegramsvc.New(st, registry, imagesSvc, telegramMode, cfg.Telegram.WebhookURL, []byte(cfg.JWT.Secret))
	defer telegramSvc.Close()
	if err := telegramSvc.Start(ctx); err != nil {
		log.Fatalf("brigade: telegram: %v", err)
	}

	mux := http.NewServeMux()
	var containerIPs preview.ContainerIPs
	if ds, ok := spawner.(*spawn.DockerSpawner); ok {
		containerIPs = ds
	}
	previewResolver := preview.NewResolver(st, containerIPs)

	// ConnectRPC — основной API-слой brigade (типизированные unary-вызовы). Interceptor
	// кладёт пользователя в контекст из Bearer или cookie; обязательность авторизации
	// проверяет сам хендлер.
	interceptors := connect.WithInterceptors(authSvc.Interceptor())
	prov := aguiProvider{registry: registry}
	// perms разделяется SSE-прогоном /run (резолвер регистрирует ожидание) и
	// AcpService.ResolvePermission (доставляет решение) — создаётся здесь.
	perms := aguitransport.NewPermissionStore()

	authService := connectsvc.NewAuthService(authSvc, imagesSvc, runtimeSvc, desktopMode, buildVersion, cfg.Auth.PasswordEnabled, cfg.Auth.OIDC.Name, oidcLogin, strings.HasPrefix(cfg.Auth.OIDC.RedirectURL, "https://"))
	authService.SetImageBuilds(imageBuilds)
	var codexLoginRunner codexlogin.Runner = registry
	if desktopMode {
		// Desktop наследует host DNS/VPN; Docker VM может обходить split-tunnel.
		// Встроенный Codex CLI пишет credential во временный CODEX_HOME, после чего
		// тот сразу шифруется в store — среда будущей сессии здесь не важна.
		codexLoginRunner = codexlogin.LocalRunner{}
	}
	codexLoginSvc := codexlogin.New(st, codexLoginRunner)
	authService.SetCodexLogin(codexLoginSvc)
	mux.Handle(brigadev1connect.NewAuthServiceHandler(authService, interceptors))
	if oidcLogin != nil {
		mux.HandleFunc("GET /auth/oidc/start", authService.OIDCStartHandler)
		mux.HandleFunc("GET /auth/oidc/callback", authService.OIDCCallbackHandler)
	}
	mux.Handle(brigadev1connect.NewNotificationServiceHandler(connectsvc.NewNotificationService(st, notifySvc), interceptors))
	mux.Handle(brigadev1connect.NewResponseProfileServiceHandler(connectsvc.NewResponseProfileService(st), interceptors))
	mux.Handle(brigadev1connect.NewTelegramServiceHandler(connectsvc.NewTelegramService(telegramSvc), interceptors))
	// Десктоп-режим: авто-логин сид-пользователя без экрана входа (локальный
	// однопользовательский запуск). /desktop/auth ставит сессионные cookie и редиректит на SPA;
	// webview стартует именно с него (см. runDesktop). В серверном режиме ручка не подключается.
	if desktopMode {
		mux.HandleFunc("/desktop/auth", authService.DesktopLoginHandler(cfg.Seed.Username))
		mux.HandleFunc("GET /desktop/oidc/start", desktopEnvironments.OIDCStartHandler)
		mux.HandleFunc("GET /desktop/oidc/callback", desktopEnvironments.OIDCCallbackHandler)
		mux.HandleFunc("GET /desktop/oidc/done", desktopEnvironments.OIDCDoneHandler)
		mux.Handle(brigadev1connect.NewDesktopServiceHandler(connectsvc.NewDesktopService(desktopEnvironments), interceptors))
	}
	mux.Handle(brigadev1connect.NewSessionServiceHandler(connectsvc.NewSessionService(registry, tickets, previewSvc, imagesSvc, buildVersion), interceptors))
	mux.Handle(brigadev1connect.NewWorkspaceServiceHandler(connectsvc.NewWorkspaceService(registry), interceptors))
	mux.Handle(brigadev1connect.NewBrowserServiceHandler(connectsvc.NewBrowserService(registry), interceptors))
	mux.Handle(brigadev1connect.NewAgentServiceHandler(connectsvc.NewAgentService(st, codexLoginSvc), interceptors))
	// AcpService — управляющие вызовы ACP-чата (история/статус/workflow/отмена/опции/
	// permission-ответ). JWT-авторизация, как у прочих пользовательских сервисов.
	mux.Handle(brigadev1connect.NewAcpServiceHandler(connectsvc.NewAcpService(prov, registry, prov, perms), interceptors))
	// ArchiveService — чтение архива сессий (список + снимок истории для readonly).
	mux.Handle(brigadev1connect.NewArchiveServiceHandler(connectsvc.NewArchiveService(registry), interceptors))
	// MemoryService — личная память пользователя (список/чтение/создание заметок). JWT.
	mux.Handle(brigadev1connect.NewMemoryServiceHandler(connectsvc.NewMemoryService(memorySvc), interceptors))
	// McpService — персональные MCP-серверы и vault секретов для них. JWT.
	mux.Handle(brigadev1connect.NewMcpServiceHandler(connectsvc.NewMcpService(st), interceptors))
	pluginTarget := plugin.RuntimeTarget(cfg.Mode == config.ModeDocker)
	mux.Handle(brigadev1connect.NewPluginServiceHandler(connectsvc.NewPluginService(st, pluginManager, registry, pluginTarget), interceptors))
	codingService, err := coding.New(registry, st, cfg.Coding)
	if err != nil {
		log.Fatalf("brigade: coding: %v", err)
	}
	mux.Handle(brigadev1connect.NewCodingServiceHandler(connectsvc.NewCodingService(codingService), interceptors))
	mux.Handle("POST /api/plugins/upload", connectsvc.PluginUploadHandler(jwtVerifier{jwt: authSvc.JWT()}, pluginManager))
	mux.Handle(brigadev1connect.NewLinkPreviewServiceHandler(
		connectsvc.NewLinkPreviewService(linkpreview.New()), interceptors))
	// AgentBridgeService — вызовы ИЗ сессии (скилл в контейнере). БЕЗ JWT-интерсептора:
	// авторизация — per-session HMAC-токен, проверяется в самом хендлере.
	mux.Handle(brigadev1connect.NewAgentBridgeServiceHandler(connectsvc.NewAgentBridgeService(previewSvc, memorySvc, st)))

	// WS-терминал (Go 1.22 method+path routing). Аутентификация — по одноразовому
	// тикету в query; реестр отдаёт живой Handle сессии её владельцу.
	mux.Handle("/ws/terminal/{sessionId}", termws.Handler(tickets, registry))

	// WS вспомогательного шелла: параллельный терминал рядом с любой сессией (осмотр
	// рабочей директории руками). Шелл спавнится на подключение и живёт до его разрыва.
	mux.Handle("/ws/shell/{sessionId}", termws.ShellHandler(tickets, registry))
	mux.Handle("/ws/tunnel/{sessionId}/{port}", tunnel.Handler(tickets, previewResolver))

	// AG-UI потоковый turn: POST /api/ag-ui/run по SSE в формате стороннего @ag-ui/client.
	// Единственная сырая HTTP-ручка ACP — Connect не выражает этот потоковый протокол;
	// управляющие ручки живут в AcpService выше. Аутентификация — Bearer/cookie на запрос.
	aguitransport.Mux(mux, jwtVerifier{jwt: authSvc.JWT()}, prov, perms)
	// Файлы, созданные агентом, скачиваются из workspace только владельцем сессии.
	// Отдельная HTTP-ручка сохраняет streaming/range semantics обычной загрузки файла.
	mux.Handle("GET /api/sessions/{sessionId}/files/{path...}", filedownload.Handler(jwtVerifier{jwt: authSvc.JWT()}, registry))
	// Telegram webhook авторизуется отдельным secret header, который Telegram присылает
	// при setWebhook; пользовательского JWT у внешнего Bot API нет.
	mux.Handle("/api/telegram/", telegramSvc.Handler())

	// Встроенный SPA-фронтенд обслуживает все прочие пути.
	webHandler, err := web.Handler()
	if err != nil {
		log.Fatalf("brigade: web: %v", err)
	}
	mux.Handle("/", webHandler)

	// Preview-прокси оборачивает весь сервер: запросы на {sessionId}-{port}.{domain}
	// проксируются к dev-серверу сессии, остальные обслуживает mux.
	var handler http.Handler = mux
	if cfg.Preview.Enabled {
		handler = preview.Wrap(previewSvc.Config(), previewResolver, mux)
	}
	if desktopEnvironments != nil {
		handler = desktopEnvironments.Proxy(handler)
	}
	handler = httpaccess.Wrap("brigade", handler)

	// В desktop процессом управляет нативное окно, а не сигналы сервера.
	serverCtx := ctx
	if !desktopMode {
		var stop context.CancelFunc
		serverCtx, stop = signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stop()
	}
	log.Printf("brigade: mode=%s, listening on %s", cfg.Mode, listenURL(cfg.Addr))
	return serveHTTP(serverCtx, &http.Server{Addr: cfg.Addr, Handler: handler}, cfg.TLS)
}

// Оба listener должны остановиться до закрытия реестра, Docker-клиента и БД.
func serveHTTP(ctx context.Context, plain *http.Server, tls config.TLSConfig) error {
	servers := []*http.Server{plain}
	failed := make(chan error, 2)
	go func() { failed <- plain.ListenAndServe() }()
	if tls.Addr != "" {
		secure := &http.Server{Addr: tls.Addr, Handler: plain.Handler}
		servers = append(servers, secure)
		log.Printf("brigade: tls listening on %s", tls.Addr)
		go func() { failed <- secure.ListenAndServeTLS(tls.CertFile, tls.KeyFile) }()
	}
	var err error
	select {
	case <-ctx.Done():
	case err = <-failed:
	}
	// Долгоживущие SSE не должны исчерпать время остановки контейнера.
	drain, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, server := range servers {
		if shutdownErr := server.Shutdown(drain); shutdownErr != nil {
			if closeErr := server.Close(); closeErr != nil {
				log.Printf("brigade: close listener: %v", closeErr)
			}
		}
	}
	return err
}

// applyRuntimeSettings накладывает настройки режима из интерфейса на конфиг и возвращает
// применённый docker-контекст. В серверной инсталляции хранилище пустое — конфиг остаётся
// как есть. Контекст превращается в DOCKER_HOST: docker-клиент читает его из окружения
// (client.FromEnv), собственного механизма контекстов у библиотеки нет.
func applyRuntimeSettings(cfg *config.Config, store *runtimecfg.Store) string {
	if !store.Editable() {
		return ""
	}
	// Образ агента: приложение не собирает его локально, а конфиг создаётся один раз — у
	// установок, заведённых до появления поля, оно пустое.
	if cfg.AgentImage == "" {
		cfg.AgentImage = desktopAgentImage
	}
	settings, err := store.Read()
	if err != nil {
		log.Printf("brigade: настройки режима: %v", err)
		return ""
	}
	if settings.Mode != "" {
		cfg.Mode = config.Mode(settings.Mode)
	}
	if cfg.Mode != config.ModeDocker || settings.DockerContext == "" {
		return ""
	}
	host := runtimecfg.DockerHost(settings.DockerContext)
	if host == "" {
		log.Printf("brigade: docker-контекст %q не найден — используется контекст по умолчанию", settings.DockerContext)
		return ""
	}
	if err := os.Setenv("DOCKER_HOST", host); err != nil {
		log.Printf("brigade: DOCKER_HOST: %v", err)
		return ""
	}
	log.Printf("brigade: docker-контекст %s (%s)", settings.DockerContext, host)
	return settings.DockerContext
}

// buildSpawner создаёт спавнер по режиму инстанса и возвращает функцию его остановки
// (docker-клиент требует Close; local — no-op). Docker-режим проверяет достижимость
// демона (Ping): недоступен → фатально, инстанс с mode=docker без docker бессмыслен.
func buildSpawner(mode config.Mode, agentImage string) (spawn.Spawner, func(), error) {
	switch mode {
	case config.ModeDocker:
		ds, err := spawn.NewDockerSpawner(agentImage)
		if err != nil {
			return nil, nil, err
		}
		if err := ds.Ping(context.Background()); err != nil {
			_ = ds.Close()
			return nil, nil, fmt.Errorf("docker daemon unreachable: %w", err)
		}
		// Базовый образ нужен и как среда сессии, и как донор runtime-слоёв. Тянем его в
		// фоне: старт не должен ждать гигабайтную загрузку, а первая сессия дождётся сама
		// (EnsureImage идемпотентен и вызывается на пути спавна).
		go func() {
			if _, err := ds.EnsureImage(context.Background(), ds.BaseImage()); err != nil {
				log.Printf("brigade: образ агента %s недоступен: %v", ds.BaseImage(), err)
			}
		}()
		return ds, func() { _ = ds.Close() }, nil
	default:
		return spawn.NewLocalSpawner(), func() {}, nil
	}
}

// previewConfig собирает preview.Config из секции конфига, дополняя её фактическим
// портом listener'а: при https со встроенным TLS публичные URL указывают на
// TLS-listener, иначе — на plain-listener из Addr.
func previewConfig(cfg *config.Config) preview.Config {
	pc := preview.Config{
		Enabled:      cfg.Preview.Enabled,
		Mode:         cfg.Preview.Mode,
		Domain:       cfg.Preview.Domain,
		CookieHost:   cfg.Preview.CookieHost,
		Scheme:       cfg.Preview.Scheme,
		ExternalPort: cfg.Preview.ExternalPort,
		ListenPort:   addrPort(cfg.Addr),
		APIPort:      addrPort(cfg.Addr),
	}
	if pc.Scheme == "https" && cfg.TLS.Addr != "" {
		pc.ListenPort = addrPort(cfg.TLS.Addr)
	}
	return pc
}

// addrPort извлекает числовой порт из адреса вида "host:port" или ":port".
func addrPort(addr string) int {
	_, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return 0
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return 0
	}
	return port
}

// listenURL строит человекочитаемый http-URL из адреса прослушивания. Хост,
// непригодный для открытия в браузере (пустой или wildcard), заменяется на
// localhost; порт сохраняется.
func listenURL(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "http://" + addr
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "localhost"
	}
	return "http://" + net.JoinHostPort(host, port)
}

// jwtVerifier адаптирует *auth.JWT к aguitransport.TokenVerifier: проверяет access-JWT и
// отдаёт идентификатор пользователя (Subject) при валидном токене.
type jwtVerifier struct{ jwt *auth.JWT }

func (v jwtVerifier) Verify(token string) (userID string, ok bool) {
	claims, err := v.jwt.Verify(token)
	if err != nil {
		return "", false
	}
	return claims.Subject, true
}

// aguiProvider адаптирует реестр сессий к aguitransport.ClientProvider: AG-UI-транспорту
// нужен живой *acp.Client сессии, который удовлетворяет его интерфейс Bindable напрямую.
type aguiProvider struct{ registry *session.Registry }

func (p aguiProvider) Bindable(sessionID, userID string) (aguitransport.Bindable, bool) {
	c, ok := p.registry.ACPClient(sessionID, userID)
	if !ok {
		return nil, false
	}
	return c, true
}

// EnsureBindable — как Bindable, но пере-поднимает мёртвую среду агента перед turn'ом
// (см. session.Registry.EnsureACPClient).
func (p aguiProvider) EnsureBindable(ctx context.Context, sessionID, userID string) (aguitransport.Bindable, bool) {
	c, ok := p.registry.EnsureACPClient(ctx, sessionID, userID)
	if !ok {
		return nil, false
	}
	return c, true
}

// SessionWorkflows отдаёт workflow-запуски харнесса для панели фоновых задач,
// конвертируя session.WorkflowInfo в wire-форму транспорта.
func (p aguiProvider) SessionWorkflows(ctx context.Context, sessionID, userID string) ([]aguitransport.WorkflowInfo, bool) {
	list, ok := p.registry.Workflows(ctx, sessionID, userID)
	if !ok {
		return nil, false
	}
	out := make([]aguitransport.WorkflowInfo, len(list))
	for i, wf := range list {
		out[i] = aguitransport.WorkflowInfo{
			RunID:           wf.RunID,
			Name:            wf.Name,
			AgentsStarted:   wf.AgentsStarted,
			AgentsDone:      wf.AgentsDone,
			Done:            wf.Done,
			Active:          wf.Active,
			LastActivitySec: wf.LastActivitySec,
		}
	}
	return out, true
}

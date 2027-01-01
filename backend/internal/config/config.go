// Package config загружает конфигурацию brigade из YAML-файла с override через env.
// Источник истины — koanf: yaml-файл задаёт значения по умолчанию, переменные
// окружения с префиксом BRIGADE_ их перекрывают (вложенность через двойное подчёркивание).
package config

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/providers/env"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/v2"

	"github.com/grigory51/brigade/backend/internal/coding"
)

// Mode определяет, как инстанс спавнит агентов: local — процесс на хосте в pty;
// docker — отдельный контейнер на сессию. Это свойство инстанса, не сессии:
// пользователь его не выбирает, все сессии наследуют режим сервиса.
type Mode string

const (
	ModeLocal  Mode = "local"
	ModeDocker Mode = "docker"
)

// Config — полная конфигурация сервиса.
type Config struct {
	// Mode — режим спавна агентов инстанса (local|docker). Дефолт local.
	Mode Mode `koanf:"mode"`
	// Addr — адрес HTTP-сервера, например ":8080".
	Addr string `koanf:"addr"`

	SQLitePath string `koanf:"sqlite_path"`

	JWT  JWTConfig  `koanf:"jwt"`
	Seed SeedConfig `koanf:"seed"`
	Auth AuthConfig `koanf:"auth"`

	// WorkDir — корневая рабочая директория; для docker-сессий её подпапки
	// bind-mount'ятся в контейнеры.
	WorkDir string `koanf:"work_dir"`

	// MaxContainers — потолок на число одновременных docker-контейнеров (ACP —
	// контейнер на сессию, docker-CLI — общий на пользователя). Не задано (0) → дефолт
	// 16; отрицательное значение отключает лимит. Применяется только в docker-режиме.
	MaxContainers int `koanf:"max_containers"`
	Shadow        struct {
		Runtime struct {
			IdleTimeout       time.Duration `koanf:"idle_timeout"`
			MaxConcurrentRuns int           `koanf:"max_concurrent_runs"`
		} `koanf:"runtime"`
	} `koanf:"shadow"`

	// ClaudeHomeDir — базовый каталог на хосте для персональных ~/.claude
	// пользователей (docker-режим). brigade создаёт подкаталог <ClaudeHomeDir>/<userID>
	// и bind-mount'ит его в /home/agent/.claude во все контейнеры пользователя, чтобы
	// авторизация Claude (`/login`) была общей между его CLI- и ACP-сессиями. Пусто —
	// фича выключена (используется прежний named volume состояния по дереву сессий).
	ClaudeHomeDir string `koanf:"claude_home_dir"`
	// AgentHomeDir — agent-agnostic имя того же каталога. claude_home_dir остаётся
	// совместимым alias для существующих инсталляций.
	AgentHomeDir string `koanf:"agent_home_dir"`

	// AgentImage — образ контейнера агента по умолчанию (docker-режим). Он же донор
	// runtime-компонентов brigade для сессий на пользовательских образах. Пусто →
	// spawn.DefaultImage (локально собранный brigade/agent:latest); инсталляции,
	// которые образ не собирают, указывают здесь опубликованный.
	AgentImage string `koanf:"agent_image"`

	// ImageQuotaBytes — потолок на суммарный вес образов агента, добавленных ОДНИМ
	// пользователем (docker-режим). Образы тяжёлые и лежат на диске хоста, поэтому список
	// без предела забил бы его. Не задано (0) → дефолт 1 ГиБ; отрицательное значение
	// снимает ограничение.
	ImageQuotaBytes int64            `koanf:"image_quota_bytes"`
	ImageBuild      ImageBuildConfig `koanf:"image_build"`

	Preview  PreviewConfig  `koanf:"preview"`
	TLS      TLSConfig      `koanf:"tls"`
	Memory   MemoryConfig   `koanf:"memory"`
	Telegram TelegramConfig `koanf:"telegram"`
	// PluginsDir — кеш установленных MCPB bundles. Содержимое копируется в среду
	// сессии и версионируется по id/version.
	PluginsDir string        `koanf:"plugins_dir"`
	Plugins    PluginsConfig `koanf:"plugins"`
	Coding     coding.Config `koanf:"coding"`
}

// PluginsConfig задаёт доступные всем пользователям MCP Apps инстанса.
type PluginsConfig struct {
	Bundles []string `koanf:"bundles"`
}

// ImageBuildConfig задаёт сборщик пользовательских окружений инстанса.
type ImageBuildConfig struct {
	Backend       string        `koanf:"backend"`
	Timeout       time.Duration `koanf:"timeout"`
	MaxConcurrent int           `koanf:"max_concurrent"`
}

// TelegramConfig задаёт способ получения updates для всех пользовательских ботов
// инстанса. В desktop mode принудительно используется poll.
type TelegramConfig struct {
	Mode       string `koanf:"mode"`
	WebhookURL string `koanf:"webhook_url"`
}

// MemoryConfig — личная память пользователя (git-репо заметок). Источник истины — файлы.
// Репозиторий и креды — ПЕР-ЮЗЕРНЫЕ (задаются в настройках, хранятся в БД зашифрованными);
// здесь только базовый каталог рабочих копий.
type MemoryConfig struct {
	// Dir — база пер-юзерных рабочих копий: <Dir>/<userID>/... Env: BRIGADE_MEMORY__DIR.
	// Пусто → дефолт <home>/.brigade/memory.
	Dir string `koanf:"dir"`
}

// PreviewConfig — публикация dev-серверов сессий через встроенный L7-прокси.
// Запрос на {sessionId}-{port}.{Domain} проксируется к соответствующему порту сессии
// (local — 127.0.0.1, docker — IP контейнера); маршрут детерминирован и не требует
// регистрации.
type PreviewConfig struct {
	Enabled bool `koanf:"enabled"`
	// Mode — способ адресации preview:
	//   - "subdomain" (дефолт): {sessionId}-{port}.{Domain} — требует wildcard-DNS;
	//   - "cookie": один хост CookieHost, выбор сессии/порта через cookie
	//     (?id=<id>-<port> ставит cookie и редиректит) — для сред без wildcard
	//     (например, netbird expose, где wildcard-поддомены не поддержаны).
	Mode string `koanf:"mode"`
	// Domain — базовый домен preview-поддоменов (mode=subdomain): "localhost" для
	// разработки (браузеры резолвят *.localhost сами) либо домен с wildcard-DNS.
	Domain string `koanf:"domain"`
	// CookieHost — хост cookie-режима целиком (mode=cookie), напр.
	// "preview.brigade.example.com". Один хост обслуживает по одному активному
	// dev-серверу на браузер.
	CookieHost string `koanf:"cookie_host"`
	// Scheme — схема публичных preview-URL (http|https). https предполагает
	// TLS-терминацию: встроенную (TLS.Addr) либо внешнюю.
	Scheme string `koanf:"scheme"`
	// ExternalPort — порт в публичных preview-URL, если он отличается от порта
	// прослушивания (например, 443 при внешнем TLS-терминаторе). 0 — использовать
	// порт из Addr (или TLS.Addr при scheme=https со встроенным TLS).
	ExternalPort int `koanf:"external_port"`
}

// TLSConfig — встроенная TLS-терминация всего сервера (UI, API и preview-поддомены).
// Сертификат должен покрывать и сам домен, и wildcard preview-поддоменов
// (SAN: domain + *.domain — wildcard сам по себе корень не покрывает).
type TLSConfig struct {
	// Addr — адрес HTTPS-listener'а, например ":443". Пусто — TLS выключен.
	// Plain-listener на Addr при этом продолжает работать (локальный доступ).
	Addr     string `koanf:"addr"`
	CertFile string `koanf:"cert_file"`
	KeyFile  string `koanf:"key_file"`
}

type JWTConfig struct {
	// Secret — ключ подписи JWT. Задаётся через env в проде.
	Secret string `koanf:"secret"`
	// AccessTTL — TTL access-токена (короткий).
	AccessTTL time.Duration `koanf:"access_ttl"`
	// RefreshTTL — TTL refresh-токена.
	RefreshTTL time.Duration `koanf:"refresh_ttl"`
}

type AuthConfig struct {
	PasswordEnabled bool       `koanf:"password_enabled"`
	OIDC            OIDCConfig `koanf:"oidc"`
}

type OIDCConfig struct {
	Issuer        string   `koanf:"issuer"`
	ClientID      string   `koanf:"client_id"`
	ClientSecret  string   `koanf:"client_secret"`
	RedirectURL   string   `koanf:"redirect_url"`
	Name          string   `koanf:"name"`
	Scopes        []string `koanf:"scopes"`
	RoleClaim     string   `koanf:"role_claim"`
	RequiredRole  string   `koanf:"required_role"`
	UsernameClaim string   `koanf:"username_claim"`
}

func (c OIDCConfig) Enabled() bool { return c.Issuer != "" }

// SeedConfig — стартовый пользователь, создаётся при первом запуске, если БД пуста.
type SeedConfig struct {
	Username string `koanf:"username"`
	Password string `koanf:"password"`
}

// Load читает конфиг из указанного yaml-файла и применяет env-override (префикс BRIGADE_).
func Load(path string) (*Config, error) {
	k := koanf.New(".")

	if err := k.Load(file.Provider(path), yaml.Parser()); err != nil {
		return nil, fmt.Errorf("config: load file %q: %w", path, err)
	}

	// BRIGADE_JWT__SECRET → jwt.secret: префикс снимается, двойное подчёркивание
	// заменяется разделителем уровней, имя приводится к нижнему регистру.
	err := k.Load(env.Provider("BRIGADE_", ".", func(s string) string {
		s = strings.TrimPrefix(s, "BRIGADE_")
		s = strings.ReplaceAll(s, "__", ".")
		return strings.ToLower(s)
	}), nil)
	if err != nil {
		return nil, fmt.Errorf("config: load env: %w", err)
	}

	cfg := Config{Auth: AuthConfig{PasswordEnabled: true}}
	if err := k.Unmarshal("", &cfg); err != nil {
		return nil, fmt.Errorf("config: unmarshal: %w", err)
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	return &cfg, nil
}

// Validate проверяет согласованность загруженной конфигурации. Цель — поймать
// заведомо нерабочие значения на старте, а не при первом обращении к ним.
func (c *Config) Validate() error {
	if c.Coding.Endpoints == nil {
		c.Coding = coding.DefaultConfig()
	}
	if c.ImageBuild.Backend == "" {
		c.ImageBuild.Backend = "docker"
	}
	if c.ImageBuild.Backend != "docker" {
		return fmt.Errorf("config: неизвестный image_build.backend %q", c.ImageBuild.Backend)
	}
	if c.ImageBuild.Timeout == 0 {
		c.ImageBuild.Timeout = 30 * time.Minute
	}
	if c.ImageBuild.MaxConcurrent == 0 {
		c.ImageBuild.MaxConcurrent = 2
	}
	if c.ImageBuild.Timeout < 0 || c.ImageBuild.MaxConcurrent < 1 {
		return fmt.Errorf("config: image_build.timeout и max_concurrent должны быть положительными")
	}
	// Пустой mode трактуем как local (дефолт), явный недопустимый — ошибка.
	switch c.Mode {
	case "":
		c.Mode = ModeLocal
	case ModeLocal, ModeDocker:
	default:
		return fmt.Errorf("config: недопустимый mode %q (ожидается %q или %q)", c.Mode, ModeLocal, ModeDocker)
	}

	if c.Addr == "" {
		return fmt.Errorf("config: addr не задан")
	}
	// Лимит контейнеров: отсутствующее поле koanf даёт 0 — трактуем как дефолт 16.
	// Отключить лимит можно отрицательным значением (registry.atContainerLimit: <=0 —
	// без лимита).
	if c.MaxContainers == 0 {
		c.MaxContainers = 16
	}
	if c.Shadow.Runtime.IdleTimeout < 0 || c.Shadow.Runtime.MaxConcurrentRuns < 0 {
		return fmt.Errorf("config: shadow.runtime: idle_timeout и max_concurrent_runs не могут быть отрицательными")
	}
	if c.Shadow.Runtime.IdleTimeout == 0 {
		c.Shadow.Runtime.IdleTimeout = 30 * time.Minute
	}
	if c.Shadow.Runtime.MaxConcurrentRuns == 0 {
		c.Shadow.Runtime.MaxConcurrentRuns = 4
	}
	// Квота образов: как и лимит контейнеров, 0 — дефолт, отрицательное — без ограничения
	// (agentimage трактует <= 0 как «не проверять»).
	if c.ImageQuotaBytes == 0 {
		c.ImageQuotaBytes = 1 << 30
	}
	if c.SQLitePath == "" {
		return fmt.Errorf("config: sqlite_path не задан")
	}
	if c.WorkDir == "" {
		return fmt.Errorf("config: work_dir не задан")
	}
	// work_dir приводим к абсолютному пути: ACP-агент отвергает относительный cwd, а в
	// docker-режиме относительный путь некорректен для bind-mount. Нормализуем здесь, у
	// источника дефолта.
	if abs, err := filepath.Abs(c.WorkDir); err != nil {
		return fmt.Errorf("config: resolve work_dir %q: %w", c.WorkDir, err)
	} else {
		c.WorkDir = abs
	}

	// claude_home_dir (если задан) — абсолютный путь: это источник для bind-mount на
	// хост-демон docker, относительный путь некорректен.
	if c.AgentHomeDir == "" {
		c.AgentHomeDir = c.ClaudeHomeDir
	}
	if c.AgentHomeDir != "" {
		abs, err := filepath.Abs(c.AgentHomeDir)
		if err != nil {
			return fmt.Errorf("config: resolve agent_home_dir %q: %w", c.AgentHomeDir, err)
		}
		c.AgentHomeDir = abs
	}

	if c.JWT.Secret == "" {
		return fmt.Errorf("config: jwt.secret не задан")
	}
	if c.JWT.AccessTTL <= 0 {
		return fmt.Errorf("config: jwt.access_ttl должен быть положительным")
	}
	if c.JWT.RefreshTTL <= 0 {
		return fmt.Errorf("config: jwt.refresh_ttl должен быть положительным")
	}
	// Refresh-токен живёт дольше access-токена; иначе обновление теряет смысл.
	if c.JWT.RefreshTTL <= c.JWT.AccessTTL {
		return fmt.Errorf("config: jwt.refresh_ttl (%s) должен быть больше jwt.access_ttl (%s)", c.JWT.RefreshTTL, c.JWT.AccessTTL)
	}

	if c.Auth.PasswordEnabled {
		if c.Seed.Username == "" {
			return fmt.Errorf("config: seed.username не задан")
		}
		if c.Seed.Password == "" {
			return fmt.Errorf("config: seed.password не задан")
		}
	}
	if !c.Auth.PasswordEnabled && !c.Auth.OIDC.Enabled() {
		return fmt.Errorf("config: хотя бы один способ входа должен быть включён")
	}
	if c.Auth.OIDC.Enabled() {
		oidc := &c.Auth.OIDC
		if oidc.ClientID == "" || oidc.RedirectURL == "" || oidc.RequiredRole == "" {
			return fmt.Errorf("config: auth.oidc требует client_id, redirect_url и required_role")
		}
		issuer, err := url.Parse(oidc.Issuer)
		if err != nil || issuer.Scheme != "https" || issuer.Host == "" || issuer.RawQuery != "" || issuer.Fragment != "" {
			return fmt.Errorf("config: auth.oidc.issuer должен быть HTTPS origin")
		}
		oidc.Issuer = strings.TrimSuffix(oidc.Issuer, "/")
		redirect, err := url.Parse(oidc.RedirectURL)
		if err != nil || redirect.Host == "" || (redirect.Scheme != "https" && !(redirect.Scheme == "http" && redirect.Hostname() == "127.0.0.1")) {
			return fmt.Errorf("config: auth.oidc.redirect_url должен быть HTTPS URL")
		}
		if oidc.Name == "" {
			oidc.Name = issuer.Hostname()
		}
		if oidc.RoleClaim == "" {
			oidc.RoleClaim = "urn:zitadel:iam:org:project:roles"
		}
		if oidc.UsernameClaim == "" {
			oidc.UsernameClaim = "name"
		}
		if len(oidc.Scopes) == 0 {
			oidc.Scopes = []string{"openid", "profile", "email", "urn:zitadel:iam:org:project:role:" + oidc.RequiredRole}
		} else {
			openid := false
			for _, scope := range oidc.Scopes {
				openid = openid || scope == "openid"
			}
			if !openid {
				return fmt.Errorf("config: auth.oidc.scopes должен содержать openid")
			}
		}
	}

	if c.Preview.Enabled {
		switch c.Preview.Mode {
		case "", "subdomain":
			c.Preview.Mode = "subdomain"
			if err := validateBareHost("preview.domain", c.Preview.Domain, true); err != nil {
				return err
			}
		case "cookie":
			if err := validateBareHost("preview.cookie_host", c.Preview.CookieHost, true); err != nil {
				return err
			}
		default:
			return fmt.Errorf("config: invalid preview.mode %q (expected subdomain or cookie)", c.Preview.Mode)
		}
		switch c.Preview.Scheme {
		case "http", "https":
		case "":
			return fmt.Errorf("config: preview.scheme is required when preview is enabled (http or https)")
		default:
			return fmt.Errorf("config: invalid preview.scheme %q (expected http or https)", c.Preview.Scheme)
		}
		if p := c.Preview.ExternalPort; p < 0 || p > 65535 {
			return fmt.Errorf("config: preview.external_port %d out of range", p)
		}
	}

	if c.TLS.Addr != "" {
		if c.TLS.CertFile == "" || c.TLS.KeyFile == "" {
			return fmt.Errorf("config: tls.cert_file and tls.key_file are required when tls.addr is set")
		}
	}

	switch c.Telegram.Mode {
	case "", "poll":
		c.Telegram.Mode = "poll"
	case "webhook":
		u, err := url.Parse(c.Telegram.WebhookURL)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("config: telegram.webhook_url must be an absolute https URL")
		}
		c.Telegram.WebhookURL = strings.TrimRight(c.Telegram.WebhookURL, "/")
	default:
		return fmt.Errorf("config: invalid telegram.mode %q (expected poll or webhook)", c.Telegram.Mode)
	}

	// Личная память: база пер-юзерных рабочих копий. Нормализуем к абсолютному пути (её
	// подкаталоги — git working tree, относительный путь ненадёжен). Дефолт — под $HOME.
	// remote/ключ — пер-юзерные (в БД), в конфиге их нет.
	if c.Memory.Dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("config: resolve home for memory.dir: %w", err)
		}
		c.Memory.Dir = filepath.Join(home, ".brigade", "memory")
	}
	if abs, err := filepath.Abs(c.Memory.Dir); err != nil {
		return fmt.Errorf("config: resolve memory.dir %q: %w", c.Memory.Dir, err)
	} else {
		c.Memory.Dir = abs
	}
	if c.PluginsDir == "" {
		// Bundle-файлы должны жить рядом с SQLite: если база переживает замену
		// контейнера, плагины переживают её вместе с базой.
		c.PluginsDir = filepath.Join(filepath.Dir(c.SQLitePath), "plugins")
	}
	if abs, err := filepath.Abs(c.PluginsDir); err != nil {
		return fmt.Errorf("config: resolve plugins_dir %q: %w", c.PluginsDir, err)
	} else {
		c.PluginsDir = abs
	}
	seenBundles := make(map[string]bool, len(c.Plugins.Bundles))
	for index, source := range c.Plugins.Bundles {
		if strings.TrimSpace(source) == "" || strings.Contains(source, "://") || strings.HasPrefix(source, "file:") {
			return fmt.Errorf("config: plugins.bundles[%d] must be a local file path", index)
		}
		path, err := filepath.Abs(source)
		if err != nil {
			return fmt.Errorf("config: resolve plugins.bundles[%d]: %w", index, err)
		}
		if seenBundles[path] {
			return fmt.Errorf("config: duplicate plugins.bundles path %q", path)
		}
		seenBundles[path] = true
		c.Plugins.Bundles[index] = path
	}

	return nil
}

// validateBareHost проверяет, что значение — голое имя хоста (без схемы и без
// ведущей/замыкающей точки). required — обязательно ли непустое.
func validateBareHost(field, v string, required bool) error {
	if v == "" {
		if required {
			return fmt.Errorf("config: %s is required", field)
		}
		return nil
	}
	if strings.Contains(v, "://") || strings.HasPrefix(v, ".") || strings.HasSuffix(v, ".") {
		return fmt.Errorf("config: %s %q must be a bare host name (no scheme, no leading/trailing dot)", field, v)
	}
	return nil
}

package acp

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
)

// AgentProc — запущенный процесс ACP-adapter'а, абстрагированный от способа запуска:
// локальный subprocess (localProc) или Docker-контейнер (spawn.DockerACPProc).
// Client общается с adapter'ом только через эти каналы и сигналы.
type AgentProc interface {
	// Stdin — канал запросов adapter'у. Закрытие — мягкий сигнал завершения (EOF).
	Stdin() io.WriteCloser
	// Stdout — канал ответов и нотификаций adapter'а.
	Stdout() io.Reader
	// Signal просит процесс завершиться (SIGTERM / graceful stop контейнера).
	Signal() error
	// Kill завершает процесс немедленно.
	Kill() error
	// Wait блокируется до завершения процесса и освобождает его ресурсы (reap).
	// Идемпотентен: повторные вызовы возвращают тот же результат.
	Wait() error
}

// ProcSpawner порождает процесс adapter'а. Передаётся в Options.SpawnProc; nil означает
// локальный subprocess claude-agent-acp (см. spawnLocalProc).
type ProcSpawner func(ctx context.Context) (AgentProc, error)

// spawnLocalProc запускает ACP-adapter локальным subprocess'ом. Команда адаптера —
// opts.AdapterCommand (agent-agnostic: claude-agent-acp / codex-acp / …), по умолчанию
// claude-agent-acp. Секреты (OAuth-токен, ExtraEnv) кладутся в env ЭТОГО процесса, не
// наследуются посторонними exec'ами. Используется и демоном внутри контейнера, и
// прямым local-режимом brigade.
func spawnLocalProc(ctx context.Context, opts Options) (AgentProc, error) {
	bin := opts.AdapterCommand
	if bin == "" {
		bin = adapterBinary
	}
	var cmd *exec.Cmd
	if opts.OneShot {
		// Весь процессный граф принадлежит RPC. Не наследуем секреты демона
		// и не направляем потенциально чувствительный stderr в его журнал.
		cmd = exec.CommandContext(ctx, bin)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
		cmd.Env = []string{}
	} else {
		// Обычная сессия переживает завершение создавшего её RPC.
		cmd = exec.Command(bin)
		cmd.Stderr = os.Stderr
		cmd.Env = os.Environ()
	}
	cmd.Dir = opts.Cwd
	cmd.Env = append(cmd.Env, opts.ExtraEnv...)
	if opts.OAuthToken != "" {
		cmd.Env = append(cmd.Env, "CLAUDE_CODE_OAUTH_TOKEN="+opts.OAuthToken)
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("acp: stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("acp: stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("acp: запуск %q: %w", bin, err)
	}
	return &localProc{cmd: cmd, stdin: stdin, stdout: stdout}, nil
}

// localProc — AgentProc над локальным exec.Cmd.
type localProc struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.Reader

	waitOnce sync.Once
	waitErr  error
}

func (p *localProc) Stdin() io.WriteCloser { return p.stdin }
func (p *localProc) Stdout() io.Reader     { return p.stdout }

func (p *localProc) Signal() error {
	if p.cmd.Process == nil {
		return nil
	}
	if p.cmd.SysProcAttr != nil && p.cmd.SysProcAttr.Setpgid {
		return syscall.Kill(-p.cmd.Process.Pid, syscall.SIGTERM)
	}
	return p.cmd.Process.Signal(syscall.SIGTERM)
}

func (p *localProc) Kill() error {
	if p.cmd.Process == nil {
		return nil
	}
	if p.cmd.Cancel != nil {
		return p.cmd.Cancel()
	}
	return p.cmd.Process.Kill()
}

func (p *localProc) Wait() error {
	p.waitOnce.Do(func() {
		p.waitErr = p.cmd.Wait()
		if p.cmd.Cancel != nil {
			// Адаптер может завершиться по EOF раньше запущенного им CLI.
			_ = p.cmd.Cancel()
		}
	})
	return p.waitErr
}

package bench

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	v1 "github.com/grigory51/brigade/backend/gen/go/brigade/v1"
	"github.com/grigory51/brigade/backend/internal/acp/acpremote"
	"github.com/grigory51/brigade/backend/internal/agentauth"
	"github.com/grigory51/brigade/backend/internal/daemonrpc"
)

const (
	image   = "debian:bookworm-slim"
	adapter = "/bench/adapter"
)

// DOCKER_CONTEXT=orbstack BRIGADE_DOCKER_BENCH=1 GOPROXY=off go -C backend test -v -count=1 ./internal/acpdaemon/bench
func TestDockerOneShot(t *testing.T) {
	if os.Getenv("BRIGADE_DOCKER_BENCH") != "1" {
		t.Skip("set BRIGADE_DOCKER_BENCH=1 to measure Docker requests")
	}
	if os.Getenv("DOCKER_CONTEXT") != "orbstack" {
		t.Fatal("expected DOCKER_CONTEXT=orbstack")
	}
	arch := docker(t, "image", "inspect", "--format", "{{.Architecture}}", image)
	bin := t.TempDir()
	build := exec.CommandContext(t.Context(), "go", "build", "-mod=readonly", "-o", bin+"/", "./testdata/daemon", "./testdata/adapter")
	build.Env = append(os.Environ(), "GOPROXY=off", "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+arch)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build linux/%s: %v\n%s", arch, err, out)
	}

	for _, prompt := range []string{"cold", "repeat"} {
		t.Run("legacy/"+prompt, func(t *testing.T) {
			start := time.Now()
			client := startDaemon(t, bin)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			if _, err := client.Configure(ctx, acpremote.ConfigureOptions{
				AdapterCommand: adapter, Cwd: "/tmp", UntrustedTranscript: true,
			}); err != nil {
				t.Fatal(err)
			}
			if stop, err := client.Prompt(ctx, prompt, nil); err != nil || stop != "end_turn" {
				t.Fatalf("Prompt: stop=%q err=%v", stop, err)
			}
			messages, err := client.Messages(ctx)
			elapsed := time.Since(start)
			if err != nil || len(messages) != 2 || messages[0].Role != "user" || messages[0].Content != prompt ||
				messages[1].Role != "assistant" || messages[1].Content != "reply:"+prompt {
				t.Fatalf("Messages: %+v err=%v", messages, err)
			}
			t.Logf("legacy/%s: %s", prompt, elapsed)
		})
	}

	start := time.Now()
	client := startDaemon(t, bin)
	oneShot := func(prompt string) {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		resp, err := client.RPC.RunOneShot(ctx, daemonrpc.Req(client.Sign(), &v1.DaemonOneShotRequest{
			AdapterCommand: adapter, Prompt: prompt,
		}))
		if err != nil {
			t.Errorf("RunOneShot(%q): %v", prompt, err)
		} else if resp.Msg.Text != "reply:"+prompt {
			t.Errorf("RunOneShot(%q): got %q", prompt, resp.Msg.Text)
		}
	}
	oneShot("cold")
	t.Logf("one-shot/cold: %s", time.Since(start))
	start = time.Now()
	oneShot("repeat")
	t.Logf("one-shot/repeat: %s", time.Since(start))

	var wg sync.WaitGroup
	start = time.Now()
	wg.Go(func() { oneShot("left") })
	wg.Go(func() { oneShot("right") })
	wg.Wait()
	t.Logf("one-shot/parallel (2 prompts): %s", time.Since(start))

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := client.DaemonVersion(ctx); !errors.Is(err, acpremote.ErrNotConfigured) {
		t.Fatalf("expected no durable session after RunOneShot, got %v", err)
	}
}

func startDaemon(t *testing.T, bin string) *acpremote.Client {
	t.Helper()
	signer := agentauth.NewSigner(rand.Text())
	id := docker(t, "run", "--detach", "--rm", "--pull=never",
		"--mount", "type=bind,source="+bin+",target=/bench,readonly",
		"-p", "127.0.0.1::8080", "-e", "BRIGADE_DAEMON_PORT=8080",
		"-e", "BRIGADE_SESSION_ID=bench", "-e", "BRIGADE_DAEMON_PUBKEY="+signer.PublicKeyB64(),
		image, "/bench/daemon")
	t.Cleanup(func() { docker(t, "rm", "-f", id) })
	addr := docker(t, "port", id, "8080/tcp")
	if !strings.HasPrefix(addr, "127.0.0.1:") {
		t.Fatalf("unexpected published address: %q", addr)
	}
	client := acpremote.New("http://"+addr, "", func() (string, error) { return signer.Token("bench") })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for {
		_, err := client.DaemonVersion(ctx)
		if errors.Is(err, acpremote.ErrNotConfigured) {
			return client
		}
		if ctx.Err() != nil {
			t.Fatalf("daemon readiness: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func docker(t *testing.T, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("docker %s: %v", args[0], err)
	}
	return strings.TrimSpace(string(out))
}

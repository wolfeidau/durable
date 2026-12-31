package openshell

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/wolfeidau/durable"
	"github.com/wolfeidau/durable/internal/sandbox"
	"github.com/wolfeidau/durable/tools"
)

// These tests need a running gateway and the image from `mise run image:worker`.
const gatewayEnv = "DURABLE_TEST_OPENSHELL"

func gatewayLauncher(t *testing.T) *Launcher {
	t.Helper()
	return gatewayLauncherWith(t, Config{})
}

func gatewayLauncherWith(t *testing.T, cfg Config) *Launcher {
	t.Helper()
	if os.Getenv(gatewayEnv) != "1" {
		t.Skipf("set %s=1 to run against a gateway", gatewayEnv)
	}
	l, err := New(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func testImage() string {
	if img := os.Getenv("DURABLE_TEST_OPENSHELL_IMAGE"); img != "" {
		return img
	}
	return "durable-worker:dev"
}

func randHex(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	_, err := rand.Read(b)
	require.NoError(t, err)
	return hex.EncodeToString(b)
}

func cleanupSandbox(t *testing.T, l *Launcher, name string) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		require.NoError(t, l.Delete(ctx, name))
	})
}

// cleanupProviderProfile deletes a provider and profile once the sandboxes using them are gone.
func cleanupProviderProfile(t *testing.T, l *Launcher, provider, profile string) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		require.Eventually(t, func() bool {
			_, err := l.c.Providers().Delete(ctx, l.ws, provider)
			return err == nil
		}, time.Minute, 2*time.Second, "provider %s was not deleted", provider)
		require.Eventually(t, func() bool {
			_, err := l.c.Providers().Profiles().Delete(ctx, l.ws, profile)
			return err == nil
		}, time.Minute, 2*time.Second, "profile %s was not deleted", profile)
	})
}

const testProviderPrefix = "durable-test-"

// isolated gives access its own provider and profile, so a test never overwrites or deletes the ones a developer's sessions use.
func isolated(t *testing.T, access sandbox.GitAccess) sandbox.GitAccess {
	t.Helper()
	access.Provider = testProviderPrefix + randHex(t, 6)
	access.ProfileID = access.Provider
	return access
}

// newSandboxWith creates a sandbox with defaults for empty Name/Image/Token and deletes it at cleanup.
func newSandboxWith(t *testing.T, l *Launcher, spec sandbox.Spec) sandbox.Spec {
	t.Helper()
	for _, g := range spec.Git {
		require.Truef(t, strings.HasPrefix(g.Provider, testProviderPrefix) && strings.HasPrefix(g.ProfileID, testProviderPrefix), "provider %s is shared: wrap the access in isolated", g.Provider)
	}
	if spec.Name == "" {
		spec.Name = "dt-" + randHex(t, 6)
	}
	if spec.Image == "" {
		spec.Image = testImage()
	}
	if spec.Token == "" {
		spec.Token = randHex(t, 16)
	}
	cleanupSandbox(t, l, spec.Name)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	require.NoError(t, l.Create(ctx, spec))
	return spec
}

// newSandbox creates a sandbox with a random name (the gateway allows 19 lowercase characters) and deletes it at cleanup.
func newSandbox(t *testing.T, l *Launcher) (name, token string) {
	t.Helper()
	spec := newSandboxWith(t, l, sandbox.Spec{})
	return spec.Name, spec.Token
}

func newBashRunner(t *testing.T, bash durable.Tool, prefix string, redact ...string) func(command string) string {
	t.Helper()
	n := 0
	return func(command string) string {
		t.Helper()
		n++
		out := runBash(t.Context(), t, bash, prefix+strconv.Itoa(n), command+" 2>&1; echo rc=$?")
		for _, secret := range redact {
			if secret != "" {
				require.NotContains(t, out, secret)
			}
		}
		return out
	}
}

func dialWorker(t *testing.T, l *Launcher, name, token string) *Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	conn, err := l.Dial(ctx, name, token)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func bashTool(t *testing.T, c *Conn) durable.Tool {
	t.Helper()
	all, err := c.Client().Tools(t.Context())
	require.NoError(t, err)
	for _, tl := range all {
		if tl.Spec().Name == "bash" {
			return tl
		}
	}
	require.FailNow(t, "worker has no bash tool")
	return nil
}

func runBash(ctx context.Context, t *testing.T, bash durable.Tool, id, command string) string {
	t.Helper()
	input, err := json.Marshal(map[string]any{"command": command, "timeout_seconds": nil})
	require.NoError(t, err)
	out, err := bash.Execute(ctx, durable.ToolCall{ID: id, Name: "bash", Input: input})
	require.NoError(t, err)
	return out
}

func TestGatewayCreateAndConnect(t *testing.T) {
	l := gatewayLauncher(t)
	name, token := newSandbox(t, l)

	phase, err := l.Phase(t.Context(), name)
	require.NoError(t, err)
	require.Equal(t, "Ready", string(phase))

	got, err := dialWorker(t, l, name, token).Client().Tools(t.Context())
	require.NoError(t, err)
	require.Len(t, got, len(tools.Catalog()))
}

func TestGatewayBashRunsAsAppUserAndStreams(t *testing.T) {
	l := gatewayLauncher(t)
	name, token := newSandbox(t, l)
	bash := bashTool(t, dialWorker(t, l, name, token))

	require.Equal(t, "1500\n", runBash(t.Context(), t, bash, "u1", "id -u"))

	var got []string
	ctx := durable.WithToolOutputSink(t.Context(), func(s string) { got = append(got, s) })
	out := runBash(ctx, t, bash, "s1", "for i in 1 2 3; do echo $i; sleep 0.3; done")
	require.Equal(t, "1\n2\n3\n", out)
	require.Equal(t, out, strings.Join(got, ""))
	require.Greater(t, len(got), 1, "output should arrive in several pieces")
}

func TestGatewayBashEnvHidesToken(t *testing.T) {
	l := gatewayLauncher(t)
	name, token := newSandbox(t, l)
	bash := bashTool(t, dialWorker(t, l, name, token))

	out := runBash(t.Context(), t, bash, "e1", "env")
	require.NotContains(t, out, "DURABLE_WORKER_TOKEN")
	require.NotContains(t, out, token)
}

func TestGatewayCancelSleep(t *testing.T) {
	l := gatewayLauncher(t)
	name, token := newSandbox(t, l)
	bash := bashTool(t, dialWorker(t, l, name, token))

	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(500*time.Millisecond, cancel)
	start := time.Now()
	_, err := bash.Execute(ctx, durable.ToolCall{ID: "k1", Name: "bash", Input: []byte(`{"command":"sleep 60","timeout_seconds":null}`)})
	require.ErrorIs(t, err, context.Canceled)
	require.Less(t, time.Since(start), 15*time.Second)
}

func TestGatewayStopStartKeepsWorkspace(t *testing.T) {
	l := gatewayLauncher(t)
	name, token := newSandbox(t, l)
	first := dialWorker(t, l, name, token)
	runBash(t.Context(), t, bashTool(t, first), "w1", "echo kept > /sandbox/keep.txt")
	require.NoError(t, first.Close())

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	require.NoError(t, l.Stop(ctx, name))
	phase, err := l.Phase(ctx, name)
	require.NoError(t, err)
	require.Equal(t, "Stopped", string(phase))
	require.NoError(t, l.Stop(ctx, name), "stopping a stopped sandbox is not an error")

	require.NoError(t, l.Start(ctx, name))
	second := dialWorker(t, l, name, token)
	require.Equal(t, "kept\n", runBash(t.Context(), t, bashTool(t, second), "w2", "cat /sandbox/keep.txt"))
}

func TestGatewayDelete(t *testing.T) {
	l := gatewayLauncher(t)
	name, _ := newSandbox(t, l)

	require.NoError(t, l.Delete(t.Context(), name))
	require.Eventually(t, func() bool {
		_, err := l.Phase(t.Context(), name)
		return err != nil
	}, time.Minute, time.Second)
	require.NoError(t, l.Delete(t.Context(), name), "deleting twice is not an error")
}

func TestGatewayMissingImageFailsFast(t *testing.T) {
	l := gatewayLauncher(t)
	name := "dt-" + randHex(t, 6)
	cleanupSandbox(t, l, name)

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	err := l.Create(ctx, sandbox.Spec{Name: name, Image: "registry.invalid/durable/does-not-exist:0", Token: "t"})
	require.Error(t, err)
	require.NoError(t, ctx.Err(), "a missing image should fail before the deadline")
	require.False(t, IsUnavailable(err), "a missing image is configuration, not an outage: %v", err)
}

func TestGatewayExitedWorkerFailsAndDeletes(t *testing.T) {
	l := gatewayLauncher(t)
	name := "dt-" + randHex(t, 6)
	cleanupSandbox(t, l, name)

	// The base image has no worker, so the sandbox's command fails at once.
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	err := l.Create(ctx, sandbox.Spec{Name: name, Image: "debian:13.7-slim", Token: "t"})
	require.Error(t, err)
	require.NoError(t, ctx.Err(), "an exited worker should fail before the deadline")
	require.False(t, IsUnavailable(err), "an exited worker is configuration, not an outage: %v", err)
	require.Eventually(t, func() bool {
		_, err := l.Phase(t.Context(), name)
		return errors.Is(err, ErrNotFound)
	}, time.Minute, time.Second, "a failed create deletes its sandbox")
}

package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

	baseauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type wakeTestExecutor struct {
	*unauthorizedRefreshExecutor
	awake bool
}

func (e *wakeTestExecutor) Refresh(_ context.Context, a *Auth) (*Auth, error) {
	if !e.awake {
		return nil, baseauth.ErrDisplayAsleep
	}
	a.Metadata["expired"] = time.Now().Add(time.Hour).Format(time.RFC3339)
	a.Metadata["access_token"] = "renewed"
	return a, nil
}

func TestClaudeWakeRetriesFailedPick(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	m := NewManager(nil, nil, nil)
	e := &wakeTestExecutor{unauthorizedRefreshExecutor: &unauthorizedRefreshExecutor{id: "claude"}}
	m.RegisterExecutor(e)
	const id = "wake-test-seat"
	const model = "claude-wake-test"
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(id, "claude", []*registry.ModelInfo{{ID: model}})
	defer reg.UnregisterClient(id)
	a, err := m.Register(ctx, &Auth{ID: id, Provider: "claude", Status: StatusActive, Metadata: map[string]any{"access_token": "old", "refresh_token": "fake", "expired": time.Now().Add(-time.Hour).Format(time.RFC3339)}})
	if err != nil {
		t.Fatal(err)
	}
	m.refreshAuth(ctx, a.ID)
	old := wakeClaudeDisplay
	t.Cleanup(func() { wakeClaudeDisplay = old })
	wakes := 0
	wakeClaudeDisplay = func() error {
		wakes++
		e.awake = true
		m.refreshAuth(ctx, id)
		return nil
	}
	opts := cliproxyexecutor.Options{Headers: http.Header{"User-Agent": {"claude-cli/2.1.357 (external, cli)"}}}
	if m.awaitClaudeWake(ctx, cliproxyexecutor.Options{}) || wakes != 0 {
		t.Fatal("unrecognized client woke display")
	}
	got, _, _, errPick := m.pickNextMixedWithLazyDiscovery(ctx, []string{"claude"}, model, opts, nil)
	if errPick != nil || got == nil || !got.HasValidAccessToken(time.Now()) || wakes != 1 {
		t.Fatalf("expected renewed seat after one wake, wakes=%d err=%v", wakes, errPick)
	}
	if m.awaitClaudeWake(ctx, opts) || wakes != 1 {
		t.Fatal("healthy seat woke display")
	}
}

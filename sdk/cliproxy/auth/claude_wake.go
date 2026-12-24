package auth

import (
	"context"
	"os/exec"
	"strconv"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

const claudeWakeDuration = 15 * time.Second

// Only the Darwin readiness probe emits ErrDisplayAsleep. Let macOS grant
// Graphics normally, keeping the single-use grant behind the power check.
var wakeClaudeDisplay = func() error {
	cmd := exec.Command("/usr/bin/caffeinate", "-u", "-t", strconv.Itoa(int(claudeWakeDuration/time.Second)))
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// awaitClaudeWake runs only after a failed pick. Share one brief wake across
// concurrent requests and let the existing refresh worker rotate the tokens.
func (m *Manager) awaitClaudeWake(ctx context.Context, opts cliproxyexecutor.Options) bool {
	if ctx == nil || ctx.Err() != nil || ClientKindFromUserAgent(requestUserAgent(ctx, opts)) != ClientKindClaudeCode {
		return false
	}
	pinned := pinnedAuthIDFromMetadata(opts.Metadata)
	now := time.Now()
	m.mu.Lock()
	var ids []string
	for id, d := range m.deferredRefreshLog {
		a := m.auths[id]
		if !d.displayAsleep || (pinned != "" && pinned != id) ||
			!isClaudeOAuthAuth(a) || a.Disabled || a.Status == StatusDisabled || a.RequiresSignIn ||
			a.RegistrationEpoch != d.registrationEpoch || a.CredentialVersion != d.credentialVersion ||
			a.HasValidAccessToken(now) || !authHasRefreshCredential(a) {
			continue
		}
		ids = append(ids, id)
	}
	wake := len(ids) > 0 && !now.Before(m.claudeWakeUntil)
	if wake {
		m.claudeWakeUntil = now.Add(claudeWakeDuration)
	}
	m.mu.Unlock()
	if len(ids) == 0 {
		return false
	}
	if wake {
		if err := wakeClaudeDisplay(); err != nil {
			log.WithError(err).Warn("Claude display wake failed")
			return false
		}
		log.Info("Claude Code requested a brief display wake for deferred OAuth renewal")
	}
	timer := time.NewTimer(claudeWakeDuration)
	defer timer.Stop()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			return false
		case <-tick.C:
			pending := false
			m.mu.RLock()
			for _, id := range ids {
				if a := m.auths[id]; a != nil && a.HasValidAccessToken(time.Now()) {
					m.mu.RUnlock()
					return true
				}
				pending = pending || m.deferredRefreshLog[id].displayAsleep
			}
			m.mu.RUnlock()
			if !pending {
				return false
			}
		}
	}
}

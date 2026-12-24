package auth

import (
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const (
	maxRoutingSessions    = 200
	maxRoutingSwitches    = 20
	maxRoutingTitleLength = 80
)

// RoutingSwitch records a session moving from one credential to another.
type RoutingSwitch struct {
	At   time.Time `json:"at"`
	From string    `json:"from"`
	To   string    `json:"to"`
}

// RoutingSession is the in-memory routing history of one client session, kept so the
// management panel can show which credential and model each conversation is using.
type RoutingSession struct {
	ID     string `json:"id"`
	Client string `json:"client,omitempty"`
	Agent  string `json:"agent,omitempty"`
	Parent string `json:"parent,omitempty"`
	Title  string `json:"title,omitempty"`
	// Origin is how the client was started: cli (interactive Claude Code or Codex), print
	// (claude -p, codex exec), sdk (Agent SDK scripts), ide, app (T3 Code and other apps) or
	// other. A claude -p started inside another Claude Code session inherits that session's
	// entrypoint, so it shows up as its parent's origin.
	Origin    string          `json:"origin,omitempty"`
	UserAgent string          `json:"user_agent,omitempty"`
	Provider  string          `json:"provider"`
	Auth      string          `json:"auth"`
	Model     string          `json:"model"`
	Models    map[string]int  `json:"models"`
	Requests  int             `json:"requests"`
	FirstSeen time.Time       `json:"first_seen"`
	LastSeen  time.Time       `json:"last_seen"`
	Switches  []RoutingSwitch `json:"switches,omitempty"`
}

// RoutingCandidate describes a credential in the configured quota strategy’s new-session queue.
type RoutingCandidate struct {
	Adaptive   *AdaptiveDecision `json:"adaptive,omitempty"`
	Auth       string            `json:"auth"`
	Known      bool              `json:"known"`
	LongReset  time.Time         `json:"long_reset,omitempty"`
	ShortUsage float64           `json:"short_usage"`
	Saturated  bool              `json:"saturated"`
	Reserved   bool              `json:"reserved"`
	// The Fable-only weekly window, when the credential reports one: new Fable chats
	// skip a credential that is out of it while other models still go there.
	FableUsage     float64   `json:"fable_usage,omitempty"`
	FableReset     time.Time `json:"fable_reset,omitempty"`
	FableSaturated bool      `json:"fable_saturated,omitempty"`
	Unavailable    bool      `json:"unavailable"`
	RetryAfter     time.Time `json:"retry_after,omitempty"`
}

var routingActivity = struct {
	sync.Mutex
	sessions map[string]*RoutingSession
}{sessions: make(map[string]*RoutingSession)}

// recordRoutingActivity notes which credential served a request. Requests without a
// recognisable session are not tracked: they never bind, so there is nothing to follow.
func recordRoutingActivity(selected *Auth, model string, opts cliproxyexecutor.Options, now time.Time) {
	if selected == nil {
		return
	}
	id, info := chatSessionKey(opts)
	if id == "" {
		return
	}

	routingActivity.Lock()
	defer routingActivity.Unlock()
	session := routingActivity.sessions[id]
	if session == nil {
		session = &RoutingSession{
			ID:        id,
			Client:    info.ClientType,
			Agent:     info.AgentName,
			Parent:    info.ParentSessionID,
			Title:     routingSessionTitle(opts.OriginalRequest),
			Models:    make(map[string]int),
			FirstSeen: now,
		}
		routingActivity.sessions[id] = session
		evictRoutingSessionsLocked()
	} else if session.Auth != selected.ID {
		session.Switches = append(session.Switches, RoutingSwitch{At: now, From: session.Auth, To: selected.ID})
		if len(session.Switches) > maxRoutingSwitches {
			session.Switches = session.Switches[len(session.Switches)-maxRoutingSwitches:]
		}
	}
	if session.Title == "" {
		// The first request of a run can be a warm-up without user text (claude -p does this).
		session.Title = routingSessionTitle(opts.OriginalRequest)
	}
	if session.UserAgent == "" && opts.Headers != nil {
		ua := strings.TrimSpace(opts.Headers.Get("User-Agent"))
		if runes := []rune(ua); len(runes) > 160 {
			ua = string(runes[:160])
		}
		session.UserAgent = ua
		session.Origin = routingSessionOrigin(ua)
	}
	session.Provider = strings.ToLower(selected.Provider)
	session.Auth = selected.ID
	session.Model = model
	session.Models[model]++
	session.Requests++
	session.LastSeen = now
}

func evictRoutingSessionsLocked() {
	for len(routingActivity.sessions) > maxRoutingSessions {
		var oldest *RoutingSession
		for _, session := range routingActivity.sessions {
			if oldest == nil || session.LastSeen.Before(oldest.LastSeen) {
				oldest = session
			}
		}
		delete(routingActivity.sessions, oldest.ID)
	}
}

// routingSessionOrigin tells how a client was started from its User-Agent. Claude Code
// sends "claude-cli/<version> (external, <entrypoint>...)"; Codex names its originator first.
func routingSessionOrigin(ua string) string {
	lower := strings.ToLower(ua)
	if _, rest, ok := strings.Cut(lower, "(external, "); ok && strings.HasPrefix(lower, "claude-cli/") {
		entry := rest
		if i := strings.IndexAny(entry, ",)"); i >= 0 {
			entry = entry[:i]
		}
		switch entry = strings.TrimSpace(entry); {
		case entry == "cli":
			return "cli"
		case entry == "sdk-cli":
			return "print"
		case strings.HasPrefix(entry, "sdk"):
			return "sdk"
		case strings.Contains(entry, "vscode") || strings.Contains(entry, "jetbrains") || strings.Contains(entry, "ide"):
			return "ide"
		case strings.Contains(rest, "agent-sdk/"):
			// An app built on the Agent SDK names itself, e.g. T3 Code sends "t3-code".
			return "app"
		}
		return "other"
	}
	switch {
	case strings.HasPrefix(lower, "codex_exec"):
		return "print"
	case strings.HasPrefix(lower, "codex_cli_rs"), strings.HasPrefix(lower, "codex-tui"), strings.HasPrefix(lower, "codex_tui"):
		return "cli"
	case strings.HasPrefix(lower, "t3 code"), strings.HasPrefix(lower, "codex_sdk"):
		return "app"
	case ua == "":
		return ""
	}
	return "other"
}

// routingSessionTitle picks the first user text of a conversation so it can be
// recognised in the panel. Text starting with "<" is skipped: Claude Code prepends
// <system-reminder> blocks to the first user turn.
func routingSessionTitle(payload []byte) string {
	if len(payload) == 0 {
		return ""
	}
	title := ""
	consider := func(text string) bool {
		// T3 Code opens a resumed thread with a context handoff; the user's actual
		// message follows its "User message:" marker.
		if strings.HasPrefix(strings.TrimSpace(text), "Context handoff") {
			_, after, found := strings.Cut(text, "User message:")
			if !found {
				return false
			}
			text = after
		}
		text = strings.Join(strings.Fields(text), " ")
		if text == "" || strings.HasPrefix(text, "<") {
			return false
		}
		title = text
		return true
	}
	// Anthropic messages and OpenAI chat use "messages"; the Responses API uses "input".
	for _, path := range []string{"messages", "input"} {
		ojson.GetBytesNoCopy(payload, path).ForEach(func(_, message ojson.Result) bool {
			if message.Get("role").String() != "user" {
				return true
			}
			content := message.Get("content")
			if content.Type == ojson.String {
				return !consider(content.String())
			}
			content.ForEach(func(_, block ojson.Result) bool {
				return !consider(block.Get("text").String())
			})
			return title == ""
		})
		if title != "" {
			break
		}
	}
	if runes := []rune(title); len(runes) > maxRoutingTitleLength {
		title = string(runes[:maxRoutingTitleLength-1]) + "…"
	}
	return strings.Clone(title)
}

// RoutingSessions returns tracked sessions, most recently active first.
func (m *Manager) RoutingSessions() []RoutingSession {
	routingActivity.Lock()
	defer routingActivity.Unlock()
	sessions := make([]RoutingSession, 0, len(routingActivity.sessions))
	for _, session := range routingActivity.sessions {
		copied := *session
		copied.Models = make(map[string]int, len(session.Models))
		for model, count := range session.Models {
			copied.Models[model] = count
		}
		copied.Switches = append([]RoutingSwitch(nil), session.Switches...)
		sessions = append(sessions, copied)
	}
	sort.Slice(sessions, func(i, j int) bool { return sessions[i].LastSeen.After(sessions[j].LastSeen) })
	return sessions
}

// RoutingQueue returns a provider's enabled credentials in the order the quota strategy ranks
// them for a new session. Credentials in cooldown are listed last.
func (m *Manager) RoutingQueue(provider string, now time.Time) []RoutingCandidate {
	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	if cfg != nil && strings.EqualFold(strings.TrimSpace(cfg.Routing.Strategy), "adaptive-reserve") && strings.EqualFold(provider, "claude") {
		return m.adaptiveRoutingQueue(cfg.Routing.HomeAccount, provider, now)
	}
	var ranks []soonestResetRank
	var auths []*Auth
	for _, auth := range m.List() {
		if auth == nil || auth.Disabled || !strings.EqualFold(auth.Provider, provider) {
			continue
		}
		ranks = append(ranks, rankSoonestReset(auth, len(ranks), now, ""))
		auths = append(auths, auth)
	}
	markSoonestResetReserves(ranks, newSoonestResetDemand(m.adaptiveHistory, auths, now, false), nil, now)
	unavailable := func(auth *Auth) bool { return auth.Unavailable && auth.NextRetryAfter.After(now) }
	sort.SliceStable(ranks, func(i, j int) bool {
		if a, b := unavailable(ranks[i].auth), unavailable(ranks[j].auth); a != b {
			return !a
		}
		return soonestResetLess(ranks[i], ranks[j])
	})
	queue := make([]RoutingCandidate, 0, len(ranks))
	for _, rank := range ranks {
		candidate := RoutingCandidate{
			Auth:        rank.auth.ID,
			Known:       rank.known,
			ShortUsage:  rank.shortUsage,
			Saturated:   rank.saturated,
			Reserved:    rank.reserved && !rank.saturated,
			Unavailable: unavailable(rank.auth),
		}
		if rank.known {
			candidate.LongReset = rank.longReset
		}
		if fable, ok := claudeFableWindow(rank.auth.Quota.Signals); ok && fable.reset.After(now) {
			candidate.FableUsage = fable.usage
			candidate.FableReset = fable.reset
			candidate.FableSaturated = fable.rejected || fable.usage >= soonestResetLongWindowSaturation
		}
		if candidate.Unavailable {
			candidate.RetryAfter = rank.auth.NextRetryAfter
		}
		queue = append(queue, candidate)
	}
	return queue
}

// The same decision function and comparator power real routing and its explanation.
// Queue is provider-wide; model support, credential priority and request eligibility
// can narrow the candidates for a particular request.
func (m *Manager) adaptiveRoutingQueue(home, provider string, now time.Time) []RoutingCandidate {
	selector := &AdaptiveReserveSelector{HomeAccount: home, history: m.adaptiveHistory}
	ranks := []adaptiveRank{}
	for _, a := range m.List() {
		if a == nil || a.Disabled || !strings.EqualFold(a.Provider, provider) {
			continue
		}
		ranks = append(ranks, adaptiveRank{a, selector.decision(a, now)})
	}
	unavailable := func(a *Auth) bool { return a.Unavailable && a.NextRetryAfter.After(now) }
	sort.SliceStable(ranks, func(i, j int) bool {
		x, y := unavailable(ranks[i].auth), unavailable(ranks[j].auth)
		if x != y {
			return !x
		}
		return adaptiveLess(ranks[i], ranks[j])
	})
	result := make([]RoutingCandidate, 0, len(ranks))
	for i, r := range ranks {
		d := r.decision
		blocked := unavailable(r.auth)
		if blocked {
			d.Reason = "cooldown"
		} else if i == 0 {
			if !d.Eligible {
				d.Reason = "fallback"
			} else if d.Home {
				d.Reason = "home"
			} else {
				d.Reason = "surplus_selected"
			}
		}
		c := RoutingCandidate{Auth: r.auth.ID, Known: d.Short != nil && d.Long != nil, Saturated: !d.Eligible, Unavailable: blocked, Adaptive: d}
		if d.Short != nil {
			c.ShortUsage = d.Short.Used
		}
		if d.Long != nil {
			c.LongReset = d.Long.Reset
		}
		if blocked {
			c.RetryAfter = r.auth.NextRetryAfter
		}
		result = append(result, c)
	}
	return result
}

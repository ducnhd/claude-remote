package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// Claude Code reports its state through hooks and its plan usage through
// the status line. Sessions started here get both via --settings (hooks
// there add to the user's own, they do not replace them), pointing at this
// binary's `hook` and `statusline` subcommands, which forward to the
// loopback listener named in CLAUDE_REMOTE_HOOK.

// hookEvents are the events that move a session between working, waiting
// for the user and done.
var hookEvents = []string{"SessionStart", "UserPromptSubmit", "PreToolUse", "PermissionRequest", "Notification", "Stop", "StopFailure", "SessionEnd"}

// claudeSettings is the --settings JSON for sessions started here. The
// inline TUI is forced because the fullscreen one uses the alternate
// screen, which has no scrollback for the phone to scroll through.
func claudeSettings(exe string) string {
	hookCmd := map[string]any{"type": "command", "command": shellQuote(exe) + " hook", "async": true, "timeout": 5}
	hooks := map[string]any{}
	for _, ev := range hookEvents {
		hooks[ev] = []any{map[string]any{"hooks": []any{hookCmd}}}
	}
	settings := map[string]any{
		"tui":   "default",
		"hooks": hooks,
		"statusLine": map[string]any{
			"type":    "command",
			"command": shellQuote(exe) + " statusline",
		},
	}
	data, _ := json.Marshal(settings)
	return string(data)
}

func selfPath() string {
	exe, err := os.Executable()
	if err != nil {
		return "claude-remote"
	}
	if p, err := filepath.EvalSymlinks(exe); err == nil {
		return p
	}
	return exe
}

var hookClient = &http.Client{Timeout: 2 * time.Second}

// postHook sends one event to the server. Never fails loudly: a hook must
// not disturb the agent.
func postHook(payload map[string]any) {
	url := os.Getenv("CLAUDE_REMOTE_HOOK")
	if url == "" {
		return
	}
	payload["session"] = os.Getenv("CLAUDE_REMOTE_SESSION")
	data, _ := json.Marshal(payload)
	resp, err := hookClient.Post(url, "application/json", bytes.NewReader(data))
	if err == nil {
		resp.Body.Close()
	}
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len([]rune(s)) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

// cmdHook is `claude-remote hook`: Claude Code runs it for each event with
// the event JSON on stdin.
func cmdHook() {
	var ev map[string]any
	if err := json.NewDecoder(io.LimitReader(os.Stdin, 4<<20)).Decode(&ev); err != nil {
		return
	}
	msg, _ := ev["message"].(string)
	if m, ok := ev["last_assistant_message"].(string); ok && msg == "" {
		msg = m
	}
	postHook(map[string]any{
		"hook_event_name":   ev["hook_event_name"],
		"notification_type": ev["notification_type"],
		"message":           truncate(msg, 200),
	})
}

// cmdStatusline is `claude-remote statusline`: it reports the plan usage
// (rate_limits) and then draws the user's own status line if they have
// one, so starting Claude from the phone does not take it away.
func cmdStatusline() {
	input, _ := io.ReadAll(io.LimitReader(os.Stdin, 4<<20))
	var st struct {
		Model struct {
			DisplayName string `json:"display_name"`
		} `json:"model"`
		ContextWindow struct {
			UsedPercentage *float64 `json:"used_percentage"`
		} `json:"context_window"`
		RateLimits map[string]struct {
			UsedPercentage *float64 `json:"used_percentage"`
			ResetsAt       *float64 `json:"resets_at"`
		} `json:"rate_limits"`
	}
	json.Unmarshal(input, &st)
	if len(st.RateLimits) > 0 {
		var raw map[string]json.RawMessage
		json.Unmarshal(input, &raw)
		postHook(map[string]any{"hook_event_name": "StatusLine", "rate_limits": raw["rate_limits"]})
	}
	if cmd := userStatusLine(); cmd != "" {
		c := shellCommand(cmd)
		c.Stdin = bytes.NewReader(input)
		c.Stdout = os.Stdout
		c.Stderr = io.Discard
		if c.Run() == nil {
			return
		}
	}
	parts := []string{}
	if st.Model.DisplayName != "" {
		parts = append(parts, st.Model.DisplayName)
	}
	if p := st.ContextWindow.UsedPercentage; p != nil {
		parts = append(parts, fmt.Sprintf("ctx %.0f%%", *p))
	}
	if w, ok := st.RateLimits["five_hour"]; ok && w.UsedPercentage != nil {
		parts = append(parts, fmt.Sprintf("5h %.0f%%", *w.UsedPercentage))
	}
	if w, ok := st.RateLimits["seven_day"]; ok && w.UsedPercentage != nil {
		parts = append(parts, fmt.Sprintf("wk %.0f%%", *w.UsedPercentage))
	}
	fmt.Println(strings.Join(parts, " · "))
}

// userStatusLine returns the statusLine command from ~/.claude/settings.json.
func userStatusLine() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(home, ".claude", "settings.json"))
	if err != nil {
		return ""
	}
	var cfg struct {
		StatusLine struct {
			Type    string `json:"type"`
			Command string `json:"command"`
		} `json:"statusLine"`
	}
	if json.Unmarshal(data, &cfg) != nil || cfg.StatusLine.Type != "command" {
		return ""
	}
	// Never call ourselves: that would recurse.
	if strings.Contains(cfg.StatusLine.Command, "claude-remote") {
		return ""
	}
	return cfg.StatusLine.Command
}

func shellCommand(cmd string) *exec.Cmd {
	if runtime.GOOS == "windows" {
		return exec.Command("cmd.exe", "/d", "/s", "/c", cmd)
	}
	return exec.Command("/bin/sh", "-c", cmd)
}

// UsageStore keeps the last plan usage any session reported, on disk so a
// restart does not blank it.
type UsageStore struct {
	mu   sync.Mutex
	path string
	data struct {
		RateLimits json.RawMessage `json:"rate_limits,omitempty"`
		Updated    time.Time       `json:"updated"`
	}
}

func NewUsageStore(dataDir string) *UsageStore {
	u := &UsageStore{path: filepath.Join(dataDir, "usage.json")}
	if b, err := os.ReadFile(u.path); err == nil {
		json.Unmarshal(b, &u.data)
	}
	return u
}

func (u *UsageStore) Set(rl json.RawMessage) {
	if len(rl) == 0 || !json.Valid(rl) {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.data.RateLimits = rl
	u.data.Updated = time.Now()
	b, _ := json.Marshal(u.data)
	if err := os.WriteFile(u.path, b, 0o600); err != nil {
		log.Printf("usage: %v", err)
	}
}

func (u *UsageStore) JSON() []byte {
	u.mu.Lock()
	defer u.mu.Unlock()
	b, _ := json.Marshal(u.data)
	return b
}

func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Write(s.usage.JSON())
}

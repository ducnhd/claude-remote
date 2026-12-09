package main

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// workspaceServer is a server with a fake "cat" agent and a git repo inside
// its allowed dir.
func workspaceServer(t *testing.T) (*Server, string, string) {
	t.Helper()
	s, jwt := videoTestServer(t)
	t.Cleanup(s.work.Close)
	cmd, args := catCommand()
	s.config.Agents = []AgentDef{{Name: "fake", Cmd: cmd, Args: args}}
	repo := filepath.Join(s.config.AllowedDirs[0], "repo")
	os.MkdirAll(repo, 0o755)
	for _, a := range [][]string{
		{"init", "-q", "-b", "main"},
		{"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "init"},
	} {
		c := exec.Command("git", append([]string{"-C", repo}, a...)...)
		if out, err := c.CombinedOutput(); err != nil {
			t.Skipf("git unavailable: %v %s", err, out)
		}
	}
	return s, jwt, repo
}

func postJSON(s *Server, jwt, path string, body any) *httptest.ResponseRecorder {
	data, _ := json.Marshal(body)
	req := offerRequest(path, string(data), "http://example.com", jwt, "application/json")
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	return w
}

func TestSlugify(t *testing.T) {
	for in, want := range map[string]string{
		"Fix ACME-412: EU promo!": "fix-acme-412-eu-promo",
		"   ":                     "task",
		"Sửa lỗi":                 "s-a-l-i",
	} {
		if got := slugify(in); got != want {
			t.Errorf("slugify(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestClaudeSettingsHasHooksAndStatusLine(t *testing.T) {
	var v struct {
		TUI        string                     `json:"tui"`
		Hooks      map[string]json.RawMessage `json:"hooks"`
		StatusLine struct{ Command string }   `json:"statusLine"`
	}
	if err := json.Unmarshal([]byte(claudeSettings("/x/claude-remote")), &v); err != nil {
		t.Fatal(err)
	}
	if v.TUI != "default" {
		t.Error("the inline TUI must stay forced")
	}
	for _, ev := range []string{"Notification", "Stop", "UserPromptSubmit"} {
		if !strings.Contains(string(v.Hooks[ev]), "claude-remote") {
			t.Errorf("no %s hook: %s", ev, v.Hooks[ev])
		}
	}
	if !strings.HasSuffix(v.StatusLine.Command, " statusline") {
		t.Errorf("statusLine: %q", v.StatusLine.Command)
	}
}

func TestHookEventsDriveStateAndNotify(t *testing.T) {
	ws := NewWorkspace(t.TempDir())
	defer ws.Close()
	cmd, args := catCommand()
	ls := &LiveSession{ID: "s1", Name: "t", tm: NewTerminalManager(cmd, args), usesHook: true, started: true}
	ws.add(ls)
	if err := ls.tm.StartInDir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	defer ls.tm.Stop()
	var got []string
	ws.notify = func(_ *LiveSession, st string) { got = append(got, st) }

	ws.refresh()
	if st := ls.State(); st != stateIdle {
		t.Fatalf("before any hook: %s", st)
	}
	ws.hookEvent("s1", "UserPromptSubmit", "", "")
	ws.hookEvent("s1", "Notification", "permission_prompt", "Claude needs your permission")
	if st := ls.State(); st != stateWaiting {
		t.Fatalf("after Notification: %s", st)
	}
	ws.hookEvent("s1", "Stop", "", "All done")
	// idle_prompt fires ~60s after Stop: it must not turn "done" back into "waiting".
	ws.hookEvent("s1", "Notification", "idle_prompt", "Claude is waiting for your input")
	if len(got) != 2 || got[0] != stateWaiting || got[1] != stateDone {
		t.Fatalf("notifications %v", got)
	}
	if ls.info().Message != "All done" {
		t.Errorf("message %q", ls.info().Message)
	}
	ws.hookEvent("nope", "Stop", "", "") // unknown session: ignored
}

func TestHookPermissionRequestAndStopFailure(t *testing.T) {
	ws := NewWorkspace(t.TempDir())
	defer ws.Close()
	cmd, args := catCommand()
	ls := &LiveSession{ID: "s2", Name: "t", tm: NewTerminalManager(cmd, args), usesHook: true, started: true}
	ws.add(ls)
	if err := ls.tm.StartInDir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	defer ls.tm.Stop()
	ws.hookEvent("s2", "PreToolUse", "", "")
	ws.hookEvent("s2", "PermissionRequest", "", "")
	if st := ls.State(); st != stateWaiting {
		t.Fatalf("after PermissionRequest: %s", st)
	}
	ws.hookEvent("s2", "UserPromptSubmit", "", "")
	ws.hookEvent("s2", "StopFailure", "", "API error")
	if st := ls.State(); st != stateDone {
		t.Fatalf("after StopFailure: %s", st)
	}
}

func TestOSC7501SetsState(t *testing.T) {
	ls := &LiveSession{tm: NewTerminalManager("true", nil)}
	ls.observe([]byte("hi \x1b]7501;state=blocked:app=my-agent\x1b\\ there"))
	ls.mu.Lock()
	defer ls.mu.Unlock()
	if ls.hook != stateWaiting {
		t.Fatalf("hook state %q", ls.hook)
	}
}

func TestLiveSessionInWorktree(t *testing.T) {
	skipWithoutSh(t)
	s, jwt, repo := workspaceServer(t)

	w := postJSON(s, jwt, "/api/live/start", map[string]any{"dir": repo, "agent": "fake", "name": "Fix login", "worktree": true})
	if w.Code != 200 {
		t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	var info LiveInfo
	json.Unmarshal(w.Body.Bytes(), &info)
	if info.Branch != "cr/fix-login" || !info.Worktree || info.Dir == repo {
		t.Fatalf("worktree session: %+v", info)
	}
	if out, err := exec.Command("git", "-C", info.Dir, "branch", "--show-current").Output(); err != nil || strings.TrimSpace(string(out)) != "cr/fix-login" {
		t.Fatalf("worktree branch: %s %v", out, err)
	}
	// A second session with the same name gets its own branch and folder.
	w2 := postJSON(s, jwt, "/api/live/start", map[string]any{"dir": repo, "agent": "fake", "name": "Fix login", "worktree": true})
	var info2 LiveInfo
	json.Unmarshal(w2.Body.Bytes(), &info2)
	if info2.Branch != "cr/fix-login-2" || info2.Dir == info.Dir {
		t.Fatalf("second worktree: %+v", info2)
	}

	// The terminal of that session, not main's.
	srv := httptest.NewServer(s.mux)
	defer srv.Close()
	h := http.Header{}
	h.Add("Cookie", authCookieName+"="+jwt)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/ws/term?id="+info.ID, h)
	if err != nil {
		t.Fatal(err)
	}
	conn.WriteMessage(websocket.BinaryMessage, []byte("ping-from-phone\n"))
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	seen := ""
	for !strings.Contains(seen, "ping-from-phone") {
		_, msg, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("read: %v (seen %q)", err, seen)
		}
		seen += string(msg)
	}
	conn.Close()

	list := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/live", nil)
	req.AddCookie(&http.Cookie{Name: authCookieName, Value: jwt})
	s.mux.ServeHTTP(list, req)
	if !strings.Contains(list.Body.String(), info.ID) || !strings.Contains(list.Body.String(), `"fake"`) {
		t.Fatalf("list: %s", list.Body)
	}

	w = postJSON(s, jwt, "/api/live/stop", map[string]any{"id": info.ID, "remove": true, "delete_worktree": true})
	if w.Code != 200 {
		t.Fatalf("remove: %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(info.Dir); !os.IsNotExist(err) {
		t.Errorf("worktree folder still there: %v", err)
	}
	if out, _ := exec.Command("git", "-C", repo, "branch", "--list", "cr/fix-login").Output(); !strings.Contains(string(out), "cr/fix-login") {
		t.Error("the branch must be kept: it may hold the work")
	}
	postJSON(s, jwt, "/api/live/stop", map[string]any{"id": info2.ID, "remove": true, "delete_worktree": true})
}

func TestLiveStartRejects(t *testing.T) {
	s, jwt, repo := workspaceServer(t)
	outside := t.TempDir() // exists on every OS (unlike /etc), not under allowed_dirs
	cases := []struct {
		name string
		body map[string]any
		jwt  string
		want int
	}{
		{"no cookie", map[string]any{"dir": repo, "agent": "fake"}, "", http.StatusUnauthorized},
		{"unknown agent", map[string]any{"dir": repo, "agent": "rm"}, jwt, http.StatusBadRequest},
		{"outside allowed dirs", map[string]any{"dir": outside, "agent": "fake"}, jwt, http.StatusForbidden},
		{"worktree outside git", map[string]any{"dir": s.config.AllowedDirs[0], "agent": "fake", "worktree": true}, jwt, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if w := postJSON(s, tc.jwt, "/api/live/start", tc.body); w.Code != tc.want {
				t.Fatalf("want %d, got %d: %s", tc.want, w.Code, w.Body)
			}
		})
	}
	req := httptest.NewRequest("POST", "/api/live/start", strings.NewReader(`{"dir":"x"}`))
	req.Header.Set("Content-Type", "text/plain")
	req.AddCookie(&http.Cookie{Name: authCookieName, Value: jwt})
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("form post: %d", w.Code)
	}
}

func TestLocalHookAndUsage(t *testing.T) {
	s, jwt, _ := workspaceServer(t)
	h := s.localHandler()
	send := func(body string) int {
		req := httptest.NewRequest("POST", "http://127.0.0.1:8823/local/hook", strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:5555"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code
	}
	if c := send(`{"session":"main","hook_event_name":"StatusLine","rate_limits":{"five_hour":{"used_percentage":42,"resets_at":1}}}`); c != 200 {
		t.Fatalf("hook: %d", c)
	}
	req := httptest.NewRequest("GET", "/api/usage", nil)
	req.AddCookie(&http.Cookie{Name: authCookieName, Value: jwt})
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if !strings.Contains(w.Body.String(), `"used_percentage":42`) {
		t.Fatalf("usage: %s", w.Body)
	}
	// Survives a restart.
	if !strings.Contains(string(NewUsageStore(s.config.DataDir).JSON()), `42`) {
		t.Error("usage not persisted")
	}

	// Not from the network.
	req = httptest.NewRequest("POST", "/local/hook", strings.NewReader(`{}`))
	req.RemoteAddr = "100.64.0.2:5555"
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code == 200 {
		t.Fatal("/local/hook must be loopback only")
	}
}

func TestLiveEventsStream(t *testing.T) {
	s, jwt, _ := workspaceServer(t)
	srv := httptest.NewServer(s.mux)
	defer srv.Close()
	req, _ := http.NewRequest("GET", srv.URL+"/api/live/events", nil)
	req.AddCookie(&http.Cookie{Name: authCookieName, Value: jwt})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "data: [") {
		t.Fatalf("first event %q %v", line, err)
	}
}

func TestAgentArgsPrompt(t *testing.T) {
	claude := AgentDef{Name: "claude", Args: []string{"--add-dir", "/up"}}
	got, err := agentArgs(claude, " --dangerously-skip-permissions fix it ")
	if err != nil || strings.Join(got, "|") != "--add-dir|/up|--|--dangerously-skip-permissions fix it" {
		t.Fatalf("claude args %q %v", got, err)
	}
	if got, _ := agentArgs(claude, ""); len(got) != 2 {
		t.Errorf("no prompt: %q", got)
	}
	codex := AgentDef{Name: "codex"}
	if _, err := agentArgs(codex, "-x"); err == nil {
		t.Error("codex prompt starting with - must be refused")
	}
	if got, _ := agentArgs(codex, "fix it"); strings.Join(got, "|") != "fix it" {
		t.Errorf("codex args %q", got)
	}
}

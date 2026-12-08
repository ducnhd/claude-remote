package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// The workspace runs several agent sessions side by side, each in its own
// pty and, optionally, its own git worktree, so two agents never edit the
// same checkout. The classic single session (/api/claude/start) is the
// session "main"; everything else is created through /api/live/*.

const (
	mainSessionID = "main"
	maxSessions   = 8
	// Agents without hooks count as working while they print, and idle once
	// they have been quiet this long.
	idleAfter = 3 * time.Second
)

// Session states shown on the phone.
const (
	stateWorking = "working"
	stateWaiting = "waiting" // needs the user: a permission prompt, a question
	stateDone    = "done"    // finished its turn
	stateIdle    = "idle"
	stateExited  = "exited"
)

// AgentDef is a coding agent CLI the workspace can start. Built-ins are
// offered when found on PATH; config "agents" adds or overrides entries.
type AgentDef struct {
	Name string   `json:"name"`
	Cmd  string   `json:"cmd"`
	Args []string `json:"args,omitempty"`
}

var builtinAgents = []AgentDef{
	{Name: "codex", Cmd: "codex"},
	{Name: "opencode", Cmd: "opencode"},
	{Name: "gemini", Cmd: "gemini"},
}

type LiveSession struct {
	ID       string
	Name     string
	Agent    string
	Dir      string
	Repo     string // repository root the worktree was made from
	Branch   string
	Worktree string // path of the worktree this session owns, if any
	Created  time.Time
	tm       *TerminalManager

	mu       sync.Mutex
	started  bool
	hook     string // state reported by hooks / OSC 7501; "" = none yet
	usesHook bool   // the agent reports its state, so output is not a signal
	message  string
	lastOut  time.Time
	reported string // last state broadcast
}

// State combines what the agent reported with whether it is still running.
func (ls *LiveSession) State() string {
	if !ls.tm.Running() {
		return stateExited
	}
	ls.mu.Lock()
	defer ls.mu.Unlock()
	if ls.hook != "" {
		return ls.hook
	}
	if ls.usesHook {
		return stateIdle
	}
	if time.Since(ls.lastOut) < idleAfter {
		return stateWorking
	}
	return stateIdle
}

func (ls *LiveSession) setHook(state, msg string) {
	ls.mu.Lock()
	ls.hook = state
	if msg != "" || state == stateWorking {
		ls.message = msg
	}
	ls.mu.Unlock()
}

// osc7501 is the open agent status sequence (herdr.dev): ESC ] 7501 ; state=… BEL|ST.
var osc7501 = regexp.MustCompile(`\x1b\]7501;([^\x07\x1b]*)(?:\x07|\x1b\\)`)

func (ls *LiveSession) observe(data []byte) {
	ls.mu.Lock()
	ls.lastOut = time.Now()
	ls.mu.Unlock()
	for _, m := range osc7501.FindAllSubmatch(data, -1) {
		for _, kv := range strings.Split(string(m[1]), ":") {
			if v, ok := strings.CutPrefix(kv, "state="); ok {
				switch v {
				case "working", "busy":
					ls.setHook(stateWorking, "")
				case "blocked", "waiting":
					ls.setHook(stateWaiting, "")
				case "done":
					ls.setHook(stateDone, "")
				case "idle":
					ls.setHook(stateIdle, "")
				}
			}
		}
	}
}

// LiveInfo is a session as the phone sees it.
type LiveInfo struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Agent    string    `json:"agent"`
	Dir      string    `json:"dir"`
	Branch   string    `json:"branch,omitempty"`
	Worktree bool      `json:"worktree"`
	State    string    `json:"state"`
	Message  string    `json:"message,omitempty"`
	Created  time.Time `json:"created"`
}

func (ls *LiveSession) info() LiveInfo {
	st := ls.State()
	ls.mu.Lock()
	defer ls.mu.Unlock()
	return LiveInfo{ID: ls.ID, Name: ls.Name, Agent: ls.Agent, Dir: ls.Dir, Branch: ls.Branch,
		Worktree: ls.Worktree != "", State: st, Message: ls.message, Created: ls.Created}
}

type Workspace struct {
	mu       sync.Mutex
	sessions map[string]*LiveSession
	subs     map[chan struct{}]bool
	dataDir  string
	// notify is called when a session starts waiting for the user or
	// finishes (push notifications). May be nil.
	notify func(ls *LiveSession, state string)
	stop   chan struct{}
}

func NewWorkspace(dataDir string) *Workspace {
	ws := &Workspace{
		sessions: map[string]*LiveSession{},
		subs:     map[chan struct{}]bool{},
		dataDir:  dataDir,
		stop:     make(chan struct{}),
	}
	go ws.tick()
	return ws
}

// tick picks up state changes nothing announces: output going quiet, a
// process exiting.
func (ws *Workspace) tick() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ws.stop:
			return
		case <-t.C:
			ws.refresh()
		}
	}
}

func (ws *Workspace) Close() {
	select {
	case <-ws.stop:
	default:
		close(ws.stop)
	}
}

func (ws *Workspace) add(ls *LiveSession) {
	ls.tm.observe = ls.observe
	ls.tm.onExit = ws.refresh
	ws.mu.Lock()
	ws.sessions[ls.ID] = ls
	ws.mu.Unlock()
}

func (ws *Workspace) get(id string) *LiveSession {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return ws.sessions[id]
}

func (ws *Workspace) count() int {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return len(ws.sessions)
}

// List returns started sessions, oldest first, main always first.
func (ws *Workspace) List() []LiveInfo {
	ws.mu.Lock()
	all := make([]*LiveSession, 0, len(ws.sessions))
	for _, ls := range ws.sessions {
		all = append(all, ls)
	}
	ws.mu.Unlock()
	out := []LiveInfo{}
	for _, ls := range all {
		ls.mu.Lock()
		started := ls.started
		ls.mu.Unlock()
		if started {
			out = append(out, ls.info())
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if (out[i].ID == mainSessionID) != (out[j].ID == mainSessionID) {
			return out[i].ID == mainSessionID
		}
		return out[i].Created.Before(out[j].Created)
	})
	return out
}

// refresh recomputes every state, broadcasts changes and notifies on
// sessions that now need the user or have finished.
func (ws *Workspace) refresh() {
	ws.mu.Lock()
	all := make([]*LiveSession, 0, len(ws.sessions))
	for _, ls := range ws.sessions {
		all = append(all, ls)
	}
	notify := ws.notify
	ws.mu.Unlock()
	changed := false
	for _, ls := range all {
		st := ls.State()
		ls.mu.Lock()
		old := ls.reported
		started := ls.started
		if st != old {
			ls.reported = st
		}
		ls.mu.Unlock()
		if !started || st == old {
			continue
		}
		changed = true
		if notify != nil && old != "" && (st == stateWaiting || st == stateDone) {
			notify(ls, st)
		}
	}
	if changed {
		ws.broadcast()
	}
}

func (ws *Workspace) broadcast() {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	for ch := range ws.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (ws *Workspace) subscribe() chan struct{} {
	ch := make(chan struct{}, 1)
	ws.mu.Lock()
	ws.subs[ch] = true
	ws.mu.Unlock()
	return ch
}

func (ws *Workspace) unsubscribe(ch chan struct{}) {
	ws.mu.Lock()
	delete(ws.subs, ch)
	ws.mu.Unlock()
}

// hookEvent applies a Claude Code hook event to its session.
// notificationType is Claude Code's notification_type; "" comes from older
// CLIs that did not send it.
func (ws *Workspace) hookEvent(id, event, notificationType, msg string) {
	ls := ws.get(id)
	if ls == nil {
		return
	}
	switch event {
	case "UserPromptSubmit", "PreToolUse", "PostToolUse", "SessionStart":
		ls.setHook(stateWorking, "")
	case "PermissionRequest":
		ls.setHook(stateWaiting, "Permission needed")
	case "Notification":
		// idle_prompt fires ~60s after Stop and auth_*/quota_* are not
		// questions: only prompts that block on the user mean "waiting".
		switch {
		case notificationType == "", notificationType == "permission_prompt",
			strings.HasPrefix(notificationType, "elicitation"):
			ls.setHook(stateWaiting, msg)
		default:
			return
		}
	case "Stop", "StopFailure":
		ls.setHook(stateDone, msg)
	case "SessionEnd":
		ls.setHook(stateExited, "")
	default:
		return
	}
	ws.refresh()
}

func newSessionID() string {
	b := make([]byte, 4)
	rand.Read(b)
	return hex.EncodeToString(b)
}

var slugRe = regexp.MustCompile(`[^a-z0-9]+`)

func slugify(s string) string {
	s = strings.Trim(slugRe.ReplaceAllString(strings.ToLower(s), "-"), "-")
	if len(s) > 32 {
		s = strings.Trim(s[:32], "-")
	}
	if s == "" {
		s = "task"
	}
	return s
}

func gitOut(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = childEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// gitRaw is gitOut without trimming, for output whose whitespace matters.
func gitRaw(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = childEnv()
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return string(out), nil
}

// createWorktree makes a fresh branch cr/<slug> from HEAD in a worktree
// under the data dir, outside the repository so it never shows up in the
// repo's own status.
func createWorktree(dir, name, dataDir string) (path, branch, root string, err error) {
	root, err = gitOut(dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", "", "", errors.New("not a git repository: " + dir)
	}
	slug := slugify(name)
	base := filepath.Join(dataDir, "worktrees", filepath.Base(root)+"-"+slug)
	path, branch = base, "cr/"+slug
	for i := 2; ; i++ {
		_, statErr := os.Stat(path)
		_, brErr := gitOut(root, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
		if os.IsNotExist(statErr) && brErr != nil {
			break
		}
		path, branch = fmt.Sprintf("%s-%d", base, i), fmt.Sprintf("cr/%s-%d", slug, i)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", "", "", err
	}
	if _, err := gitOut(root, "worktree", "add", "-b", branch, path, "HEAD"); err != nil {
		return "", "", "", err
	}
	return path, branch, root, nil
}

// lookAgent resolves an agent command against the PATH the agent will get.
func lookAgent(cmd string) (string, bool) {
	if filepath.IsAbs(cmd) {
		if st, err := os.Stat(cmd); err == nil && !st.IsDir() {
			return cmd, true
		}
		return "", false
	}
	path := ""
	for _, kv := range childEnv() {
		if k, v, ok := strings.Cut(kv, "="); ok && fold(k) == fold("PATH") {
			path = v
		}
	}
	for _, d := range filepath.SplitList(path) {
		for _, name := range execNames(cmd) {
			p := filepath.Join(d, name)
			if st, err := os.Stat(p); err == nil && !st.IsDir() && isExecutable(st) {
				return p, true
			}
		}
	}
	return "", false
}

// agents lists what can be started: Claude always, built-ins found on
// PATH, then config entries (which may replace a built-in by name).
func (s *Server) agents() []AgentDef {
	out := []AgentDef{{Name: "claude", Cmd: s.config.ClaudePath, Args: s.claudeArgs}}
	seen := map[string]int{"claude": 0}
	for _, a := range builtinAgents {
		if p, ok := lookAgent(a.Cmd); ok {
			seen[a.Name] = len(out)
			out = append(out, AgentDef{Name: a.Name, Cmd: p, Args: a.Args})
		}
	}
	for _, a := range s.config.Agents {
		if a.Name == "" || a.Cmd == "" {
			continue
		}
		if i, ok := seen[a.Name]; ok {
			out[i] = a
			continue
		}
		seen[a.Name] = len(out)
		out = append(out, a)
	}
	return out
}

func (s *Server) agentByName(name string) (AgentDef, bool) {
	for _, a := range s.agents() {
		if a.Name == name {
			return a, true
		}
	}
	return AgentDef{}, false
}

// agentArgs appends the first prompt. For Claude it goes after "--": the
// variadic --add-dir in claudeArgs would otherwise swallow it as a directory,
// and a prompt starting with "-" would be parsed as a flag. Other agents'
// parsers are not known well enough to rely on "--", so a leading "-" is
// refused for them.
func agentArgs(agent AgentDef, prompt string) ([]string, error) {
	args := append([]string{}, agent.Args...)
	p := strings.TrimSpace(prompt)
	if p == "" {
		return args, nil
	}
	if agent.Name == "claude" {
		return append(args, "--", p), nil
	}
	if strings.HasPrefix(p, "-") {
		return nil, errors.New("the prompt cannot start with '-'")
	}
	return append(args, p), nil
}

// hookEnv tells the agent's hooks where to report and as which session.
func (s *Server) hookEnv(id string) []string {
	return []string{
		"CLAUDE_REMOTE_SESSION=" + id,
		fmt.Sprintf("CLAUDE_REMOTE_HOOK=http://127.0.0.1:%d/local/hook", s.config.Port+1),
	}
}

type liveStartRequest struct {
	Dir      string `json:"dir"`
	Agent    string `json:"agent"`
	Name     string `json:"name"`
	Prompt   string `json:"prompt"`
	Worktree bool   `json:"worktree"`
}

// startLive creates and starts a workspace session. Shared by the API and
// scheduled automations.
func (s *Server) startLive(req liveStartRequest) (*LiveSession, int, error) {
	if s.work.count() >= maxSessions+1 { // +1: main is always registered
		return nil, http.StatusConflict, fmt.Errorf("at most %d sessions at once: stop one first", maxSessions)
	}
	if req.Agent == "" {
		req.Agent = "claude"
	}
	agent, ok := s.agentByName(req.Agent)
	if !ok {
		return nil, http.StatusBadRequest, errors.New("unknown agent: " + req.Agent)
	}
	dir, status, msg := s.resolveProjectDir(req.Dir)
	if status != 0 {
		return nil, status, errors.New(msg)
	}
	args, err := agentArgs(agent, req.Prompt)
	if err != nil {
		return nil, http.StatusBadRequest, err
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = strings.TrimSpace(req.Prompt)
		if len(name) > 40 {
			name = name[:40]
		}
	}
	if name == "" {
		name = agent.Name + " in " + filepath.Base(dir)
	}
	ls := &LiveSession{ID: newSessionID(), Name: name, Agent: agent.Name, Dir: dir, Created: time.Now()}
	if req.Worktree {
		path, branch, root, err := createWorktree(dir, name, s.config.DataDir)
		if err != nil {
			return nil, http.StatusBadRequest, err
		}
		ls.Dir, ls.Branch, ls.Repo, ls.Worktree = path, branch, root, path
	} else if b, err := gitOut(dir, "branch", "--show-current"); err == nil {
		ls.Branch = b
	}
	ls.tm = NewTerminalManager(agent.Cmd, args)
	ls.tm.extraEnv = s.hookEnv(ls.ID)
	ls.usesHook = agent.Name == "claude"
	ls.started = true
	s.work.add(ls)
	if err := ls.tm.StartInDir(ls.Dir); err != nil {
		s.removeLive(ls, true)
		return nil, http.StatusInternalServerError, fmt.Errorf("start %s: %w", agent.Name, err)
	}
	log.Printf("workspace: started %s %q (%s) in %s", agent.Name, name, ls.ID, ls.Dir)
	s.work.refresh()
	return ls, 0, nil
}

// removeLive stops a session and forgets it; deleteWorktree also removes
// its worktree directory (the branch is kept: it may hold the work).
func (s *Server) removeLive(ls *LiveSession, deleteWorktree bool) error {
	ls.tm.Stop()
	s.work.mu.Lock()
	delete(s.work.sessions, ls.ID)
	s.work.mu.Unlock()
	var err error
	if deleteWorktree && ls.Worktree != "" {
		_, err = gitOut(ls.Repo, "worktree", "remove", "--force", ls.Worktree)
	}
	s.work.broadcast()
	return err
}

// stopAllLive ends every session's process (server shutdown). Worktrees
// stay: they may hold uncommitted work.
func (s *Server) stopAllLive() {
	s.work.mu.Lock()
	all := make([]*LiveSession, 0, len(s.work.sessions))
	for _, ls := range s.work.sessions {
		all = append(all, ls)
	}
	s.work.mu.Unlock()
	for _, ls := range all {
		ls.tm.Stop()
	}
	s.work.Close()
}

// markMainStarted shows the main session in the list once it runs, in dir.
func (s *Server) markMainStarted(dir string) {
	ls := s.work.get(mainSessionID)
	ls.mu.Lock()
	ls.started = true
	ls.Dir = dir
	ls.hook = ""
	ls.message = ""
	ls.reported = ""
	ls.mu.Unlock()
	if b, err := gitOut(dir, "branch", "--show-current"); err == nil {
		ls.mu.Lock()
		ls.Branch = b
		ls.mu.Unlock()
	}
	s.work.refresh()
}

// liveSession finds the session named by ?id= or a JSON body field.
func (s *Server) liveSession(id string) *LiveSession {
	if id == "" {
		id = mainSessionID
	}
	return s.work.get(id)
}

func (s *Server) handleLiveList(w http.ResponseWriter, r *http.Request) {
	names := []string{}
	for _, a := range s.agents() {
		names = append(names, a.Name)
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": s.work.List(), "agents": names})
}

func (s *Server) handleLiveStart(w http.ResponseWriter, r *http.Request) {
	if !jsonPost(w, r) {
		return
	}
	var req liveStartRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}
	ls, status, err := s.startLive(req)
	if err != nil {
		writeJSONError(w, status, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, ls.info())
}

func (s *Server) handleLiveStop(w http.ResponseWriter, r *http.Request) {
	if !jsonPost(w, r) {
		return
	}
	var req struct {
		ID             string `json:"id"`
		Remove         bool   `json:"remove"`
		DeleteWorktree bool   `json:"delete_worktree"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}
	ls := s.work.get(req.ID)
	if ls == nil {
		writeJSONError(w, http.StatusNotFound, "no such session")
		return
	}
	if req.ID == mainSessionID || !req.Remove {
		ls.tm.Stop()
		s.work.refresh()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	if err := s.removeLive(ls, req.DeleteWorktree); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleLiveEvents streams the session list (Server-Sent Events) whenever
// a state changes, so the phone's sidebar is live without polling.
func (s *Server) handleLiveEvents(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		writeJSONError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	ch := s.work.subscribe()
	defer s.work.unsubscribe(ch)
	send := func() bool {
		data, _ := json.Marshal(s.work.List())
		if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
			return false
		}
		fl.Flush()
		return true
	}
	if !send() {
		return
	}
	// Proxies (cloudflared) drop silent streams; a comment keeps it open.
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ch:
			if !send() {
				return
			}
		case <-ping.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
			fl.Flush()
		}
	}
}

// handleTermWS attaches to the session named by ?id= (default: main).
func (s *Server) handleTermWS(w http.ResponseWriter, r *http.Request) {
	ls := s.liveSession(r.URL.Query().Get("id"))
	if ls == nil {
		writeJSONError(w, http.StatusNotFound, "no such session")
		return
	}
	ls.tm.WebSocketHandler()(w, r)
}

// handleLocalHook receives Claude Code hook events from `claude-remote
// hook`, which the agent runs with CLAUDE_REMOTE_SESSION set. Loopback only.
func (s *Server) handleLocalHook(w http.ResponseWriter, r *http.Request) {
	if !s.localOnly(w, r) {
		return
	}
	var ev struct {
		Session    string          `json:"session"`
		Event      string          `json:"hook_event_name"`
		Message    string          `json:"message"`
		NotifType  string          `json:"notification_type"`
		RateLimits json.RawMessage `json:"rate_limits"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&ev); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid event")
		return
	}
	if ev.Event == "StatusLine" {
		s.usage.Set(ev.RateLimits)
	} else {
		s.work.hookEvent(ev.Session, ev.Event, ev.NotifType, ev.Message)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Automations: a prompt that starts a workspace session on a schedule —
// nightly dependency bumps, a weekly triage. The session runs like any
// other, so its push notification says when it needs the user or is done.

type Schedule struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Dir      string    `json:"dir"`
	Agent    string    `json:"agent"`
	Prompt   string    `json:"prompt"`
	Worktree bool      `json:"worktree"`
	Every    string    `json:"every"`             // "hour", "day" or "week"
	Time     string    `json:"time,omitempty"`    // "HH:MM" local, for day/week
	Weekday  int       `json:"weekday,omitempty"` // 0 = Sunday, for week
	Enabled  bool      `json:"enabled"`
	LastRun  time.Time `json:"last_run,omitzero"`
	LastErr  string    `json:"last_error,omitempty"`
	NextRun  time.Time `json:"next_run,omitzero"`
}

var hhmm = regexp.MustCompile(`^([01]\d|2[0-3]):([0-5]\d)$`)

func (sc *Schedule) validate() error {
	if strings.TrimSpace(sc.Prompt) == "" {
		return errors.New("a prompt is required")
	}
	switch sc.Every {
	case "hour":
	case "day", "week":
		if !hhmm.MatchString(sc.Time) {
			return errors.New("time must be HH:MM")
		}
		if sc.Weekday < 0 || sc.Weekday > 6 {
			return errors.New("weekday must be 0-6")
		}
	default:
		return errors.New(`every must be "hour", "day" or "week"`)
	}
	return nil
}

// next returns the first run strictly after t.
func (sc *Schedule) next(t time.Time) time.Time {
	if sc.Every == "hour" {
		return t.Truncate(time.Hour).Add(time.Hour)
	}
	var h, m int
	fmt.Sscanf(sc.Time, "%d:%d", &h, &m)
	n := time.Date(t.Year(), t.Month(), t.Day(), h, m, 0, 0, t.Location())
	for !n.After(t) || (sc.Every == "week" && int(n.Weekday()) != sc.Weekday) {
		n = n.AddDate(0, 0, 1)
	}
	return n
}

type Scheduler struct {
	mu    sync.Mutex
	path  string
	items []*Schedule
	// start launches a run; swapped out in tests.
	start func(sc Schedule) error
	stop  chan struct{}
}

func NewScheduler(dataDir string, start func(Schedule) error) *Scheduler {
	sch := &Scheduler{path: filepath.Join(dataDir, "schedules.json"), start: start, stop: make(chan struct{})}
	if b, err := os.ReadFile(sch.path); err == nil {
		json.Unmarshal(b, &sch.items)
	}
	// A run missed while the Mac was off is skipped, not replayed.
	now := time.Now()
	for _, sc := range sch.items {
		if sc.NextRun.Before(now) {
			sc.NextRun = sc.next(now)
		}
	}
	return sch
}

func (sch *Scheduler) Run() {
	t := time.NewTicker(20 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-sch.stop:
			return
		case now := <-t.C:
			sch.runDue(now)
		}
	}
}

func (sch *Scheduler) Close() {
	select {
	case <-sch.stop:
	default:
		close(sch.stop)
	}
}

func (sch *Scheduler) runDue(now time.Time) {
	sch.mu.Lock()
	var due []*Schedule
	for _, sc := range sch.items {
		if sc.Enabled && !sc.NextRun.After(now) {
			sc.NextRun = sc.next(now)
			due = append(due, sc)
		}
	}
	sch.mu.Unlock()
	for _, sc := range due {
		sch.fire(sc, now)
	}
	if len(due) > 0 {
		sch.save()
	}
}

// fire starts the automation and records the outcome; it returns the start
// error so callers need not read sc.LastErr outside sch.mu.
func (sch *Scheduler) fire(sc *Schedule, now time.Time) error {
	sch.mu.Lock()
	copy := *sc
	sch.mu.Unlock()
	err := sch.start(copy)
	sch.mu.Lock()
	sc.LastRun = now
	sc.LastErr = ""
	if err != nil {
		sc.LastErr = err.Error()
		log.Printf("automation %q: %v", sc.Name, err)
	}
	sch.mu.Unlock()
	return err
}

func (sch *Scheduler) save() {
	sch.mu.Lock()
	b, _ := json.MarshalIndent(sch.items, "", "  ")
	sch.mu.Unlock()
	if err := os.WriteFile(sch.path, b, 0o600); err != nil {
		log.Printf("automations: %v", err)
	}
}

func (sch *Scheduler) List() []Schedule {
	sch.mu.Lock()
	defer sch.mu.Unlock()
	out := make([]Schedule, 0, len(sch.items))
	for _, sc := range sch.items {
		out = append(out, *sc)
	}
	return out
}

// Put adds a schedule, or replaces the one with the same ID.
func (sch *Scheduler) Put(sc Schedule) Schedule {
	if sc.ID == "" {
		sc.ID = newSessionID()
	}
	sc.NextRun = sc.next(time.Now())
	sch.mu.Lock()
	replaced := false
	for i, old := range sch.items {
		if old.ID == sc.ID {
			sc.LastRun, sc.LastErr = old.LastRun, old.LastErr
			sch.items[i] = &sc
			replaced = true
		}
	}
	if !replaced {
		sch.items = append(sch.items, &sc)
	}
	sch.mu.Unlock()
	sch.save()
	return sc
}

func (sch *Scheduler) Delete(id string) bool {
	sch.mu.Lock()
	found := false
	out := sch.items[:0]
	for _, sc := range sch.items {
		if sc.ID == id {
			found = true
			continue
		}
		out = append(out, sc)
	}
	sch.items = out
	sch.mu.Unlock()
	if found {
		sch.save()
	}
	return found
}

func (sch *Scheduler) RunNow(id string) error {
	sch.mu.Lock()
	var sc *Schedule
	for _, s := range sch.items {
		if s.ID == id {
			sc = s
		}
	}
	sch.mu.Unlock()
	if sc == nil {
		return errors.New("no such automation")
	}
	err := sch.fire(sc, time.Now())
	sch.save()
	return err
}

// startScheduled is the scheduler's start: a workspace session with the
// automation's prompt.
func (s *Server) startScheduled(sc Schedule) error {
	_, _, err := s.startLive(liveStartRequest{
		Dir: sc.Dir, Agent: sc.Agent, Prompt: sc.Prompt, Worktree: sc.Worktree,
		Name: "⏰ " + sc.Name,
	})
	return err
}

func (s *Server) handleSchedules(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, map[string]any{"automations": s.sched.List()})
		return
	}
	if !jsonPost(w, r) {
		return
	}
	var req struct {
		Schedule
		Action string `json:"action"` // "save" (default), "delete", "run"
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}
	switch req.Action {
	case "delete":
		if !s.sched.Delete(req.ID) {
			writeJSONError(w, http.StatusNotFound, "no such automation")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	case "run":
		if err := s.sched.RunNow(req.ID); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	case "", "save":
		sc := req.Schedule
		if err := sc.validate(); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		// Check the folder and agent now, not at 2 AM.
		if _, status, msg := s.resolveProjectDir(sc.Dir); status != 0 {
			writeJSONError(w, status, msg)
			return
		}
		if sc.Agent == "" {
			sc.Agent = "claude"
		}
		if _, ok := s.agentByName(sc.Agent); !ok {
			writeJSONError(w, http.StatusBadRequest, "unknown agent: "+sc.Agent)
			return
		}
		if strings.TrimSpace(sc.Name) == "" {
			sc.Name = truncate(sc.Prompt, 40)
		}
		writeJSON(w, http.StatusOK, s.sched.Put(sc))
	default:
		writeJSONError(w, http.StatusBadRequest, "unknown action")
	}
}

package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestScheduleNext(t *testing.T) {
	loc := time.Local
	at := func(s string) time.Time { tm, _ := time.ParseInLocation("2006-01-02 15:04", s, loc); return tm }
	cases := []struct {
		sc   Schedule
		now  string
		want string
	}{
		{Schedule{Every: "hour"}, "2026-11-12 10:20", "2026-11-12 11:00"},
		{Schedule{Every: "day", Time: "02:00"}, "2026-11-12 10:20", "2026-11-13 02:00"},
		{Schedule{Every: "day", Time: "18:00"}, "2026-11-12 10:20", "2026-11-12 18:00"},
		{Schedule{Every: "day", Time: "10:20"}, "2026-11-12 10:20", "2026-11-13 10:20"},              // strictly after
		{Schedule{Every: "week", Time: "09:00", Weekday: 1}, "2026-11-12 10:20", "2026-11-16 09:00"}, // Thu → Mon
	}
	for _, c := range cases {
		if got := c.sc.next(at(c.now)); !got.Equal(at(c.want)) {
			t.Errorf("%+v from %s: got %s, want %s", c.sc, c.now, got.Format("2006-01-02 15:04"), c.want)
		}
	}
}

func TestScheduleValidate(t *testing.T) {
	bad := []Schedule{
		{Every: "day", Time: "2am", Prompt: "x"},
		{Every: "day", Time: "25:00", Prompt: "x"},
		{Every: "minute", Prompt: "x"},
		{Every: "hour"},
		{Every: "week", Time: "09:00", Weekday: 7, Prompt: "x"},
	}
	for _, sc := range bad {
		if sc.validate() == nil {
			t.Errorf("accepted %+v", sc)
		}
	}
	if err := (&Schedule{Every: "week", Time: "09:00", Weekday: 1, Prompt: "x"}).validate(); err != nil {
		t.Error(err)
	}
}

func TestSchedulerRunsDueAndPersists(t *testing.T) {
	dir := t.TempDir()
	var ran []string
	sch := NewScheduler(dir, func(sc Schedule) error { ran = append(ran, sc.Prompt); return nil })
	sc := sch.Put(Schedule{Name: "deps", Prompt: "bump deps", Every: "hour", Enabled: true})
	sch.Put(Schedule{Name: "off", Prompt: "never", Every: "hour", Enabled: false})

	sch.runDue(sc.NextRun.Add(-time.Second))
	if len(ran) != 0 {
		t.Fatal("ran early")
	}
	sch.runDue(sc.NextRun)
	if len(ran) != 1 || ran[0] != "bump deps" {
		t.Fatalf("ran %v", ran)
	}
	sch.runDue(sc.NextRun) // already advanced: no double run
	if len(ran) != 1 {
		t.Fatalf("double run %v", ran)
	}
	again := NewScheduler(dir, nil)
	if l := again.List(); len(l) != 2 || l[0].LastRun.IsZero() {
		t.Fatalf("not persisted: %+v", l)
	}
	if !sch.Delete(sc.ID) || len(sch.List()) != 1 {
		t.Fatal("delete")
	}
}

func TestAutomationsAPI(t *testing.T) {
	s, jwt, repo := workspaceServer(t)
	w := postJSON(s, jwt, "/api/automations", map[string]any{"dir": repo, "agent": "fake", "prompt": "nightly", "every": "day", "time": "02:00", "enabled": true})
	if w.Code != 200 {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
	var sc Schedule
	json.Unmarshal(w.Body.Bytes(), &sc)
	if sc.ID == "" || sc.NextRun.IsZero() || sc.Name != "nightly" {
		t.Fatalf("saved %+v", sc)
	}
	outside, _ := json.Marshal(t.TempDir()) // exists on every OS, not under allowed_dirs
	for body, want := range map[string]int{
		`{"dir":` + string(outside) + `,"prompt":"x","every":"hour"}`:     403,
		`{"dir":"` + repo + `","agent":"rm","prompt":"x","every":"hour"}`: 400,
		`{"dir":"` + repo + `","prompt":"x","every":"day","time":"9"}`:    400,
		`{"action":"delete","id":"nope"}`:                                 404,
	} {
		if w := postJSON(s, jwt, "/api/automations", json.RawMessage(body)); w.Code != want {
			t.Errorf("%s: want %d, got %d %s", body, want, w.Code, w.Body)
		}
	}
	// Run now starts a real workspace session with the prompt.
	w = postJSON(s, jwt, "/api/automations", map[string]any{"action": "run", "id": sc.ID})
	if w.Code != 200 {
		t.Fatalf("run: %d %s", w.Code, w.Body)
	}
	list := getAuthed(s, jwt, "/api/live").Body.String()
	if !strings.Contains(list, "⏰ nightly") {
		t.Fatalf("no session for the run: %s", list)
	}
	s.stopAllLive()
}

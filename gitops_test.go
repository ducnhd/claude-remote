package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func getAuthed(s *Server, jwt, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", path, nil)
	req.AddCookie(&http.Cookie{Name: authCookieName, Value: jwt})
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	return w
}

func TestValidGitPath(t *testing.T) {
	for p, want := range map[string]bool{
		"src/a.go": true, "a b.txt": true, "": false, "/etc/passwd": false,
		"../x": false, "a/../../x": false, "--output=x": false,
	} {
		if validGitPath(p) != want {
			t.Errorf("validGitPath(%q) != %v", p, want)
		}
	}
}

func TestGitReviewAndCommit(t *testing.T) {
	skipWithoutSh(t)
	s, jwt, repo := workspaceServer(t)
	os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o644)
	exec.Command("git", "-C", repo, "add", ".").Run()
	exec.Command("git", "-C", repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "readme").Run()

	w := postJSON(s, jwt, "/api/live/start", map[string]any{"dir": repo, "agent": "fake", "name": "docs", "worktree": true})
	var info LiveInfo
	json.Unmarshal(w.Body.Bytes(), &info)
	defer postJSON(s, jwt, "/api/live/stop", map[string]any{"id": info.ID, "remove": true, "delete_worktree": true})

	os.WriteFile(filepath.Join(info.Dir, "README.md"), []byte("hello\nworld\n"), 0o644)
	os.WriteFile(filepath.Join(info.Dir, "new.txt"), []byte("a\nb\n"), 0o644)
	os.WriteFile(filepath.Join(info.Dir, "ghi chú.txt"), []byte("x\n"), 0o644)

	w = getAuthed(s, jwt, "/api/git/status?id="+info.ID)
	var st struct {
		Git    bool
		Branch string
		Files  []gitFile
	}
	json.Unmarshal(w.Body.Bytes(), &st)
	if !st.Git || st.Branch != "cr/docs" || len(st.Files) != 3 {
		t.Fatalf("status: %s", w.Body)
	}
	paths := map[string]bool{}
	for _, f := range st.Files {
		paths[f.Path] = true
	}
	// " M README.md" keeps its leading space; non-ASCII names come unquoted.
	for _, want := range []string{"README.md", "new.txt", "ghi chú.txt"} {
		if !paths[want] {
			t.Errorf("missing %q in %v", want, paths)
		}
	}
	for _, f := range st.Files {
		if f.Path == "README.md" && (f.Added != 1 || f.Deleted != 0) {
			t.Errorf("numstat README: %+v", f)
		}
		if f.Path == "new.txt" && (f.Status != "??" || f.Added != 2) {
			t.Errorf("untracked: %+v", f)
		}
	}

	if d := getAuthed(s, jwt, "/api/git/diff?id="+info.ID+"&path=README.md").Body.String(); !strings.Contains(d, "+world") {
		t.Errorf("diff: %s", d)
	}
	if d := getAuthed(s, jwt, "/api/git/diff?id="+info.ID+"&path=new.txt").Body.String(); !strings.Contains(d, "+b") {
		t.Errorf("untracked diff: %s", d)
	}
	if d := getAuthed(s, jwt, "/api/git/diff?id="+info.ID+"&path="+url.QueryEscape("ghi chú.txt")).Body.String(); !strings.Contains(d, "+x") {
		t.Errorf("non-ASCII diff: %s", d)
	}
	if c := getAuthed(s, jwt, "/api/git/diff?id="+info.ID+"&path=../../etc/passwd").Code; c != 400 {
		t.Errorf("traversal: %d", c)
	}

	exec.Command("git", "-C", info.Dir, "config", "user.name", "t").Run()
	exec.Command("git", "-C", info.Dir, "config", "user.email", "t@t").Run()
	if c := postJSON(s, jwt, "/api/git/commit", map[string]any{"id": info.ID, "message": " "}).Code; c != 400 {
		t.Errorf("empty message: %d", c)
	}
	w = postJSON(s, jwt, "/api/git/commit", map[string]any{"id": info.ID, "message": "docs: say world", "push": true})
	if w.Code != 200 || !strings.Contains(w.Body.String(), "push_error") {
		t.Fatalf("commit (no remote, so the push must fail but the commit stand): %d %s", w.Code, w.Body)
	}
	if log, _ := exec.Command("git", "-C", info.Dir, "log", "-1", "--format=%s").Output(); strings.TrimSpace(string(log)) != "docs: say world" {
		t.Errorf("last commit %q", log)
	}
	w = getAuthed(s, jwt, "/api/git/status?id="+info.ID)
	if !strings.Contains(w.Body.String(), `"files":[]`) {
		t.Errorf("clean after commit: %s", w.Body)
	}
}

func TestGitNeedsAuthAndSession(t *testing.T) {
	s, jwt, _ := workspaceServer(t)
	if c := getAuthed(s, "", "/api/git/status?id=main").Code; c != 401 {
		t.Errorf("no cookie: %d", c)
	}
	if c := getAuthed(s, jwt, "/api/git/status?id=nope").Code; c != 404 {
		t.Errorf("unknown session: %d", c)
	}
}

func TestGitPushToDefaultBranchNeedsConfirmation(t *testing.T) {
	skipWithoutSh(t)
	s, jwt, repo := workspaceServer(t)
	origin := filepath.Join(t.TempDir(), "origin.git")
	for _, a := range [][]string{
		{"init", "-q", "--bare", origin},
		{"-C", repo, "remote", "add", "origin", origin},
		{"-C", repo, "push", "-q", "-u", "origin", "main"},
		{"-C", repo, "remote", "set-head", "origin", "main"},
		{"-C", repo, "config", "user.name", "t"},
		{"-C", repo, "config", "user.email", "t@t"},
	} {
		if out, err := exec.Command("git", a...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", a, err, out)
		}
	}
	w := postJSON(s, jwt, "/api/live/start", map[string]any{"dir": repo, "agent": "fake", "name": "direct"})
	var info LiveInfo
	json.Unmarshal(w.Body.Bytes(), &info)
	defer postJSON(s, jwt, "/api/live/stop", map[string]any{"id": info.ID, "remove": true})

	os.WriteFile(filepath.Join(repo, "a.txt"), []byte("a\n"), 0o644)
	body := map[string]any{"id": info.ID, "message": "add a", "push": true}
	if w := postJSON(s, jwt, "/api/git/commit", body); w.Code != 409 || !strings.Contains(w.Body.String(), "default branch") {
		t.Fatalf("unconfirmed push to main: %d %s", w.Code, w.Body)
	}
	if out, _ := exec.Command("git", "-C", repo, "log", "-1", "--format=%s").Output(); strings.TrimSpace(string(out)) == "add a" {
		t.Fatal("refused push must not commit")
	}
	if w := postJSON(s, jwt, "/api/git/pr", map[string]any{"id": info.ID}); w.Code != 409 && w.Code != 501 {
		t.Errorf("PR from main: %d %s", w.Code, w.Body)
	}
	body["allow_default"] = true
	if w := postJSON(s, jwt, "/api/git/commit", body); w.Code != 200 || !strings.Contains(w.Body.String(), `"pushed":true`) {
		t.Fatalf("confirmed push: %d %s", w.Code, w.Body)
	}
}

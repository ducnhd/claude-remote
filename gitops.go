package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Review and ship a session's work from the phone: changed files with line
// counts, per-file diffs, commit (optionally push) and opening a pull
// request with gh. Everything runs in the session's own directory, which
// was checked against allowed_dirs when the session started.

const maxDiffBytes = 512 << 10

type gitFile struct {
	Path    string `json:"path"`
	Status  string `json:"status"` // porcelain XY, "??" untracked
	Added   int    `json:"added"`
	Deleted int    `json:"deleted"`
}

func (s *Server) gitSession(w http.ResponseWriter, id string) *LiveSession {
	ls := s.liveSession(id)
	if ls == nil {
		writeJSONError(w, http.StatusNotFound, "no such session")
		return nil
	}
	return ls
}

func (ls *LiveSession) dir() string {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	return ls.Dir
}

// onDefaultBranch returns the branch name when dir is checked out on the
// remote's default branch (origin/HEAD), else "". Unknown means "".
func onDefaultBranch(dir string) string {
	cur, err := gitOut(dir, "branch", "--show-current")
	if err != nil || cur == "" {
		return ""
	}
	def, err := gitOut(dir, "symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD")
	if err != nil || strings.TrimPrefix(def, "origin/") != cur {
		return ""
	}
	return cur
}

// validGitPath keeps diff requests to plain repository-relative paths.
func validGitPath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.HasPrefix(p, "-") || strings.Contains(p, "\\") {
		return false
	}
	for _, part := range strings.Split(p, "/") {
		if part == ".." {
			return false
		}
	}
	return true
}

func (s *Server) handleGitStatus(w http.ResponseWriter, r *http.Request) {
	ls := s.gitSession(w, r.URL.Query().Get("id"))
	if ls == nil {
		return
	}
	dir := ls.dir()
	if dir == "" {
		writeJSONError(w, http.StatusConflict, "session has not started")
		return
	}
	if _, err := gitOut(dir, "rev-parse", "--is-inside-work-tree"); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"git": false})
		return
	}
	branch, _ := gitOut(dir, "branch", "--show-current")
	upstream, _ := gitOut(dir, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}")
	ahead, behind := 0, 0
	if upstream != "" {
		if lr, err := gitOut(dir, "rev-list", "--left-right", "--count", "HEAD...@{u}"); err == nil {
			if f := strings.Fields(lr); len(f) == 2 {
				ahead, _ = strconv.Atoi(f[0])
				behind, _ = strconv.Atoi(f[1])
			}
		}
	}
	// -z: paths come raw (no C-quoting of non-ASCII names) and NUL-separated;
	// gitRaw keeps the leading space of " M path" that gitOut would trim.
	porcelain, err := gitRaw(dir, "status", "--porcelain=v1", "-z", "-uall")
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	files := []gitFile{}
	index := map[string]int{}
	recs := strings.Split(porcelain, "\x00")
	for i := 0; i < len(recs); i++ {
		rec := recs[i]
		if len(rec) < 4 {
			continue
		}
		st, path := rec[:2], rec[3:]
		if st[0] == 'R' || st[0] == 'C' { // rename/copy: the old name follows
			i++
		}
		index[path] = len(files)
		files = append(files, gitFile{Path: path, Status: st})
	}
	// Line counts against HEAD, staged and unstaged together.
	if numstat, err := gitRaw(dir, "diff", "HEAD", "--numstat", "-z"); err == nil {
		recs := strings.Split(numstat, "\x00")
		for i := 0; i < len(recs); i++ {
			f := strings.SplitN(recs[i], "\t", 3)
			if len(f) != 3 {
				continue
			}
			path := f[2]
			if path == "" && i+2 < len(recs) { // rename: "\0old\0new"
				path = recs[i+2]
				i += 2
			}
			if j, ok := index[path]; ok {
				files[j].Added, _ = strconv.Atoi(f[0])
				files[j].Deleted, _ = strconv.Atoi(f[1])
			}
		}
	}
	// New files are not in the diff against HEAD: count their lines.
	for i := range files {
		if files[i].Status == "??" {
			files[i].Added = countLines(filepath.Join(dir, files[i].Path))
		}
	}
	_, hasGH := lookAgent("gh")
	writeJSON(w, http.StatusOK, map[string]any{
		"git": true, "branch": branch, "upstream": upstream, "ahead": ahead, "behind": behind,
		"files": files, "gh": hasGH,
	})
}

func (s *Server) handleGitDiff(w http.ResponseWriter, r *http.Request) {
	ls := s.gitSession(w, r.URL.Query().Get("id"))
	if ls == nil {
		return
	}
	path := r.URL.Query().Get("path")
	if !validGitPath(path) {
		writeJSONError(w, http.StatusBadRequest, "invalid path")
		return
	}
	dir := ls.dir()
	out, err := gitOut(dir, "diff", "HEAD", "--", path)
	if err == nil && out == "" {
		// Untracked: diff it against nothing. --no-index exits 1 on a
		// difference, which is the expected case here.
		cmd := exec.Command("git", "-C", dir, "diff", "--no-index", "--", "/dev/null", path)
		cmd.Env = childEnv()
		b, _ := cmd.Output()
		out = string(b)
	}
	if len(out) > maxDiffBytes {
		out = out[:maxDiffBytes] + "\n… (diff truncated)\n"
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	io.WriteString(w, out)
}

func (s *Server) handleGitCommit(w http.ResponseWriter, r *http.Request) {
	if !jsonPost(w, r) {
		return
	}
	var req struct {
		ID      string `json:"id"`
		Message string `json:"message"`
		Push    bool   `json:"push"`
		// AllowDefault confirms a push straight to the default branch; the
		// phone asks first, since one mistaken tap would land on main.
		AllowDefault bool `json:"allow_default"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil || strings.TrimSpace(req.Message) == "" {
		writeJSONError(w, http.StatusBadRequest, "a commit message is required")
		return
	}
	ls := s.gitSession(w, req.ID)
	if ls == nil {
		return
	}
	dir := ls.dir()
	if req.Push && !req.AllowDefault {
		if b := onDefaultBranch(dir); b != "" {
			writeJSONError(w, http.StatusConflict, "this is the default branch ("+b+"): nothing was committed")
			return
		}
	}
	if _, err := gitOut(dir, "add", "-A"); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if _, err := gitOut(dir, "commit", "-m", req.Message); err != nil {
		writeJSONError(w, http.StatusConflict, err.Error())
		return
	}
	sha, _ := gitOut(dir, "rev-parse", "--short", "HEAD")
	res := map[string]any{"ok": true, "commit": sha}
	if req.Push {
		out, err := gitOut(dir, "push", "-u", "origin", "HEAD")
		if err != nil {
			res["push_error"] = err.Error()
		} else {
			res["pushed"] = true
			res["push_output"] = out
		}
	}
	log.Printf("git: commit %s in %s (push=%v)", sha, dir, req.Push)
	writeJSON(w, http.StatusOK, res)
}

// handleGitMessage drafts a commit message for the session's changes with
// `claude -p`, reading the diff on stdin.
func (s *Server) handleGitMessage(w http.ResponseWriter, r *http.Request) {
	if !jsonPost(w, r) {
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&req)
	ls := s.gitSession(w, req.ID)
	if ls == nil {
		return
	}
	dir := ls.dir()
	diff, err := gitOut(dir, "diff", "HEAD", "--stat", "--patch")
	// New files are not in that diff; name them without touching the index.
	if untracked, _ := gitOut(dir, "ls-files", "--others", "--exclude-standard"); untracked != "" {
		diff += "\n\nNew files:\n" + untracked
	}
	if err != nil || strings.TrimSpace(diff) == "" {
		writeJSONError(w, http.StatusConflict, "nothing to commit")
		return
	}
	if len(diff) > 40<<10 {
		diff = diff[:40<<10] + "\n… (truncated)"
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, s.config.ClaudePath, "-p",
		"Write a git commit message for the diff on stdin: a conventional-commit subject line of at most 72 characters, then a blank line and a short body only if it adds something. Output only the message.")
	cmd.Dir = dir
	cmd.Env = childEnv()
	cmd.Stdin = strings.NewReader(diff)
	out, err := cmd.Output()
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "could not draft a message: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"message": strings.Trim(strings.TrimSpace(string(out)), "`")})
}

// handleGitPR opens a pull request for the session's branch with gh,
// pushing it first. Title and body default to gh's --fill (from commits).
func (s *Server) handleGitPR(w http.ResponseWriter, r *http.Request) {
	if !jsonPost(w, r) {
		return
	}
	var req struct {
		ID    string `json:"id"`
		Title string `json:"title"`
		Body  string `json:"body"`
		Draft bool   `json:"draft"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}
	ls := s.gitSession(w, req.ID)
	if ls == nil {
		return
	}
	gh, ok := lookAgent("gh")
	if !ok {
		writeJSONError(w, http.StatusNotImplemented, "GitHub CLI (gh) is not installed on the Mac")
		return
	}
	dir := ls.dir()
	if b := onDefaultBranch(dir); b != "" {
		writeJSONError(w, http.StatusConflict, "a pull request needs its own branch, this is the default branch ("+b+"): start the session with a worktree")
		return
	}
	if _, err := gitOut(dir, "push", "-u", "origin", "HEAD"); err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	args := []string{"pr", "create"}
	if strings.TrimSpace(req.Title) != "" {
		args = append(args, "--title", req.Title, "--body", req.Body)
	} else {
		args = append(args, "--fill")
	}
	if req.Draft {
		args = append(args, "--draft")
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, gh, args...)
	cmd.Dir = dir
	cmd.Env = childEnv()
	out, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && strings.Contains(text, "already exists") {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "url": lastLine(text), "existing": true})
			return
		}
		writeJSONError(w, http.StatusBadGateway, text)
		return
	}
	log.Printf("git: opened PR %s", lastLine(text))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "url": lastLine(text)})
}

// countLines counts lines of a small text file (0 for big or binary ones).
func countLines(path string) int {
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() > 1<<20 {
		return 0
	}
	b, err := os.ReadFile(path)
	if err != nil || bytes.IndexByte(b, 0) >= 0 {
		return 0
	}
	n := bytes.Count(b, []byte("\n"))
	if len(b) > 0 && b[len(b)-1] != '\n' {
		n++
	}
	return n
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

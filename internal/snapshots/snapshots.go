// Package snapshots keeps per-turn snapshots of the working directory, for /undo.
//
// Every folder worked in has one private git repository under ~/.freeflight/snapshots/, shared by all its sessions:
// its work tree is the folder, and before every turn the current files are committed there; /undo compares that
// checkpoint with the files now and restores what the turn changed. A session only keeps the list of its own
// checkpoints (snapshots.json). In a git repository the private one borrows the project's object store
// (objects/info/alternates). Nothing is ever written to the project's own repository, index or branches. Files the
// project's .gitignore excludes are not snapshotted (and so not restored).
package snapshots

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/n1s01/freeflight/internal/fsx"
)

const timeout = 30 * time.Second

// MaxFileBytes: a larger file is left out of snapshots (data, media, archives: rarely what a turn edits). A file
// once left out stays out for the session, so undo never mistakes it for a new file.
const MaxFileBytes = 1024 * 1024

var alwaysLeftOut = []string{"node_modules/", ".venv/", "venv/", "__pycache__/", "*.pyc", ".mypy_cache/",
	".pytest_cache/", ".ruff_cache/", ".tox/", ".DS_Store"}

// The project's own .git/config is read by rev-parse here, and core.fsmonitor there would run a command it names.
var gitBase = []string{"-c", "core.fsmonitor=false", "-c", "core.quotePath=false"}
var identity = []string{"-c", "user.name=freeflight", "-c", "user.email=freeflight@localhost",
	"-c", "commit.gpgsign=false"}

// Error is a snapshot that could not be taken or used.
type Error struct{ Msg string }

func (e *Error) Error() string { return e.Msg }

// Timeout: git took too long (too many files).
type Timeout struct{ Msg string }

func (e *Timeout) Error() string { return e.Msg }

// Conflict: someone changed the same lines a turn changed. Nothing was restored; force overwrites Paths.
type Conflict struct{ Paths []string }

func (c *Conflict) Error() string {
	shown := strings.Join(c.Paths[:min(10, len(c.Paths))], ", ")
	if len(c.Paths) > 10 {
		shown += fmt.Sprintf(" and %d more", len(c.Paths)-10)
	}
	them := "it"
	if len(c.Paths) > 1 {
		them = "them"
	}
	return fmt.Sprintf("%s changed after the agent edited %s, in the same places. Nothing was restored, so those "+
		"changes are kept.", shown, them)
}

// Entry is one checkpoint: the files before a turn (commit) and after it (end).
type Entry struct {
	Commit  string  `json:"commit"`
	Label   string  `json:"label"`
	Time    float64 `json:"time"`
	Owner   string  `json:"owner"`
	End     string  `json:"end,omitempty"`
	EndTime float64 `json:"end_time,omitempty"`
}

// Change is one file a restore touches: A (it goes), D (it comes back), M.
type Change struct{ Status, Path string }

// StoreFor is the folder's snapshot repository, shared by every session that works in it.
func StoreFor(workdir string) string {
	abs := resolve(workdir)
	sum := sha256.Sum256([]byte(abs))
	name := filepath.Base(abs)
	if name == "/" || name == "." {
		name = "root"
	}
	return filepath.Join(fsx.Home(), "snapshots", name+"-"+hex.EncodeToString(sum[:])[:16])
}

func resolve(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// Snapshots are one session's checkpoints of its folder.
type Snapshots struct {
	GitDir, Index, Workdir string
	Disabled               string // why undo is off, or ""
	LeftOut                int    // files left out for being large
	permanent              bool
	timeouts               int
	mu                     sync.Mutex
}

// New opens the snapshots of the session in sessionDir working in workdir.
func New(sessionDir, workdir string) *Snapshots {
	own := filepath.Join(sessionDir, "snapshots.git") // a session from before the shared store keeps its own
	s := &Snapshots{GitDir: StoreFor(workdir), Index: filepath.Join(sessionDir, "snapshots.json"), Workdir: workdir}
	if _, err := os.Stat(filepath.Join(own, "HEAD")); err == nil {
		s.GitDir = own
	}
	home, _ := os.UserHomeDir()
	if w := resolve(workdir); w == resolve(home) || w == "/" {
		s.Disabled = "undo is off when working directly in " + workdir
		s.permanent = true
	}
	return s
}

// locked runs fn with one git at a time in the repository: across goroutines and across processes. Only the
// exported methods take it; what they call runs under it.
func (s *Snapshots) locked(fn func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(s.GitDir, 0o755); err != nil {
		return err
	}
	if l, err := fsx.LockFile(filepath.Join(s.GitDir, "freeflight.lock")); err == nil {
		_ = os.Remove(filepath.Join(s.GitDir, "index.lock")) // a stale one from a process that died
		defer l.Unlock()
	}
	return fn()
}

func cleanEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			env = append(env, kv)
		}
	}
	return env
}

func (s *Snapshots) gitRaw(dir string, stdin []byte, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir, cmd.Env = dir, cleanEnv()
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	if ctx.Err() != nil {
		_ = os.Remove(filepath.Join(s.GitDir, "index.lock"))
		return nil, &Timeout{fmt.Sprintf("snapshot took longer than %ds (too many files?)",
			int(timeout.Seconds()))}
	}
	if errors.Is(err, exec.ErrNotFound) {
		s.permanent = true
		return nil, &Error{"git is not installed"}
	}
	if err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = strings.TrimSpace(out.String())
		}
		if len(msg) > 500 {
			msg = msg[:500]
		}
		return out.Bytes(), &Error{msg}
	}
	return out.Bytes(), nil
}

func (s *Snapshots) git(args ...string) (string, error) {
	full := append(append(append([]string(nil), gitBase...), "--git-dir="+s.GitDir, "--work-tree="+s.Workdir),
		identity...)
	out, err := s.gitRaw(s.Workdir, nil, append(full, args...)...)
	return string(out), err
}

// Entries are the session's checkpoints, oldest first.
func (s *Snapshots) Entries() []Entry {
	raw, err := os.ReadFile(s.Index)
	if err != nil {
		return nil
	}
	var out []Entry
	_ = json.Unmarshal(raw, &out)
	return out
}

func (s *Snapshots) save(entries []Entry) error {
	if entries == nil {
		entries = []Entry{}
	}
	_, err := fsx.WriteJSON(s.Index, entries)
	return err
}

func (s *Snapshots) commit(message string) (string, error) {
	var head string
	err := func() error {
		if _, err := os.Stat(filepath.Join(s.GitDir, "HEAD")); err != nil {
			if _, err := s.git("init", "-q"); err != nil {
				return err
			}
			_ = os.MkdirAll(filepath.Join(s.GitDir, "info"), 0o755)
			appendFile(filepath.Join(s.GitDir, "info", "exclude"), strings.Join(alwaysLeftOut, "\n")+"\n")
			_ = os.WriteFile(filepath.Join(s.GitDir, "workdir"), []byte(resolve(s.Workdir)+"\n"), 0o644)
			s.borrowObjects()
		}
		// A nested repository with no commit yet cannot be a gitlink, and `add -A` fails on it. It is skipped only
		// until it has a commit.
		nested, err := s.leaveOutLarge()
		if err != nil {
			return err
		}
		args := []string{"add", "-A", "--", "."}
		for _, p := range nested {
			if !hasCommit(filepath.Join(s.Workdir, p)) {
				args = append(args, ":(exclude,literal)"+strings.TrimSuffix(p, "/"))
			}
		}
		if _, err := s.git(args...); err != nil {
			return err
		}
		if _, err := s.git("commit", "-q", "--allow-empty", "--no-verify", "-m", message); err != nil {
			return err
		}
		out, err := s.git("rev-parse", "HEAD")
		head = strings.TrimSpace(out)
		return err
	}()
	return head, err
}

func appendFile(path, text string) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(text)
}

// borrowObjects: in a git repository, read the project's objects instead of storing a copy (never written to).
func (s *Snapshots) borrowObjects() {
	out, err := s.gitRaw(s.Workdir, nil, append(append([]string(nil), gitBase...), "rev-parse", "--git-common-dir")...)
	common := strings.TrimSpace(string(out))
	if err != nil || common == "" {
		return
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(s.Workdir, common)
	}
	objects := filepath.Join(resolve(common), "objects")
	if st, err := os.Stat(objects); err == nil && st.IsDir() && objects != resolve(filepath.Join(s.GitDir, "objects")) {
		_ = os.MkdirAll(filepath.Join(s.GitDir, "objects", "info"), 0o755)
		_ = os.WriteFile(filepath.Join(s.GitDir, "objects", "info", "alternates"), []byte(objects+"\n"), 0o644)
	}
}

func hasCommit(dir string) bool {
	cmd := exec.Command("git", append(append([]string(nil), gitBase...), "rev-parse", "--verify", "-q", "HEAD")...)
	cmd.Dir, cmd.Env = dir, cleanEnv()
	return cmd.Run() == nil
}

// leaveOutLarge excludes for good the new files larger than MaxFileBytes; returns the nested repositories not in
// the snapshots yet ("name/").
func (s *Snapshots) leaveOutLarge() ([]string, error) {
	out, err := s.git("ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	var big, nested []string
	for _, p := range strings.Split(out, "\x00") {
		if p == "" {
			continue
		}
		if strings.HasSuffix(p, "/") {
			nested = append(nested, p)
			continue
		}
		if st, err := os.Stat(filepath.Join(s.Workdir, p)); err == nil && st.Size() > MaxFileBytes {
			big = append(big, p)
		}
	}
	if len(big) > 0 {
		var b strings.Builder
		for _, p := range big {
			b.WriteString("/" + literal(p) + "\n")
		}
		appendFile(filepath.Join(s.GitDir, "info", "exclude"), b.String())
	}
	s.LeftOut += len(big)
	return nested, nil
}

// CheckpointAsync runs Checkpoint in a goroutine of its own, so a turn's first model call does not wait for it;
// then gets the commit. The returned channel is closed once both are done: no command runs before it.
func (s *Snapshots) CheckpointAsync(label string, then func(commit string)) chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		commit := s.Checkpoint(label)
		if then != nil {
			then(commit)
		}
	}()
	return done
}

// Checkpoint records the files as they are before a turn. Returns the commit, or "" when undo is unavailable.
func (s *Snapshots) Checkpoint(label string) string {
	if s.permanent {
		return ""
	}
	label = clip(label, 200)
	var commit string
	err := s.locked(func() (err error) {
		commit, err = s.commit("before: " + label)
		return err
	})
	if err != nil {
		var t *Timeout
		if errors.As(err, &t) {
			s.timeouts++
			if s.timeouts >= 2 {
				s.permanent = true
				s.Disabled = "undo is off for this session: " + err.Error()
			} else {
				s.Disabled = "undo is off until the next checkpoint succeeds: " + err.Error()
			}
			return ""
		}
		s.timeouts = 0
		reason := "until the next checkpoint succeeds"
		if s.permanent {
			reason = "for this session"
		}
		s.Disabled = fmt.Sprintf("undo is off %s: %v", reason, err)
		return ""
	}
	s.timeouts = 0
	s.Disabled = ""
	_ = s.locked(func() error {
		return s.save(append(s.Entries(), Entry{Commit: commit, Label: label, Time: nowF(),
			Owner: filepath.Base(filepath.Dir(s.Index))}))
	})
	return commit
}

func nowF() float64 { return float64(time.Now().UnixNano()) / 1e9 }

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

// Finish records the end of a turn, so undo cannot claim later edits as that turn's work.
func (s *Snapshots) Finish(commit, end string) {
	_ = s.locked(func() error { return s.finish(commit, end) })
}

func (s *Snapshots) finish(commit, end string) error {
	entries := s.Entries()
	for i := range entries {
		if entries[i].Commit == commit {
			entries[i].End, entries[i].EndTime = end, nowF()
		}
	}
	return s.save(entries)
}

// TurnEnd takes the files as they are after a turn and records them as its end.
func (s *Snapshots) TurnEnd(commit string) {
	if commit == "" || s.permanent {
		return
	}
	_ = s.locked(func() error {
		end, err := s.commit("after turn")
		if err != nil {
			return err
		}
		return s.finish(commit, end)
	})
}

func pairs(out string) [][2]string {
	var parts []string
	for _, p := range strings.Split(out, "\x00") {
		if p != "" {
			parts = append(parts, p)
		}
	}
	var res [][2]string
	for i := 0; i+1 < len(parts); i += 2 {
		res = append(res, [2]string{parts[i], parts[i+1]})
	}
	return res
}

// ChangesSince lists every file that differs between commit and the files now.
func (s *Snapshots) ChangesSince(commit string) (changes []Change, err error) {
	err = s.locked(func() (err error) {
		changes, err = s.changesSince(commit)
		return err
	})
	return changes, err
}

func (s *Snapshots) changesSince(commit string) ([]Change, error) {
	now, err := s.commit("now")
	if err != nil {
		return nil, err
	}
	out, err := s.git("diff", "--name-status", "--no-renames", "-z", commit, now)
	if err != nil {
		return nil, err
	}
	var res []Change
	for _, p := range pairs(out) {
		res = append(res, Change{p[0], p[1]})
	}
	return res, nil
}

// FileDiff is one file of a diff.
type FileDiff struct {
	Path, Status   string
	Binary         bool
	Added, Deleted int
}

// Diff is what changed between two snapshots.
type Diff struct {
	Commit, To string
	Files      []FileDiff
	Patch      string
	Cut        bool
}

// Diff says what changed between commit and to (the files now when ""): each file with its status and line
// counts, and the unified diff (cut at maxChars).
func (s *Snapshots) Diff(commit, to string, maxChars int) (*Diff, error) {
	d := &Diff{Commit: commit}
	err := s.locked(func() error {
		if to == "" {
			var err error
			if to, err = s.commit("now"); err != nil {
				return err
			}
		}
		d.To = to
		out, err := s.git("diff", "--name-status", "--no-renames", "-z", commit, to)
		if err != nil {
			return err
		}
		status := map[string]string{}
		for _, p := range pairs(out) {
			status[p[1]] = p[0]
		}
		out, err = s.git("diff", "--numstat", "--no-renames", "-z", commit, to)
		if err != nil {
			return err
		}
		for _, row := range strings.Split(out, "\x00") {
			f := strings.SplitN(row, "\t", 3)
			if len(f) < 3 || f[2] == "" {
				continue
			}
			fd := FileDiff{Path: f[2], Status: status[f[2]], Binary: f[0] == "-"}
			if fd.Status == "" {
				fd.Status = "M"
			}
			fmt.Sscan(f[0], &fd.Added)
			fmt.Sscan(f[1], &fd.Deleted)
			d.Files = append(d.Files, fd)
		}
		if maxChars > 0 {
			patch, err := s.git("diff", "--no-renames", "--no-color", "--no-ext-diff", "--unified=3", commit, to)
			if err != nil {
				return err
			}
			if len(patch) > maxChars {
				d.Cut, patch = true, patch[:maxChars]
			}
			d.Patch = patch
		}
		return nil
	})
	return d, err
}

// version of a file in a commit: mode and object, or nil when the file is not there; data when merged.
type version struct {
	mode, oid string
	data      []byte
	merged    bool
}

func (v *version) equal(o *version) bool {
	if v == nil || o == nil {
		return v == nil && o == nil
	}
	if v.merged || o.merged {
		return v.merged && o.merged && bytes.Equal(v.data, o.data)
	}
	return v.mode == o.mode && v.oid == o.oid
}

type step struct {
	path, how string
	result    *version
	source    string
}

func (s *Snapshots) tree(commit string, paths []string) (map[string]*version, error) {
	found := map[string]*version{}
	wanted := map[string]bool{}
	for _, p := range paths {
		wanted[p] = true
	}
	for i := 0; i < len(paths); i += 200 {
		args := append([]string{"ls-tree", "-r", "-z", "--full-tree", commit, "--"}, paths[i:min(i+200, len(paths))]...)
		out, err := s.git(args...)
		if err != nil {
			return nil, err
		}
		for _, row := range strings.Split(out, "\x00") {
			meta, path, ok := strings.Cut(row, "\t")
			if !ok || !wanted[path] {
				continue
			}
			f := strings.Fields(meta)
			if len(f) == 3 {
				found[path] = &version{mode: f[0], oid: f[2]}
			}
		}
	}
	return found, nil
}

func (s *Snapshots) text(v *version) []byte {
	if v == nil {
		return nil
	}
	data := v.data
	if !v.merged {
		if v.mode != "100644" && v.mode != "100755" {
			return nil
		}
		out, err := s.gitRaw(s.Workdir, nil, "--git-dir="+s.GitDir, "cat-file", "blob", v.oid)
		if err != nil {
			return nil
		}
		data = out
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return nil
	}
	if data == nil {
		data = []byte{}
	}
	return data
}

// merge applies the change from base to theirs onto ours, or nil when they overlap.
func (s *Snapshots) merge(ours, base, theirs *version) *version {
	texts := [][]byte{s.text(ours), s.text(base), s.text(theirs)}
	for _, t := range texts {
		if t == nil {
			return nil
		}
	}
	tmp, err := os.MkdirTemp("", "freeflight-merge-")
	if err != nil {
		return nil
	}
	defer os.RemoveAll(tmp)
	var names []string
	for i, n := range []string{"current", "turn-end", "turn-start"} {
		p := filepath.Join(tmp, n)
		_ = os.WriteFile(p, texts[i], 0o644)
		names = append(names, p)
	}
	out, err := s.gitRaw(tmp, nil, append(append(append([]string(nil), gitBase...), "merge-file", "-p"), names...)...)
	if err != nil {
		return nil
	}
	return &version{data: out, merged: true}
}

// plan works out what going back before entries (oldest first) does to each file they changed. The turns' own
// edits are taken back newest first, as `git revert` would, so what changed between and after them stays. ok is
// false for older checkpoints without an end boundary.
func (s *Snapshots) plan(entries []Entry) (string, []step, bool, error) {
	if len(entries) == 0 {
		return "", nil, false, nil
	}
	for _, e := range entries {
		if e.End == "" {
			return "", nil, false, nil
		}
	}
	first, last := entries[0], entries[len(entries)-1]
	// Checkpoints can overlap across processes. A whole-folder snapshot cannot establish authorship then.
	mine := map[string]bool{}
	for _, e := range entries {
		mine[e.Commit] = true
	}
	others, _ := filepath.Glob(filepath.Join(filepath.Dir(filepath.Dir(s.Index)), "*", "snapshots.json"))
	for _, idx := range others {
		if idx == s.Index {
			continue
		}
		cfg := fsx.ReadObject(filepath.Join(filepath.Dir(idx), "config.json"))
		if w, _ := cfg["workdir"].(string); w == "" || resolve(w) != resolve(s.Workdir) {
			continue
		}
		raw, err := os.ReadFile(idx)
		if err != nil {
			continue
		}
		var list []Entry
		_ = json.Unmarshal(raw, &list)
		owner := filepath.Base(filepath.Dir(idx))
		for _, o := range list {
			if o.Owner != owner || mine[o.Commit] {
				continue
			}
			end := o.EndTime
			if end == 0 {
				end = 1e18
			}
			if o.Time < last.EndTime && end > first.Time {
				return "", nil, false, &Error{"Another session overlapped this turn in the same folder. Authorship " +
					"is ambiguous; review the diff and restore individual changes in Git, or use separate " +
					"worktrees for parallel work."}
			}
		}
	}
	now, err := s.commit("before safe restore")
	if err != nil {
		return "", nil, false, err
	}
	owned := map[string]bool{}
	for _, e := range entries {
		out, err := s.git("diff", "--name-status", "--no-renames", "-z", e.Commit, e.End)
		if err != nil {
			return "", nil, false, err
		}
		for _, p := range pairs(out) {
			owned[p[1]] = true
		}
	}
	var paths []string
	for p := range owned {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	trees := map[string]map[string]*version{}
	for _, c := range append([]string{now}, commitsOf(entries)...) {
		if trees[c] == nil {
			if trees[c], err = s.tree(c, paths); err != nil {
				return "", nil, false, err
			}
		}
	}
	var steps []step
	for _, path := range paths {
		result := trees[now][path]
		how, source := "restore", now
		for i := len(entries) - 1; i >= 0; i-- {
			e := entries[i]
			before, after := trees[e.Commit][path], trees[e.End][path]
			if before.equal(after) {
				continue
			}
			if result.equal(after) {
				result, source = before, e.Commit
				continue
			}
			merged := s.merge(result, after, before)
			if merged == nil {
				how, source = "conflict", first.Commit
				result = trees[source][path]
				break
			}
			result, how = merged, "kept"
		}
		current := trees[now][path]
		unchanged := result.equal(current) || (result != nil && result.merged && bytes.Equal(result.data, s.text(current)))
		if !unchanged {
			steps = append(steps, step{path, how, result, source})
		}
	}
	return now, steps, true, nil
}

func commitsOf(entries []Entry) []string {
	var out []string
	for _, e := range entries {
		out = append(out, e.Commit, e.End)
	}
	return out
}

func status(now, result *version) string {
	if now == nil {
		return "D"
	}
	if result == nil {
		return "A"
	}
	return "M"
}

func (s *Snapshots) apply(now string, steps []step, force bool) ([]Change, error) {
	var conflicts []string
	for _, st := range steps {
		if st.how == "conflict" {
			conflicts = append(conflicts, st.path)
		}
	}
	if len(conflicts) > 0 && !force {
		return nil, &Conflict{conflicts}
	}
	var paths []string
	for _, st := range steps {
		paths = append(paths, st.path)
	}
	current, err := s.tree(now, paths)
	if err != nil {
		return nil, err
	}
	var changes []Change
	for _, st := range steps {
		changes = append(changes, Change{status(current[st.path], st.result), st.path})
	}
	if err := s.checkRestore(changes); err != nil {
		return nil, err
	}
	bySource := map[string][]string{}
	for _, st := range steps {
		target := filepath.Join(s.Workdir, st.path)
		switch {
		case st.result == nil:
			s.remove(st.path)
		case st.result.merged:
			s.clearDir(st.path)
			_ = os.MkdirAll(filepath.Dir(target), 0o755)
			if err := os.WriteFile(target, st.result.data, 0o644); err != nil {
				return nil, err
			}
		default:
			s.clearDir(st.path)
			bySource[st.source] = append(bySource[st.source], st.path)
		}
	}
	for source, list := range bySource {
		for i := 0; i < len(list); i += 200 {
			if _, err := s.git(append([]string{"checkout", source, "--"}, list[i:min(i+200, len(list))]...)...); err != nil {
				return nil, err
			}
		}
	}
	return changes, nil
}

// Undo takes back the last turn's edits and drops its checkpoint. Returns the checkpoint and the changes; nil when
// there is none.
func (s *Snapshots) Undo(force bool) (*Entry, []Change, error) {
	entries := s.Entries()
	if len(entries) == 0 {
		return nil, nil, nil
	}
	last := entries[len(entries)-1]
	var changes []Change
	err := s.locked(func() error {
		now, steps, ok, err := s.plan([]Entry{last})
		if err != nil {
			return err
		}
		if ok {
			changes, err = s.apply(now, steps, force)
		} else {
			changes, err = s.restore(last.Commit)
		}
		if err != nil {
			return err
		}
		return s.save(entries[:len(entries)-1])
	})
	if err != nil {
		return nil, nil, err
	}
	return &last, changes, nil
}

// RestoreTo rewinds: takes back the edits of the turns from commit on; that checkpoint and the later ones are
// dropped.
func (s *Snapshots) RestoreTo(commit string, force bool) ([]Change, error) {
	var changes []Change
	err := s.locked(func() error {
		entries := s.Entries()
		at := len(entries)
		for i, e := range entries {
			if e.Commit == commit {
				at = i
				break
			}
		}
		now, steps, ok, err := s.plan(entries[at:])
		if err != nil {
			return err
		}
		if ok {
			changes, err = s.apply(now, steps, force)
		} else {
			changes, err = s.restore(commit)
		}
		if err != nil {
			return err
		}
		return s.save(entries[:at])
	})
	return changes, err
}

// checkRestore refuses to touch a nested git repository: the checkpoint has its commit ID, not its files.
func (s *Snapshots) checkRestore(changes []Change) error {
	root := filepath.Clean(s.Workdir)
	check := func(dir string) error {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			rel, _ := filepath.Rel(root, dir)
			return &Error{fmt.Sprintf("Cannot restore files: nested Git repository at %s. The checkpoint does not "+
				"contain its files or history. No files were changed; checkpoints were kept. Restore other files "+
				"individually or use Git for this repository.", filepath.ToSlash(rel))}
		}
		return nil
	}
	checked := map[string]bool{}
	for _, c := range changes {
		target := filepath.Join(root, c.Path)
		for p := filepath.Dir(target); p != root && !checked[p] && len(p) > len(root); p = filepath.Dir(p) {
			if err := check(p); err != nil {
				return err
			}
			checked[p] = true
		}
		if st, err := os.Lstat(target); err == nil && st.IsDir() {
			err := filepath.Walk(target, func(path string, info os.FileInfo, err error) error {
				if err != nil {
					return err
				}
				if info.IsDir() {
					return check(path)
				}
				return nil
			})
			if err != nil {
				var se *Error
				if errors.As(err, &se) {
					return err
				}
				return &Error{fmt.Sprintf("Cannot check restore paths: %v. No files were changed; checkpoints were "+
					"kept.", err)}
			}
		}
	}
	return nil
}

func (s *Snapshots) remove(path string) {
	target := filepath.Join(s.Workdir, path)
	_ = os.RemoveAll(target)
	for p := filepath.Dir(target); p != filepath.Clean(s.Workdir) && len(p) > len(s.Workdir); p = filepath.Dir(p) {
		if entries, err := os.ReadDir(p); err != nil || len(entries) > 0 || os.Remove(p) != nil {
			break
		}
	}
}

func (s *Snapshots) clearDir(path string) {
	target := filepath.Join(s.Workdir, path)
	if st, err := os.Lstat(target); err == nil && st.IsDir() {
		_ = os.RemoveAll(target)
	}
}

func (s *Snapshots) restore(commit string) ([]Change, error) {
	changes, err := s.changesSince(commit)
	if err != nil {
		return nil, err
	}
	if err := s.checkRestore(changes); err != nil {
		return nil, err
	}
	var checkout []string
	for _, c := range changes {
		if c.Status == "A" {
			s.remove(c.Path)
		} else {
			s.clearDir(c.Path)
			checkout = append(checkout, c.Path)
		}
	}
	for i := 0; i < len(checkout); i += 200 {
		batch := checkout[i:min(i+200, len(checkout))]
		if _, err := s.git(append([]string{"checkout", commit, "--"}, batch...)...); err != nil {
			return nil, err
		}
	}
	return changes, nil
}

// literal is a path as a gitignore pattern that matches only itself.
func literal(path string) string {
	var b strings.Builder
	for _, ch := range path {
		if strings.ContainsRune(`*?[]\!#`, ch) {
			b.WriteByte('\\')
		}
		b.WriteRune(ch)
	}
	out := b.String()
	if strings.HasSuffix(out, " ") {
		out = out[:len(out)-1] + `\ `
	}
	return out
}

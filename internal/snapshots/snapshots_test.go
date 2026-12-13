package snapshots

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func setup(t *testing.T) (*Snapshots, string) {
	t.Helper()
	t.Setenv("FREEFLIGHT_HOME", t.TempDir())
	work, sess := t.TempDir(), t.TempDir()
	return New(sess, work), work
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		return "<missing>"
	}
	return string(raw)
}

func TestUndoTakesBackOnlyTheTurnsEdits(t *testing.T) {
	s, work := setup(t)
	a, b := filepath.Join(work, "a.txt"), filepath.Join(work, "b.txt")
	write(t, a, "one\ntwo\nthree\nfour\nfive\nsix\nseven\n")
	commit := s.Checkpoint("edit a")
	if commit == "" {
		t.Fatalf("no checkpoint: %s", s.Disabled)
	}
	write(t, a, "ONE\ntwo\nthree\nfour\nfive\nsix\nseven\n")
	write(t, b, "made by the turn\n")
	s.TurnEnd(commit)
	// The person edits another part of a.txt after the turn: undo keeps it.
	write(t, a, "ONE\ntwo\nthree\nfour\nfive\nsix\nSEVEN\n")
	entry, changes, err := s.Undo(false)
	if err != nil || entry == nil {
		t.Fatalf("undo: %v", err)
	}
	if got := read(t, a); got != "one\ntwo\nthree\nfour\nfive\nsix\nSEVEN\n" {
		t.Fatalf("a.txt = %q", got)
	}
	if got := read(t, b); got != "<missing>" {
		t.Fatalf("b.txt should be gone, is %q", got)
	}
	if len(changes) != 2 || len(s.Entries()) != 0 {
		t.Fatalf("changes %v, entries %v", changes, s.Entries())
	}
}

func TestUndoRefusesOverlappingEdits(t *testing.T) {
	s, work := setup(t)
	a := filepath.Join(work, "a.txt")
	write(t, a, "line\n")
	commit := s.Checkpoint("edit")
	write(t, a, "turn\n")
	s.TurnEnd(commit)
	write(t, a, "person\n")
	_, _, err := s.Undo(false)
	var c *Conflict
	if !errors.As(err, &c) || len(c.Paths) != 1 || read(t, a) != "person\n" {
		t.Fatalf("want a conflict and no change, got %v / %q", err, read(t, a))
	}
	if _, _, err := s.Undo(true); err != nil || read(t, a) != "line\n" {
		t.Fatalf("forced undo: %v / %q", err, read(t, a))
	}
}

func TestDiffCountsLines(t *testing.T) {
	s, work := setup(t)
	write(t, filepath.Join(work, "a.txt"), "x\n")
	commit := s.Checkpoint("diff")
	write(t, filepath.Join(work, "a.txt"), "x\ny\nz\n")
	d, err := s.Diff(commit, "", 10000)
	if err != nil || len(d.Files) != 1 || d.Files[0].Added != 2 || d.Files[0].Status != "M" {
		t.Fatalf("diff %+v, %v", d, err)
	}
}

func TestLargeFilesAreLeftOut(t *testing.T) {
	s, work := setup(t)
	write(t, filepath.Join(work, "big.bin"), string(make([]byte, MaxFileBytes+1)))
	if s.Checkpoint("big") == "" || s.LeftOut != 1 {
		t.Fatalf("left out %d, %s", s.LeftOut, s.Disabled)
	}
}

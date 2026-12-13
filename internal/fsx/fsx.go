// Package fsx holds the file helpers every part of Freeflight shares: the home directory, JSON written the way the
// Python version wrote it (readable, non-ASCII kept, atomic), and advisory locks.
package fsx

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

var (
	privateMu    sync.Mutex
	privateHomes = map[string]bool{}
)

// Home is $FREEFLIGHT_HOME (default ~/.freeflight), kept private to its owner (0700) like ~/.ssh: everything under it
// is written with the default umask, so the directory itself is what keeps other local accounts out.
func Home() string {
	path := os.Getenv("FREEFLIGHT_HOME")
	if path == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			h = "."
		}
		path = filepath.Join(h, ".freeflight")
	}
	privateMu.Lock()
	defer privateMu.Unlock()
	if !privateHomes[path] {
		privateHomes[path] = true
		if err := os.MkdirAll(path, 0o700); err == nil {
			if st, err := os.Stat(path); err == nil && st.Mode().Perm()&0o077 != 0 {
				if sys, ok := st.Sys().(*syscall.Stat_t); ok && int(sys.Uid) == os.Getuid() {
					_ = os.Chmod(path, 0o700)
				}
			}
		}
	}
	return path
}

// Marshal encodes v like Python's json.dumps(v, indent=indent, ensure_ascii=False): no HTML escaping. indent < 0 is
// compact.
func Marshal(v any, indent int) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if indent >= 0 {
		enc.SetIndent("", spaces(indent))
	}
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	out := buf.Bytes()
	return bytes.TrimRight(out, "\n"), nil
}

// MustJSON is Marshal for values that always encode (maps of plain data), compact.
func MustJSON(v any) string {
	b, err := Marshal(v, -1)
	if err != nil {
		return fmt.Sprintf("%q", fmt.Sprint(v))
	}
	return string(b)
}

func spaces(n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = ' '
	}
	return string(b)
}

// WriteJSON writes data with indent 1 and a final newline through a temporary file; returns the bytes written.
func WriteJSON(path string, data any) ([]byte, error) {
	raw, err := Marshal(data, 1)
	if err != nil {
		return nil, err
	}
	raw = append(raw, '\n')
	return raw, WriteAtomic(path, raw, 0o644)
}

// WriteAtomic writes through a temporary file beside path, so an interrupted write leaves the old contents.
func WriteAtomic(path string, raw []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(raw); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// WritePrivate is WriteAtomic with mode 0600, synced, for credentials.
func WritePrivate(path string, raw []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := filepath.Join(filepath.Dir(path), fmt.Sprintf(".%s.%d.tmp", filepath.Base(path), os.Getpid()))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(raw); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	_ = f.Sync()
	f.Close()
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

// ReadJSON decodes path into a generic value; ok is false when the file does not exist.
func ReadJSON(path string) (any, bool, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, true, err
	}
	return v, true, nil
}

// ReadObject reads a JSON object file; a missing or invalid file is an empty map.
func ReadObject(path string) map[string]any {
	v, _, err := ReadJSON(path)
	if err != nil {
		return map[string]any{}
	}
	m, _ := v.(map[string]any)
	if m == nil {
		return map[string]any{}
	}
	return m
}

// SHA is the hex sha256 of data.
func SHA(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// ErrLocked is returned by TryLock when another process holds the lock.
var ErrLocked = errors.New("locked by another process")

// Lock is an advisory flock on a file.
type Lock struct{ f *os.File }

func open(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	return os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
}

// LockFile takes an exclusive lock, waiting for it.
func LockFile(path string) (*Lock, error) {
	f, err := open(path)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return &Lock{f}, nil
}

// TryLock takes an exclusive lock without waiting; ErrLocked when it is held.
func TryLock(path string) (*Lock, error) {
	f, err := open(path)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, err
	}
	return &Lock{f}, nil
}

// Unlock releases the lock.
func (l *Lock) Unlock() {
	if l == nil || l.f == nil {
		return
	}
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	l.f.Close()
	l.f = nil
}

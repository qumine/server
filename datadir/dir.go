package datadir

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
)

// Dir is the data volume. Writes the file API could race with run inside
// Update, which serializes them with the file API's own.
type Dir struct {
	Path   string
	root   *os.Root
	mu     sync.Mutex
	frozen atomic.Bool
	edits  atomic.Int64
}

func Open(path string) (*Dir, error) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	return &Dir{Path: path, root: root}, nil
}

func (d *Dir) Close() error { return d.root.Close() }

// Root is the volume as an os.Root: paths and links cannot leave it.
func (d *Dir) Root() *os.Root { return d.root }

// Update runs fn under the volume's write lock.
func (d *Dir) Update(fn func() error) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return fn()
}

// QuestionState is the state file with what Forge asked before it opened the
// world, and nobody answered yet. It belongs to this volume as it is now, so
// backups leave it out and Edited removes it.
const QuestionState = "forge-question.json"

// Edited drops an open question about the world, before someone changes the
// server's files. It is called within Update.
func (d *Dir) Edited() error {
	d.edits.Add(1)
	return d.DropQuestion()
}

// Edits is how often Edited was called.
func (d *Dir) Edits() int64 { return d.edits.Load() }

// DropQuestion removes the open question for good, also if the node fails
// right after. It is called within Update.
func (d *Dir) DropQuestion() error {
	err := d.root.Remove(filepath.Join(StateDir, QuestionState))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return d.SyncDir(StateDir)
}

// WriteFile writes name, relative to the volume, like WriteFileAtomic, but
// through the root: a symbolic link out of the volume fails the write.
func (d *Dir) WriteFile(name string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(name)
	f, tmp, err := d.CreateTemp(dir, "."+filepath.Base(name)+".tmp-")
	if err != nil {
		return err
	}
	defer func() { _ = d.root.Remove(tmp) }()
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(perm)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := d.root.Rename(tmp, name); err != nil {
		return err
	}
	return d.SyncDir(dir)
}

// SyncDir is the package's SyncDir for name, relative to the volume.
func (d *Dir) SyncDir(name string) error {
	f, err := d.root.Open(name)
	if err != nil {
		return err
	}
	return syncClose(f)
}

// CreateTemp creates dir, relative to the volume, as needed and a new file
// in it named prefix and a random suffix, and returns the file and its name.
func (d *Dir) CreateTemp(dir, prefix string) (*os.File, string, error) {
	if err := d.root.MkdirAll(dir, 0o755); err != nil {
		return nil, "", err
	}
	name := filepath.Join(dir, prefix+rand.Text())
	f, err := d.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	return f, name, err
}

// OpenRegular follows links only within root. Open nonblocking before
// checking the descriptor so a named pipe cannot hold up a volume read.
func OpenRegular(root *os.Root, name string) (*os.File, int64, error) {
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, 0, err
	}
	fi, err := f.Stat()
	if err == nil && !fi.Mode().IsRegular() {
		err = fmt.Errorf("%s is not a regular file", name)
	}
	if err != nil {
		f.Close()
		return nil, 0, err
	}
	return f, fi.Size(), nil
}

// ReadRegular caps a volume read even when the game appends to the file.
// A zero limit uses the size at open for variable-sized state journals.
func ReadRegular(root *os.Root, name string, limit int64) ([]byte, error) {
	f, size, err := OpenRegular(root, name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if limit == 0 {
		limit = size
	}
	if size > limit {
		return nil, fmt.Errorf("%s exceeds %d bytes: %w", name, limit, ErrReadLimit)
	}
	var b bytes.Buffer
	b.Grow(int(min(size, 1<<20)) + bytes.MinRead)
	if _, err := b.ReadFrom(io.LimitReader(f, size+1)); err != nil {
		return nil, err
	}
	if int64(b.Len()) != size {
		return nil, fmt.Errorf("%s: %w", name, ErrChanged)
	}
	return b.Bytes(), nil
}

// LoadState reads the JSON state file name from the state directory. A
// missing file leaves v untouched.
func (d *Dir) LoadState(name string, v any) error {
	data, err := ReadRegular(d.root, filepath.Join(StateDir, name), 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("parsing %s/%s: %w", StateDir, name, err)
	}
	return nil
}

func (d *Dir) SaveState(name string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return d.WriteFile(filepath.Join(StateDir, name), append(data, '\n'), 0o644)
}

var (
	// Callers must leave oversized or changing files in place for a retry.
	ErrReadLimit = errors.New("read limit exceeded")
	ErrChanged   = errors.New("file changed size while reading")
	// ErrAgentOwned refuses a write to the agent's state directory.
	ErrAgentOwned = errors.New(StateDir + " belongs to the agent")
	// ErrFrozen refuses a write that the next clear of the volume would
	// drop.
	ErrFrozen = errors.New("the data directory is being prepared or holds an unfinished restore")
)

// Freeze refuses the file API's writes until Thaw, while preparation may
// still clear the volume or install files.
func (d *Dir) Freeze() { d.frozen.Store(true) }

// Thaw permits ordinary writes again. An unfinished restore still blocks them.
func (d *Dir) Thaw() { d.frozen.Store(false) }

// Admit returns why the file API may not write name, a clean path relative
// to the volume, or nil. A killed restore's partial data is also frozen:
// the next start clears it, and the writes with it.
func (d *Dir) Admit(name string) error {
	if d.frozen.Load() {
		return ErrFrozen
	}
	return d.AdmitConfig(name)
}

// AdmitConfig permits the runtime to prepare managed configuration while
// customer writes are frozen. Both must respect ownership and restore state.
func (d *Dir) AdmitConfig(name string) error {
	if d.agentOwned(name) {
		return ErrAgentOwned
	}
	if Exists(filepath.Join(d.Path, Restoring)) {
		return ErrFrozen
	}
	return nil
}

// agentOwned reports whether name is the agent's state directory or under
// it, also through symbolic links and whether or not it exists. The parent
// is resolved as os.Root does, a missing part as MkdirAll would create it;
// the last element itself is replaced or removed, never followed.
func (d *Dir) agentOwned(name string) bool {
	if dir, ok := resolveDir(d.root, path.Dir(name)); ok {
		name = path.Join(dir, path.Base(name))
	}
	return name == StateDir || strings.HasPrefix(name, StateDir+"/")
}

// resolveDir returns the path without symbolic links that os.Root reaches
// for name, splicing in each link's target and letting ".." drop the
// directory reached so far. ok is false where os.Root would refuse.
func resolveDir(root *os.Root, name string) (dir string, ok bool) {
	var reached []string
	parts := strings.Split(name, "/")
	links := 0
	for len(parts) > 0 {
		part := parts[0]
		parts = parts[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			if len(reached) == 0 {
				return "", false
			}
			reached = reached[:len(reached)-1]
			continue
		}
		next := path.Join(path.Join(reached...), part)
		if fi, err := root.Lstat(next); err != nil || fi.Mode()&fs.ModeSymlink == 0 {
			reached = append(reached, part)
			continue
		}
		links++
		target, err := root.Readlink(next)
		if err != nil || links > 40 || path.IsAbs(target) {
			return "", false
		}
		parts = append(strings.Split(target, "/"), parts...)
	}
	return path.Join(reached...), true
}

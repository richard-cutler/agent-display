package paths

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// File helpers: private directories, opens that refuse a symbolic link
// at the last path element (the user's own config file is the one
// exception, ReadConfigFile), bounded reads, atomic writes and flocks.

// MkdirPrivate creates dir with mode 0700 if it doesn't exist (parents
// included, also 0700), then checks it with CheckPrivateDir. An existing
// directory with a wider mode is refused, not changed.
func MkdirPrivate(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return CheckPrivateDir(dir)
}

// CheckPrivateDir checks, without following a link at dir itself, that
// dir is a directory owned by the calling user with no permission bits
// for group or others.
func CheckPrivateDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.IsDir() || !ok || int(st.Uid) != os.Getuid() || fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%s: %w (mode %v)", dir, ErrNotPrivate, fi.Mode())
	}
	return nil
}

// OpenNoFollow opens path with flag|O_NOFOLLOW|O_CLOEXEC. A symlink at the
// last component fails with ELOOP.
func OpenNoFollow(path string, flag int, perm os.FileMode) (*os.File, error) {
	return os.OpenFile(path, flag|unix.O_NOFOLLOW|unix.O_CLOEXEC, perm)
}

// CreatePrivate creates or truncates path with mode 0600, not following a
// link.
func CreatePrivate(path string) (*os.File, error) {
	return OpenNoFollow(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
}

// AppendPrivate opens path for appending, creating it with mode 0600, not
// following a link. Logs use it.
func AppendPrivate(path string) (*os.File, error) {
	return OpenNoFollow(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
}

// ErrTooLarge is returned by ReadFileNoFollow for a file over its limit.
var ErrTooLarge = errors.New("file too large")

// ReadFileNoFollow reads a regular file of at most max bytes without
// following a link. For the tool's own state files.
//
// Invariant: it never blocks on what is at path. The open uses
// O_NONBLOCK, so a FIFO (which would otherwise wait for a writer) or a
// device opens at once, and anything but a regular file is refused
// before the first read.
func ReadFileNoFollow(path string, max int64) ([]byte, error) {
	return readRegular(path, unix.O_NOFOLLOW, max)
}

// ReadConfigFile is ReadFileNoFollow for user and system configuration
// that the tool only reads (mime lists, desktop files): it follows
// symlinks, since home-manager, stow, Flatpak and NixOS install these as
// links, and checks the target instead. Same never-block invariant.
func ReadConfigFile(path string, max int64) ([]byte, error) {
	return readRegular(path, 0, max)
}

func readRegular(path string, extra int, max int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC|extra, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: not a regular file", path)
	}
	if fi.Size() > max {
		return nil, fmt.Errorf("%s: %w (over %d bytes)", path, ErrTooLarge, max)
	}
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("%s: %w (over %d bytes)", path, ErrTooLarge, max)
	}
	return b, nil
}

// WriteFileAtomic writes data to a temporary file in path's directory
// with mode perm, syncs it and renames it over path, so readers see the
// old or the new contents and never a partial file.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir, base := filepath.Split(path)
	f, err := os.CreateTemp(dir, "."+base+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(tmp)
		}
	}()
	if err := f.Chmod(perm); err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	ok = true
	return nil
}

// Lock is a held flock on a lock file.
type Lock struct{ f *os.File }

// ErrLocked is returned by TryLock when another process holds the lock.
var ErrLocked = errors.New("locked by another process")

// LockFile takes an exclusive flock on path, creating it 0600, and waits
// until it gets it. The lock is released by Unlock or when the process
// exits.
func LockFile(path string) (*Lock, error) { return lock(path, 0) }

// TryLock is LockFile without waiting: it returns ErrLocked when the lock
// is held elsewhere.
func TryLock(path string) (*Lock, error) { return lock(path, unix.LOCK_NB) }

func lock(path string, flags int) (*Lock, error) {
	f, err := OpenNoFollow(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX|flags)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, fmt.Errorf("%s: %w", path, ErrLocked)
		}
		return nil, fmt.Errorf("locking %s: %w", path, err)
	}
	return &Lock{f: f}, nil
}

// Unlock releases the lock. It is safe to call on a nil Lock and more
// than once.
func (l *Lock) Unlock() error {
	if l == nil || l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	return err
}

// CreateExclPrivate creates path for appending with mode 0600, failing
// with an error that wraps fs.ErrExist if anything is already there (a
// link included).
func CreateExclPrivate(path string) (*os.File, error) {
	return OpenNoFollow(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|os.O_APPEND, 0o600)
}

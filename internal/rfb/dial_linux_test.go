package rfb

import (
	"context"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/testutil"
)

// rawSocket binds a Unix socket at path without listening on it.
func rawSocket(t *testing.T, path string) int {
	t.Helper()
	fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Close(fd) })
	if err := syscall.Bind(fd, &syscall.SockaddrUnix{Name: path}); err != nil {
		t.Fatal(err)
	}
	return fd
}

// A socket that refuses connections at first (bound, not listening yet)
// is retried until it listens.
func TestDialSocketRetriesRefused(t *testing.T) {
	path := filepath.Join(testutil.ShortTempDir(t), "vnc.sock")
	fd := rawSocket(t, path)
	go func() {
		time.Sleep(150 * time.Millisecond)
		syscall.Listen(fd, 5)
	}()
	c, err := DialSocket(context.Background(), path)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	c.Close()
}

// A full backlog (EAGAIN) is retried until the server accepts.
func TestDialSocketRetriesBusy(t *testing.T) {
	path := filepath.Join(testutil.ShortTempDir(t), "vnc.sock")
	fd := rawSocket(t, path)
	if err := syscall.Listen(fd, 0); err != nil {
		t.Fatal(err)
	}
	// Fill the backlog.
	var queued []int
	for range 4 {
		c, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_NONBLOCK|syscall.SOCK_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { syscall.Close(c) })
		if err := syscall.Connect(c, &syscall.SockaddrUnix{Name: path}); err != nil {
			if err != syscall.EAGAIN {
				t.Fatalf("connect: %v", err)
			}
			break
		}
		queued = append(queued, c)
	}
	if len(queued) == 4 {
		t.Skip("the backlog never filled")
	}
	go func() {
		time.Sleep(150 * time.Millisecond)
		for range len(queued) + 1 {
			if nfd, _, err := syscall.Accept(fd); err == nil {
				defer syscall.Close(nfd)
			}
		}
		time.Sleep(time.Second)
	}()
	c, err := DialSocket(context.Background(), path)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	c.Close()
}

// Retrying stops when ctx ends.
func TestDialSocketRetryStopsWithContext(t *testing.T) {
	path := filepath.Join(testutil.ShortTempDir(t), "vnc.sock")
	rawSocket(t, path)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := DialSocket(ctx, path); err == nil {
		t.Fatal("dial to a socket nobody listens on worked")
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("took %v", d)
	}
}

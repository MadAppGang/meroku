package filelock

import (
	"bufio"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

const holderEnv = "FILELOCK_TEST_HOLD"

// TestMain lets the test binary run as another process that holds a lock until
// it is killed.
func TestMain(m *testing.M) {
	if path := os.Getenv(holderEnv); path != "" {
		if _, err := Acquire(path, 0); err != nil {
			os.Stdout.WriteString(err.Error() + "\n")
			os.Exit(1)
		}
		os.Stdout.WriteString("held\n")
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func startHolder(t *testing.T, path string) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), holderEnv+"="+path)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	if line, err := bufio.NewReader(out).ReadString('\n'); line != "held\n" {
		t.Fatalf("the other process said %q, %v", line, err)
	}
	return cmd
}

func expectHeld(t *testing.T, path string, want bool) {
	t.Helper()
	if held, err := Held(path); err != nil || held != want {
		t.Fatalf("Held = %v, %v; want %v", held, err, want)
	}
}

func TestLockOfAnotherProcessEndsWithIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "locks", "dev.lock")
	cmd := startHolder(t, path)
	expectHeld(t, path, true)
	if _, err := Acquire(path, 0); !errors.Is(err, ErrLocked) {
		t.Fatalf("err = %v, want ErrLocked", err)
	}

	type result struct {
		lock *Lock
		err  error
	}
	got := make(chan result, 1)
	go func() {
		l, err := Acquire(path, 30*time.Second)
		got <- result{l, err}
	}()
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	r := <-got
	if r.err != nil {
		t.Fatalf("after the holder was killed: %v", r.err)
	}
	expectHeld(t, path, true)
	if err := r.lock.Release(); err != nil {
		t.Fatal(err)
	}
	expectHeld(t, path, false)
}

func TestSecondAcquireInOneProcessWaits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")
	first, err := Acquire(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Acquire(path, 50*time.Millisecond); !errors.Is(err, ErrLocked) {
		t.Fatalf("err = %v, want ErrLocked", err)
	}
	if err := first.Release(); err != nil {
		t.Fatal(err)
	}
	second, err := Acquire(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	second.Release()
}

func TestContentAndMissingFilesAreLeftAlone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")
	expectHeld(t, path, false)
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Held created the file: %v", err)
	}
	if err := os.WriteFile(path, []byte("owner"), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := Acquire(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	if data, err := os.ReadFile(path); err != nil || string(data) != "owner" {
		t.Errorf("content %q, %v", data, err)
	}
}

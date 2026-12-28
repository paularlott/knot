//go:build unix

package harness

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const lockHelperEnv = "KNOT_RUNLOCK_HELPER"

// TestRunLockHelper is not a test but the other run of those below: it takes
// the lock, starts a child that outlives it, says so, and stays until killed.
func TestRunLockHelper(t *testing.T) {
	path := os.Getenv(lockHelperEnv)
	if path == "" {
		t.Skip("run by the tests of the lock")
	}
	f, err := lockRun(path, false, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	child := exec.Command("sleep", "60")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	fmt.Printf("holding %d\n", child.Process.Pid)
	time.Sleep(time.Minute)
}

// otherRun starts a process holding the lock at path, giving it and the
// process ID of its child.
func otherRun(t *testing.T, path string) (*exec.Cmd, int) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestRunLockHelper$")
	cmd.Env = append(os.Environ(), lockHelperEnv+"="+path)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	var said []string
	for lines := bufio.NewScanner(out); lines.Scan(); {
		var child int
		if n, _ := fmt.Sscanf(lines.Text(), "holding %d", &child); n == 1 {
			t.Cleanup(func() { syscall.Kill(child, syscall.SIGKILL) })
			return cmd, child
		}
		said = append(said, lines.Text())
	}
	t.Fatalf("the other run took no lock: %s", strings.Join(said, "\n"))
	return nil, 0
}

func TestRunLockRefuses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	other, child := otherRun(t, path)
	root, err := findRepoRoot()
	if err != nil {
		t.Fatal(err)
	}

	_, err = lockRun(path, false, io.Discard)
	if want := fmt.Sprintf("process %d in %s", other.Process.Pid, root); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("a second run: %v, want a refusal naming %q", err, want)
	}

	// Killed, it frees the lock, though its child runs on.
	other.Process.Kill()
	other.Wait()
	if err := syscall.Kill(child, 0); err != nil {
		t.Fatalf("the child is gone, so this shows nothing: %v", err)
	}
	f, err := lockRun(path, false, io.Discard)
	if err != nil {
		t.Fatalf("after the other run was killed: %v", err)
	}
	defer f.Close()
	if holder, _ := os.ReadFile(path); string(holder) != fmt.Sprintf("process %d in %s\n", os.Getpid(), root) {
		t.Errorf("the lock names %q", holder)
	}
}

func TestRunLockWaits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	other, _ := otherRun(t, path)

	says, out := io.Pipe()
	defer says.Close()
	got := make(chan error, 1)
	go func() {
		f, err := lockRun(path, true, out)
		if err == nil {
			f.Close()
		}
		out.CloseWithError(io.EOF)
		got <- err
	}()
	line, _ := bufio.NewReader(says).ReadString('\n')
	if want := fmt.Sprintf("process %d in ", other.Process.Pid); !strings.Contains(line, want) {
		t.Errorf("waiting says %q, want it to name %q", line, want)
	}
	select {
	case err := <-got:
		t.Fatalf("did not wait: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	other.Process.Kill()
	other.Wait()
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("still waiting after the other run ended")
	}
}

//go:build darwin || linux

package node

import (
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
)

func TestFailedStateWritePreservesPreviousSelection(t *testing.T) {
	const childEnv = "TAILTAB_TEST_STATE_WRITE_DIR"
	if dir := os.Getenv(childEnv); dir != "" {
		// Fault injection is confined to this disposable subprocess.
		var previous syscall.Rlimit
		if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &previous); err != nil {
			t.Fatal(err)
		}
		signal.Ignore(syscall.SIGXFSZ)
		limit := previous
		limit.Cur = 0
		if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
			t.Fatal(err)
		}
		err := writeStateFile(dir, exitNodeFileFor("pA"), "new-exit")
		if restoreErr := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &previous); restoreErr != nil {
			t.Fatal(restoreErr)
		}
		if err == nil {
			t.Fatal("injected write failure was not reported")
		}
		return
	}
	dir := t.TempDir()
	if err := writeStateFile(dir, exitNodeFileFor("pA"), "saved-exit"); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestFailedStateWritePreservesPreviousSelection$")
	cmd.Env = append(os.Environ(), childEnv+"="+dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("subprocess: %v\n%s", err, out)
	}
	if got := readStateFile(dir, exitNodeFileFor("pA")); got != "saved-exit" {
		t.Fatalf("previous selection lost: %q", got)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != exitNodeFileFor("pA") {
		t.Fatalf("staging files leaked: %v", entries)
	}
	info, err := os.Stat(filepath.Join(dir, exitNodeFileFor("pA")))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("state file permissions: %v %v", info, err)
	}
}

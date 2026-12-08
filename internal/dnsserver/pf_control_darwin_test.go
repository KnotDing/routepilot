//go:build darwin

package dnsserver

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestPFOwnershipLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pf.lock")
	owner, err := lockPF(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = owner.Close() })
	if other, err := lockPF(path); err == nil {
		other.Close()
		t.Fatal("acquired the lock while the owner was active")
	} else if err.Error() != "PF owner is still active" {
		t.Fatal(err)
	}
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	other, err := lockPF(path)
	if err != nil {
		t.Fatalf("could not acquire the released lock: %v", err)
	}
	defer other.Close()
}

func TestReadStoppedPFLease(t *testing.T) {
	dir := t.TempDir()
	lock, err := lockPF(filepath.Join(dir, "pf.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	path := filepath.Join(dir, "pf-lease.json")
	pid := os.Getpid()
	legacy := fmt.Sprintf(`{"token":"123","digest":"saved-digest","pid":%d}`, pid)
	if err := os.WriteFile(path, []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readStoppedPFLease(path); err == nil || err.Error() != "previous PF owner is still active" {
		t.Fatalf("legacy active owner: got %v", err)
	}

	// This PID exists, but the process started after the old lease was written.
	old := time.Now().Add(-24 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	lease, err := readStoppedPFLease(path)
	if err != nil || lease == nil || lease.PID != pid || lease.Token != "123" || lease.Digest != "saved-digest" {
		t.Fatalf("legacy reused PID: got %+v, %v", lease, err)
	}

	process := exec.Command("/usr/bin/true")
	if err := process.Run(); err != nil {
		t.Fatal(err)
	}
	exited := fmt.Sprintf(`{"token":"123","digest":"saved-digest","pid":%d}`, process.Process.Pid)
	if err := os.WriteFile(path, []byte(exited), 0600); err != nil {
		t.Fatal(err)
	}
	lease, err = readStoppedPFLease(path)
	if err != nil || lease == nil || lease.PID != process.Process.Pid {
		t.Fatalf("legacy exited owner: got %+v, %v", lease, err)
	}

	// Acquiring the lock is sufficient for leases written by the current code.
	current := fmt.Sprintf(`{"token":"123","digest":"saved-digest","pid":%d,"owner_lock":true}`, pid)
	if err := os.WriteFile(path, []byte(current), 0600); err != nil {
		t.Fatal(err)
	}
	lease, err = readStoppedPFLease(path)
	if err != nil || lease == nil || !lease.OwnerLock {
		t.Fatalf("released lock with a live PID: got %+v, %v", lease, err)
	}
}

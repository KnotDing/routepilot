package dnsserver

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReplacePFChecksOwnershipAndPersistsNewDigest(t *testing.T) {
	dir := t.TempDir()
	lock, err := os.Create(filepath.Join(dir, "lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	lease := &PFLease{Token: "1", PID: os.Getpid(), OwnerLock: true, Digest: "old", path: filepath.Join(dir, "lease.json"), lock: lock}
	commands := []string{}
	current := "old"
	command := func(_ context.Context, args ...string) ([]byte, error) {
		commands = append(commands, strings.Join(args[:len(args)-1], " "))
		data, err := os.ReadFile(args[len(args)-1])
		if err != nil || string(data) != "new rules" {
			t.Fatalf("rules: %q, %v", data, err)
		}
		if args[0] != "-n" {
			current = "new"
		}
		return nil, nil
	}
	digest := func(context.Context) (string, error) { return current, nil }
	if err := lease.replacePF(context.Background(), "new rules", command, digest); err != nil {
		t.Fatal(err)
	}
	if len(commands) != 2 || lease.Digest != "new" {
		t.Fatalf("commands=%v digest=%s", commands, lease.Digest)
	}
	data, err := os.ReadFile(lease.path)
	if err != nil {
		t.Fatal(err)
	}
	var persisted PFLease
	if err := json.Unmarshal(data, &persisted); err != nil || persisted.Digest != "new" {
		t.Fatalf("lease=%+v err=%v", persisted, err)
	}
	current = "other owner"
	commands = nil
	if err := lease.replacePF(context.Background(), "new rules", command, digest); err == nil || len(commands) != 0 {
		t.Fatalf("changed owner: %v %v", err, commands)
	}
}

func TestReplacePFDoesNotAcceptFailedUpdate(t *testing.T) {
	dir := t.TempDir()
	lock, err := os.Create(filepath.Join(dir, "lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	lease := &PFLease{Digest: "old", path: filepath.Join(dir, "missing", "lease.json"), lock: lock}
	if err := lease.replacePF(context.Background(), "rules", nil, func(context.Context) (string, error) { return "old", nil }); err == nil || lease.Digest != "old" {
		t.Fatal("failed preparation changed the lease", err)
	}
	lease.path = filepath.Join(dir, "lease.json")
	err = lease.replacePF(context.Background(), "rules", func(context.Context, ...string) ([]byte, error) { return nil, errors.New("invalid rules") }, func(context.Context) (string, error) { return "old", nil })
	if err == nil || lease.Digest != "old" {
		t.Fatal("failed validation changed the lease", err)
	}
	// Loading can succeed even when persisting the new digest fails. Retain
	// the old digest so the next ownership check detects the changed anchor.
	lease.path = dir
	current := "old"
	err = lease.replacePF(context.Background(), "rules", func(_ context.Context, args ...string) ([]byte, error) {
		if args[0] != "-n" {
			current = "new"
		}
		return nil, nil
	}, func(context.Context) (string, error) { return current, nil })
	if err == nil || lease.Digest != "old" || current != "new" {
		t.Fatal("failed persistence hid changed anchor", err, lease.Digest, current)
	}
}

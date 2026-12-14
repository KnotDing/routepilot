package dnsserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type PFLease struct {
	Token     string `json:"token"`
	Digest    string `json:"digest"`
	PID       int    `json:"pid"`
	OwnerLock bool   `json:"owner_lock,omitempty"`
	path      string
	lock      *os.File
}

// The PF anchor is system-wide, even when Controllers use different state directories.
const pfLockPath = "/var/run/com.routepilot.pf.lock"

func lockPF(path string) (*os.File, error) {
	// Keep the file in place so every contender opens the same inode.
	lock, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, errors.New("could not open PF ownership lock")
	}
	info, err := lock.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		_ = lock.Close()
		return nil, errors.New("invalid private PF ownership lock")
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = lock.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errors.New("PF owner is still active")
		}
		return nil, errors.New("could not acquire PF ownership lock")
	}
	return lock, nil
}

// Read with the ownership lock held. Older Controllers did not use the lock,
// so their leases still require checking the PID against the lease write time.
func readStoppedPFLease(path string) (*PFLease, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.New("invalid private PF lease file")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("invalid private PF lease file")
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return nil, err
	}
	lease := PFLease{path: path}
	if json.Unmarshal(data, &lease) != nil || lease.PID < 1 || lease.Digest == "" {
		return nil, errors.New("invalid persisted PF owner")
	}
	if _, err := strconv.ParseUint(lease.Token, 10, 64); err != nil {
		return nil, errors.New("invalid PF reference token")
	}
	if !lease.OwnerLock {
		active, err := legacyPFOwnerActive(lease.PID, info.ModTime())
		if err != nil {
			return nil, err
		}
		if active {
			return nil, errors.New("previous PF owner is still active")
		}
	}
	return &lease, nil
}

func pfCommand(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "/sbin/pfctl", args...)
	out, e := cmd.CombinedOutput()
	if e != nil {
		return nil, errors.New("PF operation failed; inspect the private service log and anchor configuration")
	}
	return out, nil
}
func pfDigest(ctx context.Context) (string, error) {
	rules, e := pfCommand(ctx, "-a", "com.apple/surge-controller", "-sr")
	if e != nil {
		return "", e
	}
	nat, e := pfCommand(ctx, "-a", "com.apple/surge-controller", "-sn")
	if e != nil {
		return "", e
	}
	sum := sha256.Sum256(append(rules, nat...))
	return hex.EncodeToString(sum[:]), nil
}

// ReconcilePF restores the managed anchor only when PF has removed all of its
// rules. If another owner has changed the anchor, it refuses to overwrite it.
func (l *PFLease) ReconcilePF(ctx context.Context, rules string) (bool, error) {
	if l == nil || l.lock == nil || l.Digest == "" {
		return false, errors.New("invalid PF lease")
	}
	digest, err := pfDigest(ctx)
	if err != nil {
		return false, err
	}
	if digest == l.Digest {
		return false, nil
	}
	filter, err := pfCommand(ctx, "-a", "com.apple/surge-controller", "-sr")
	if err != nil {
		return false, err
	}
	nat, err := pfCommand(ctx, "-a", "com.apple/surge-controller", "-sn")
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(string(filter))+strings.TrimSpace(string(nat)) != "" {
		return false, errors.New("PF anchor ownership changed; refusing to replace it")
	}
	file, err := os.CreateTemp(filepath.Dir(l.path), "pf-anchor-*.conf")
	if err != nil {
		return false, err
	}
	name := file.Name()
	defer os.Remove(name)
	if _, err = file.WriteString(rules); err != nil {
		file.Close()
		return false, err
	}
	if err = file.Close(); err != nil {
		return false, err
	}
	if _, err = pfCommand(ctx, "-n", "-a", "com.apple/surge-controller", "-f", name); err != nil {
		return false, err
	}
	if _, err = pfCommand(ctx, "-a", "com.apple/surge-controller", "-f", name); err != nil {
		return false, err
	}
	l.Digest, err = pfDigest(ctx)
	if err != nil {
		return false, err
	}
	b, err := json.Marshal(l)
	if err != nil {
		return false, err
	}
	if err = os.WriteFile(l.path, b, 0600); err != nil {
		return false, err
	}
	return true, nil
}

// ReplacePF updates only an anchor still owned by this lease. The caller must
// serialize this with reconciliation and close.
func (l *PFLease) ReplacePF(ctx context.Context, rules string) error {
	return l.replacePF(ctx, rules, pfCommand, pfDigest)
}

func (l *PFLease) replacePF(ctx context.Context, rules string, command func(context.Context, ...string) ([]byte, error), digestPF func(context.Context) (string, error)) error {
	if l == nil || l.lock == nil || l.Digest == "" {
		return errors.New("invalid PF lease")
	}
	digest, err := digestPF(ctx)
	if err != nil {
		return err
	}
	if digest != l.Digest {
		return errors.New("PF anchor ownership changed; refusing to replace it")
	}
	file, err := os.CreateTemp(filepath.Dir(l.path), "pf-anchor-*.conf")
	if err != nil {
		return err
	}
	name := file.Name()
	defer os.Remove(name)
	if _, err = file.WriteString(rules); err != nil {
		_ = file.Close()
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	if _, err = command(ctx, "-n", "-a", "com.apple/surge-controller", "-f", name); err != nil {
		return err
	}
	if _, err = command(ctx, "-a", "com.apple/surge-controller", "-f", name); err != nil {
		return err
	}
	digest, err = digestPF(ctx)
	if err != nil {
		return err
	}
	updated := *l
	updated.Digest = digest
	b, err := json.Marshal(&updated)
	if err != nil {
		return err
	}
	if err := os.WriteFile(l.path, b, 0600); err != nil {
		return err
	}
	l.Digest = digest
	return nil
}

func LoadPF(ctx context.Context, c PFConfig, dir string) (*PFLease, error) {
	rules, e := c.Rules()
	if e != nil {
		return nil, e
	}
	if os.Geteuid() != 0 {
		return nil, errors.New("transparent PF management requires the configured administrator service")
	}
	lock, e := lockPF(pfLockPath)
	if e != nil {
		return nil, e
	}
	keepLock := false
	defer func() {
		if !keepLock {
			_ = lock.Close()
		}
	}()
	leasePath := filepath.Join(dir, "pf-lease.json")
	previous, e := readStoppedPFLease(leasePath)
	if e != nil {
		return nil, e
	}
	root, e := pfCommand(ctx, "-sr")
	if e != nil || !strings.Contains(string(root), `anchor "com.apple/*"`) {
		return nil, errors.New("root filter anchor does not reach com.apple/*")
	}
	nat, e := pfCommand(ctx, "-sn")
	if e != nil || !strings.Contains(string(nat), `rdr-anchor "com.apple/*"`) {
		return nil, errors.New("root rdr anchor does not reach com.apple/*")
	}
	filter, e := pfCommand(ctx, "-a", "com.apple/surge-controller", "-sr")
	if e != nil {
		return nil, e
	}
	translations, e := pfCommand(ctx, "-a", "com.apple/surge-controller", "-sn")
	if e != nil {
		return nil, e
	}
	if strings.Contains(string(filter), "block ") || strings.Contains(string(filter), "pass ") || strings.Contains(string(translations), "rdr on") {
		digest, e := pfDigest(ctx)
		if e != nil || previous == nil || digest != previous.Digest {
			return nil, errors.New("PF anchor has an unrecognized owner; refusing to replace it")
		}
	}
	file, e := os.CreateTemp(dir, "pf-anchor-*.conf")
	if e != nil {
		return nil, e
	}
	name := file.Name()
	defer os.Remove(name)
	if _, e = file.WriteString(rules); e != nil {
		file.Close()
		return nil, e
	}
	if e = file.Close(); e != nil {
		return nil, e
	}
	if _, e = pfCommand(ctx, "-n", "-a", "com.apple/surge-controller", "-f", name); e != nil {
		return nil, e
	}
	ref, e := pfCommand(ctx, "-E")
	if e != nil {
		return nil, e
	}
	token := ""
	for _, line := range strings.Split(string(ref), "\n") {
		if _, v, ok := strings.Cut(line, "Token : "); ok {
			token = strings.TrimSpace(v)
		}
	}
	if _, e := strconv.ParseUint(token, 10, 64); e != nil {
		return nil, errors.New("PF enable reference token missing")
	}
	l := &PFLease{Token: token, PID: os.Getpid(), OwnerLock: true, path: leasePath}
	if _, e = pfCommand(ctx, "-a", "com.apple/surge-controller", "-f", name); e != nil {
		_, _ = pfCommand(ctx, "-X", token)
		return nil, e
	}
	l.Digest, e = pfDigest(ctx)
	if e != nil {
		_ = l.release()
		return nil, e
	}
	b, _ := json.Marshal(l)
	if e = os.WriteFile(leasePath, b, 0600); e != nil {
		_ = l.release()
		return nil, e
	}
	if previous != nil {
		_, _ = pfCommand(ctx, "-X", previous.Token)
	}
	l.lock = lock
	keepLock = true
	return l, nil
}

func (l *PFLease) Close() error {
	if l.lock == nil {
		return nil
	}
	defer func() {
		_ = l.lock.Close()
		l.lock = nil
	}()
	return l.release()
}

func (l *PFLease) release() error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if l.Digest != "" {
		digest, err := pfDigest(ctx)
		if err != nil || digest != l.Digest {
			return errors.New("PF anchor ownership changed; refusing to flush it")
		}
	}
	_, e := pfCommand(ctx, "-a", "com.apple/surge-controller", "-F", "rules")
	_, ne := pfCommand(ctx, "-a", "com.apple/surge-controller", "-F", "nat")
	_, xe := pfCommand(ctx, "-X", l.Token)
	if e == nil && ne == nil && xe == nil {
		_ = os.Remove(l.path)
		return nil
	}
	return errors.New("could not release own PF anchor/reference")
}

// CleanupPF releases a persisted lease after launchd has stopped the owner.
// It cannot remove an active owner's anchor or an anchor with changed rules.
func CleanupPF(dir string) error {
	if os.Geteuid() != 0 {
		return errors.New("PF cleanup requires administrator privileges")
	}
	lock, err := lockPF(pfLockPath)
	if err != nil {
		return err
	}
	defer lock.Close()
	lease, err := readStoppedPFLease(filepath.Join(dir, "pf-lease.json"))
	if err != nil || lease == nil {
		return err
	}
	return lease.release()
}

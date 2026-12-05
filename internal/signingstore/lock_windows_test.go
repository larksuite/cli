// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

//go:build windows

package signingstore

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"testing"

	"github.com/larksuite/cli/errs"
)

func TestWindowsLocksSucceedOnExistingFilesInReadOnlyDir(t *testing.T) {
	u, err := user.Current()
	if err != nil || u.Uid == "" {
		t.Skipf("cannot resolve Windows user SID: %v", err)
	}
	sidArg := "*" + u.Uid

	root := t.TempDir()
	storeLockPath := filepath.Join(root, "key_store.lock")
	if err := WithStoreLock(context.Background(), storeLockPath, func() error { return nil }); err != nil {
		t.Fatalf("initial WithStoreLock: %v", err)
	}
	unlockDir := filepath.Join(root, "unlock")
	unlockLock, err := AcquireUnlockLock(context.Background(), unlockDir)
	if err != nil {
		t.Fatalf("initial AcquireUnlockLock: %v", err)
	}
	if err := unlockLock.Unlock(); err != nil {
		t.Fatalf("initial unlock: %v", err)
	}

	// Deny only write/delete rights (NOT icacls shorthand W, which also denies SYNCHRONIZE/read).
	if out, err := exec.Command("icacls", root, "/deny", sidArg+":(OI)(CI)(WD,AD,WEA,WA,DC,DE)").CombinedOutput(); err != nil {
		t.Skipf("icacls deny unavailable in this environment: %v (%s)", err, string(out))
	}
	t.Cleanup(func() {
		_ = exec.Command("icacls", root, "/remove:d", sidArg).Run()
	})

	if err := os.WriteFile(filepath.Join(root, "probe.tmp"), []byte("x"), 0600); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("expected write denial in read-only directory, got %v", err)
	}

	called := false
	if err := WithStoreLock(context.Background(), storeLockPath, func() error {
		called = true
		return nil
	}); err != nil || !called {
		t.Fatalf("WithStoreLock on read-only existing lock failed: err=%v called=%v", err, called)
	}

	roUnlock, err := AcquireUnlockLock(context.Background(), unlockDir)
	if err != nil {
		t.Fatalf("AcquireUnlockLock on read-only existing lock failed: %v", err)
	}
	if err := roUnlock.Unlock(); err != nil {
		t.Fatalf("roUnlock.Unlock: %v", err)
	}

	missingLockPath := filepath.Join(root, "missing.lock")
	missingErr := WithStoreLock(context.Background(), missingLockPath, func() error { return nil })
	problem, ok := errs.ProblemOf(missingErr)
	var pathErr *os.PathError
	if !ok || problem.Category != errs.CategoryInternal || problem.Subtype != errs.SubtypeFileIO || !errors.As(missingErr, &pathErr) {
		t.Fatalf("missing lock in read-only dir = %v, want internal/file_io with *os.PathError", missingErr)
	}
}

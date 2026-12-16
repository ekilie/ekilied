package jobengine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestDeployLockConflictNamesHolderAndAge(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	lock := newDeployLock(func() time.Time { return now })

	if err := lock.TryAcquire("demo", 123); err != nil {
		t.Fatalf("first TryAcquire: %v", err)
	}
	now = now.Add(45 * time.Second)

	err := lock.TryAcquire("demo", 456)
	if err == nil {
		t.Fatal("second TryAcquire succeeded, want conflict")
	}
	var conflict *DeployLockConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("error = %T (%v), want *DeployLockConflictError", err, err)
	}
	if conflict.SiteName != "demo" || conflict.Holder.JobID != 123 {
		t.Fatalf("conflict = %+v, want site demo holder job 123", conflict)
	}
	if conflict.Holder.Age != 45*time.Second {
		t.Fatalf("holder age = %s, want 45s", conflict.Holder.Age)
	}
	if want := "deploy already in progress for site: demo (job 123, 45s)"; err.Error() != want {
		t.Fatalf("error = %q, want %q", err.Error(), want)
	}
}

func TestDeployLockNonOwnerReleaseDoesNotUnlock(t *testing.T) {
	lock := NewDeployLock()
	if err := lock.TryAcquire("demo", 11); err != nil {
		t.Fatalf("acquire job 11: %v", err)
	}

	if lock.Release("demo", 12) {
		t.Fatal("non-owner release returned true")
	}
	err := lock.TryAcquire("demo", 12)
	if err == nil {
		t.Fatal("lock was unlocked by non-owner release")
	}
	var conflict *DeployLockConflictError
	if !errors.As(err, &conflict) || conflict.Holder.JobID != 11 {
		t.Fatalf("conflict after non-owner release = %v, want holder job 11", err)
	}

	if !lock.Release("demo", 11) {
		t.Fatal("owner release returned false")
	}
	if err := lock.TryAcquire("demo", 12); err != nil {
		t.Fatalf("acquire job 12 after owner release: %v", err)
	}
	if !lock.Release("demo", 12) {
		t.Fatal("new owner release returned false")
	}
}

func TestDeployLockRejectsZeroJobID(t *testing.T) {
	lock := NewDeployLock()
	err := lock.TryAcquire("demo", 0)
	if err == nil || !strings.Contains(err.Error(), "non-zero job id") {
		t.Fatalf("TryAcquire with job 0 = %v, want non-zero job id error", err)
	}
	if err := lock.TryAcquire("demo", 7); err != nil {
		t.Fatalf("valid acquire after rejected zero id: %v", err)
	}
}

func TestDeployLockReleaseNotHeld(t *testing.T) {
	lock := NewDeployLock()
	if lock.Release("missing", 1) {
		t.Fatal("Release on unheld site returned true")
	}
}

func TestDeployAndSyncReportLockHolder(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	lock := newDeployLock(func() time.Time { return now })
	if err := lock.TryAcquire("demo", 123); err != nil {
		t.Fatalf("acquire: %v", err)
	}
	now = now.Add(45 * time.Second)

	cases := []struct {
		name string
		run  func() error
	}{
		{
			name: "deploy",
			run: func() error {
				return runDeployScript(lock, 456, context.Background(), "demo", map[string]any{}, nil, func(string, ...any) {})
			},
		},
		{
			name: "sync",
			run: func() error {
				return syncSite(lock, 456, context.Background(), "demo", map[string]any{}, nil, func(string, ...any) {})
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.run()
			if err == nil {
				t.Fatal("run succeeded despite held lock")
			}
			if want := "deploy already in progress for site: demo (job 123, 45s)"; !strings.Contains(err.Error(), want) {
				t.Fatalf("error = %q, want substring %q", err, want)
			}
			if lock.Release("demo", 456) {
				t.Fatal("failed caller released another job's lock")
			}
		})
	}
}

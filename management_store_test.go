package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestManagementStoreSnapshotOpLogCrashRecoveryAndCompaction(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store := newFileManagementStore(dir)
	store.compactThreshold = 3

	state := emptyManagementState("scope-1")
	if err := store.SaveSnapshot(ctx, state); err != nil {
		t.Fatalf("SaveSnapshot: %v", err)
	}

	res1, _ := json.Marshal(map[string]any{"number": 42})
	if err := store.AppendOp(ctx, ManagementLogEntry{Seq: 1, Kind: "op-pending", OpID: "batch/item-1"}); err != nil {
		t.Fatalf("AppendOp 1: %v", err)
	}
	if err := store.AppendOp(ctx, ManagementLogEntry{Seq: 2, Kind: "op-done", OpID: "batch/item-1", Payload: res1}); err != nil {
		t.Fatalf("AppendOp 2: %v", err)
	}

	// Simulate a crash mid-append leaving a truncated trailing JSON line in oplog.jsonl.
	oplogPath := filepath.Join(dir, oplogFileName)
	f, err := os.OpenFile(oplogPath, os.O_APPEND|os.O_WRONLY, privateFileMode)
	if err != nil {
		t.Fatalf("open oplog: %v", err)
	}
	if _, err := f.WriteString(`{"seq":3,"kind":"op-pending","op_id":"corrupt-partial`); err != nil {
		t.Fatalf("write partial tail: %v", err)
	}
	f.Close()

	loaded, err := store.Load(ctx, "scope-1")
	if err != nil {
		t.Fatalf("Load after crash: %v", err)
	}
	op := loaded.Ops["batch/item-1"]
	if op == nil || op.State != "done" {
		t.Fatalf("expected committed op-done to replay cleanly, got %+v", op)
	}

	// Compact should fold state into snapshot.json and clear oplog.jsonl.
	if err := store.Compact(ctx, loaded); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if count := store.opLogCount(); count != 0 {
		t.Fatalf("expected empty oplog after compaction, got %d lines", count)
	}
	reloaded, err := store.Load(ctx, "scope-1")
	if err != nil {
		t.Fatalf("Load after compact: %v", err)
	}
	if reloaded.Ops["batch/item-1"] == nil || reloaded.Ops["batch/item-1"].State != "done" {
		t.Fatalf("compacted snapshot lost op state: %+v", reloaded.Ops)
	}
}

func TestManagementStoreLeaseFencingAndMultiHostRejection(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	store := newFileManagementStore(dir)
	store.now = func() time.Time { return now }

	// Explicit config rejection of multi-host dual-writes.
	cfg := ManagementConfig{
		Mode:            "service",
		Host:            "github.com",
		Repo:            "owner/repo",
		WritersDisabled: true,
		MultiHost:       true,
	}
	if err := cfg.validate(JiraConfig{Mode: "service"}); !errors.Is(err, ErrMultiHostDualWrite) {
		t.Fatalf("expected ErrMultiHostDualWrite from config validate, got %v", err)
	}

	// Host A acquires lease token 1.
	l1, err := store.AcquireLease(ctx, "reconcile", "host-a", time.Minute)
	if err != nil {
		t.Fatalf("AcquireLease host-a: %v", err)
	}
	if l1.FencingToken != 1 {
		t.Fatalf("expected fencing token 1, got %d", l1.FencingToken)
	}
	if err := store.ValidateFencing(ctx, l1.FencingToken); err != nil {
		t.Fatalf("ValidateFencing token 1: %v", err)
	}

	// Host B attempting to acquire or verify single-writer while host-a is active must be rejected.
	if err := store.VerifySingleWriter(ctx, "host-b"); !errors.Is(err, ErrMultiHostDualWrite) {
		t.Fatalf("expected ErrMultiHostDualWrite from VerifySingleWriter, got %v", err)
	}
	if _, err := store.AcquireLease(ctx, "reconcile", "host-b", time.Minute); !errors.Is(err, ErrMultiHostDualWrite) {
		t.Fatalf("expected ErrMultiHostDualWrite from AcquireLease host-b, got %v", err)
	}

	// Renew lease extends expiration.
	now = now.Add(30 * time.Second)
	l1Renewed, err := store.RenewLease(ctx, l1, time.Minute)
	if err != nil {
		t.Fatalf("RenewLease: %v", err)
	}
	if !l1Renewed.ExpiresAt.Equal(now.Add(time.Minute)) {
		t.Fatalf("expected renewed expiry %v, got %v", now.Add(time.Minute), l1Renewed.ExpiresAt)
	}

	// Advance past expiry; old token must fail with ErrLeaseExpired, and a new lease gets token 2.
	now = now.Add(2 * time.Minute)
	if err := store.ValidateFencing(ctx, l1.FencingToken); !errors.Is(err, ErrLeaseExpired) {
		t.Fatalf("expected ErrLeaseExpired, got %v", err)
	}
	l2, err := store.AcquireLease(ctx, "reconcile-2", "host-a", time.Minute)
	if err != nil {
		t.Fatalf("AcquireLease l2: %v", err)
	}
	if l2.FencingToken <= l1.FencingToken {
		t.Fatalf("expected monotonic fencing token > %d, got %d", l1.FencingToken, l2.FencingToken)
	}
	// Old token 1 is now superseded -> ErrStaleFencingToken.
	if err := store.ValidateFencing(ctx, l1.FencingToken); !errors.Is(err, ErrStaleFencingToken) {
		t.Fatalf("expected ErrStaleFencingToken for superseded token, got %v", err)
	}
}

type fencingTestAPI struct {
	onCall func()
}

func (a *fencingTestAPI) call(ctx context.Context, system, method, path string, input, output any) error {
	if a.onCall != nil {
		a.onCall()
	}
	return nil
}

func TestReconcileDoesNotHoldGlobalLockAcrossNetworkCallsAndAbortsOnStaleFence(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store := newFileManagementStore(dir)
	m := &manager{
		dir:     dir,
		hostID:  "host-a",
		scope:   "https://github.com/owner/repo|https://x.atlassian.net|PROJ",
		store:   store,
		profile: Profile{Management: ManagementConfig{Repo: "owner/repo", Host: "github.com", Workflows: []string{"ci.yml"}}},
	}

	// Seed an initial state.
	if err := m.locked(ctx, func() error {
		return m.save()
	}); err != nil {
		t.Fatalf("seed state: %v", err)
	}

	// During the network call (m.ownership), the global file lock MUST NOT be held,
	// so another caller can acquire the lock and supersede the lease.
	superseded := false
	m.api = &fencingTestAPI{
		onCall: func() {
			if superseded {
				return
			}
			superseded = true
			// Force lease supersession by writing a higher fencing token under WithLock.
			if err := store.WithLock(ctx, func() error {
				cur, err := store.readLease()
				if err != nil {
					return err
				}
				cur.FencingToken++
				cur.NextFencingToken = cur.FencingToken
				cur.Holder = "competing-reconciler"
				return store.writeLease(cur)
			}); err != nil {
				t.Fatalf("failed to acquire lock during network call (lock was held!): %v", err)
			}
		},
	}

	err := m.reconcile(ctx, 0, true)
	if !errors.Is(err, ErrStaleFencingToken) {
		t.Fatalf("expected reconcile to abort with ErrStaleFencingToken when superseded mid-network-call, got %v", err)
	}
}

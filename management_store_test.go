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

func TestManagementStoreOpLogAvoidsSnapshotRewriteAndPersistsOpSeq(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store := newFileManagementStore(dir)
	store.compactThreshold = 4

	m := &manager{
		dir:     dir,
		hostID:  "host-a",
		scope:   "https://github.com/owner/repo|https://x.atlassian.net|PROJ",
		store:   store,
		profile: Profile{Management: ManagementConfig{Repo: "owner/repo", Host: "github.com"}},
	}

	// Seed snapshot.json and verify legacy state.json is not double-written.
	if err := m.locked(ctx, func() error {
		return m.save()
	}); err != nil {
		t.Fatalf("seed state: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, legacyStateFileName)); !os.IsNotExist(err) {
		t.Fatalf("expected legacy %s not to be written, stat err=%v", legacyStateFileName, err)
	}
	snapPath := filepath.Join(dir, snapshotFileName)
	initialSnap, err := os.ReadFile(snapPath)
	if err != nil {
		t.Fatalf("read initial snapshot: %v", err)
	}

	// First 3 oplog entries (op-pending + op-done + op-pending = 3 < threshold 4) must NOT rewrite snapshot.json.
	if err := m.locked(ctx, func() error {
		if err := m.op(ctx, "op-1", false, func(bool) (any, error) { return map[string]int{"ok": 1}, nil }); err != nil {
			return err
		}
		return m.appendStateError(ctx, "transient")
	}); err != nil {
		t.Fatalf("append below threshold: %v", err)
	}
	after3Snap, err := os.ReadFile(snapPath)
	if err != nil {
		t.Fatalf("read snapshot after 3 ops: %v", err)
	}
	if string(after3Snap) != string(initialSnap) {
		t.Fatalf("snapshot.json was rewritten before compactThreshold was reached")
	}
	if got := store.opLogCount(); got != 3 {
		t.Fatalf("opLogCount = %d, want 3", got)
	}

	// Restart before compaction: opSeq must resume from oplog seq (3 -> next is 4, triggering compaction).
	restartedStore := newFileManagementStore(dir)
	restartedStore.compactThreshold = 4
	restarted := &manager{
		dir:     dir,
		hostID:  "host-a",
		scope:   m.scope,
		store:   restartedStore,
		profile: m.profile,
	}
	if err := restarted.locked(ctx, func() error {
		if restarted.opSeq != 3 {
			t.Fatalf("restarted opSeq before compact = %d, want 3", restarted.opSeq)
		}
		return restarted.appendStateError(ctx, "")
	}); err != nil {
		t.Fatalf("append 4th op triggering compact: %v", err)
	}
	if got := restartedStore.opLogCount(); got != 0 {
		t.Fatalf("expected oplog reset after hitting compactThreshold, got %d", got)
	}

	// Restart after compaction: opSeq must persist from snapshot.json last_op_seq.
	restartedStore2 := newFileManagementStore(dir)
	restartedStore2.compactThreshold = 4
	restarted2 := &manager{
		dir:     dir,
		hostID:  "host-a",
		scope:   m.scope,
		store:   restartedStore2,
		profile: m.profile,
	}
	if err := restarted2.locked(ctx, func() error {
		if restarted2.opSeq != 4 {
			t.Fatalf("restarted opSeq after compact = %d, want 4", restarted2.opSeq)
		}
		if restarted2.state.LastOpSeq != 4 {
			t.Fatalf("persisted LastOpSeq = %d, want 4", restarted2.state.LastOpSeq)
		}
		if restarted2.state.Ops["op-1"] == nil || restarted2.state.Ops["op-1"].State != "done" {
			t.Fatalf("compacted snapshot lost op-1: %+v", restarted2.state.Ops)
		}
		return nil
	}); err != nil {
		t.Fatalf("verify after compact restart: %v", err)
	}
}

func TestApplyAndResumeAreFencedByLease(t *testing.T) {
	ctx := context.Background()
	m, f := testManager(t)
	p, err := m.preview(ctx, simplePlan())
	if err != nil {
		t.Fatalf("preview: %v", err)
	}

	store := m.ensureStore()
	otherLease, err := store.AcquireLease(ctx, "other-reconcile", "host-b", time.Minute)
	if err != nil {
		t.Fatalf("AcquireLease host-b: %v", err)
	}
	before := writes(f.calls)
	if err := m.apply(ctx, p.Digest); !errors.Is(err, ErrMultiHostDualWrite) {
		t.Fatalf("expected apply to fail with ErrMultiHostDualWrite, got %v", err)
	}
	if err := m.resume(ctx); !errors.Is(err, ErrMultiHostDualWrite) {
		t.Fatalf("expected resume to fail with ErrMultiHostDualWrite, got %v", err)
	}
	if writes(f.calls) != before {
		t.Fatalf("fenced apply/resume performed tracker writes")
	}

	// Same host but different active lease holder must also block apply and resume.
	if err := store.ReleaseLease(ctx, otherLease); err != nil {
		t.Fatalf("ReleaseLease host-b: %v", err)
	}
	holderLease, err := store.AcquireLease(ctx, "reconcile", m.effectiveHostID(), time.Minute)
	if err != nil {
		t.Fatalf("AcquireLease same-host other holder: %v", err)
	}
	if err := m.apply(ctx, p.Digest); err == nil {
		t.Fatalf("expected apply to reject active competing lease holder")
	}
	if err := m.resume(ctx); err == nil {
		t.Fatalf("expected resume to reject active competing lease holder")
	}
	if err := store.ReleaseLease(ctx, holderLease); err != nil {
		t.Fatalf("ReleaseLease holder: %v", err)
	}

	// Once released, apply succeeds.
	if err := m.apply(ctx, p.Digest); err != nil {
		t.Fatalf("apply after lease release: %v", err)
	}
}

func TestReconcileRenewsLeaseWhenHalfTTLElapsed(t *testing.T) {
	ctx := context.Background()
	m, _ := appliedManager(t)
	if err := m.register(ctx, 10, true, 0, "working"); err != nil {
		t.Fatalf("register 10: %v", err)
	}
	if err := m.register(ctx, 11, true, 0, "working-2"); err != nil {
		t.Fatalf("register 11: %v", err)
	}
	now := time.Date(2027, 1, 1, 13, 0, 0, 0, time.UTC)
	store := m.ensureStore().(*fileManagementStore)
	store.now = func() time.Time { return now }
	m.leaseTTL = time.Minute

	initialExpiry := now.Add(m.leaseTTL)
	var renewedExpiry time.Time
	seenRenewed := false
	var firstPath string
	origAPI := m.api
	m.api = trackerFunc(func(ctx context.Context, system, method, path string, input, output any) error {
		if system == "github" && (path == "/repos/owner/repo/issues/10" || path == "/repos/owner/repo/issues/11") {
			if firstPath == "" {
				firstPath = path
				// Advance past half of leaseTTL (40s > 30s) during the first item's syncOne.
				now = now.Add(40 * time.Second)
			} else if path != firstPath && !seenRenewed {
				lease, lerr := store.readLease()
				if lerr != nil {
					t.Errorf("readLease on second item: %v", lerr)
				}
				renewedExpiry = lease.ExpiresAt
				if renewedExpiry.After(initialExpiry) {
					seenRenewed = true
				}
			}
		}
		return origAPI.call(ctx, system, method, path, input, output)
	})
	if err := m.reconcile(ctx, 0, true); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if !seenRenewed {
		t.Fatalf("expected lease to be renewed past %v during reconcile, got %v", initialExpiry, renewedExpiry)
	}
}

package main

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestPersistentJobQueueSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	q1 := newPersistentJobQueue(dir)
	if err := q1.Enqueue(ctx, []Job{
		{RunID: RunID{Repo: "owner/repo", Issue: 101, Attempt: 1}, Issue: 101, Base: "origin/main"},
		{RunID: RunID{Repo: "owner/repo", Issue: 102, Attempt: 1}, Issue: 102, Base: "origin/main"},
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	// Simulate control-plane restart with a new PersistentJobQueue instance.
	q2 := newPersistentJobQueue(dir)
	jobs, err := q2.List(ctx)
	if err != nil {
		t.Fatalf("List after restart: %v", err)
	}
	if len(jobs) != 2 || jobs[0].Job.Issue != 101 || jobs[1].Job.Issue != 102 {
		t.Fatalf("unexpected persisted jobs: %+v", jobs)
	}
}

func TestScopedWorkerTokenAndCheckoutSanitization(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

	runID := RunID{Repo: "owner/repo", Issue: 1, Attempt: 1}
	tok, err := IssueScopedToken("worker-1", runID, 1, []string{"checkout:read", "artifacts:write"}, 5*time.Minute, now)
	if err != nil {
		t.Fatalf("IssueScopedToken valid: %v", err)
	}
	if tok.FencingToken != 1 || !tok.ExpiresAt.Equal(now.Add(5*time.Minute)) {
		t.Fatalf("unexpected token: %+v", tok)
	}

	for _, badScope := range []string{"github:write", "jira:write", "provider:key", "admin"} {
		if _, err := IssueScopedToken("worker-1", runID, 1, []string{badScope}, 5*time.Minute, now); !errors.Is(err, ErrForbiddenScope) {
			t.Fatalf("expected ErrForbiddenScope for %q, got %v", badScope, err)
		}
	}

	if _, err := IssueScopedToken("worker-1", runID, 1, []string{"checkout:read"}, 30*time.Minute, now); err == nil {
		t.Fatal("expected error for TTL exceeding maxWorkerTokenTTL")
	}

	if _, err := newWorkerCoordinator(newPersistentJobQueue(t.TempDir()), WorkerCheckoutSpec{
		RepoURL: "https://x-access-token:ghp_secret@github.com/owner/repo.git",
	}); !errors.Is(err, ErrCredentialLeak) {
		t.Fatalf("expected ErrCredentialLeak for embedded credentials in checkout URL, got %v", err)
	}
}

func TestWorkerCoordinatorLeaseHeartbeatArtifactsAndFencing(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

	q := newPersistentJobQueue(dir)
	q.now = func() time.Time { return now }
	if err := q.Enqueue(ctx, []Job{{RunID: RunID{Repo: "owner/repo", Issue: 500, Attempt: 1}, Issue: 500, Base: "origin/main"}}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	coord, err := newWorkerCoordinator(q, WorkerCheckoutSpec{
		RepoURL:  "https://github.com/owner/repo.git",
		Ref:      "origin/main",
		ReadOnly: true,
	})
	if err != nil {
		t.Fatalf("newWorkerCoordinator: %v", err)
	}

	// Worker 1 claims the job.
	claim1, err := coord.ClaimWork(ctx, WorkerClaimRequest{WorkerID: "worker-1", LeaseTTL: time.Minute})
	if err != nil {
		t.Fatalf("ClaimWork worker-1: %v", err)
	}
	if claim1.Lease.FencingToken != 1 || claim1.Checkout.RepoURL != "https://github.com/owner/repo.git" {
		t.Fatalf("unexpected claim1: %+v", claim1)
	}

	// Worker 1 heartbeats and submits bounded artifact.
	now = now.Add(30 * time.Second)
	hb, err := coord.Heartbeat(ctx, WorkerHeartbeatRequest{
		LeaseID:      claim1.Lease.LeaseID,
		WorkerID:     "worker-1",
		FencingToken: claim1.Lease.FencingToken,
		LeaseTTL:     time.Minute,
	})
	if err != nil {
		t.Fatalf("Heartbeat: %v", err)
	}
	if !hb.ExpiresAt.Equal(now.Add(time.Minute)) {
		t.Fatalf("unexpected heartbeat expiry: %v", hb.ExpiresAt)
	}

	if err := coord.SubmitArtifacts(ctx, WorkerArtifactSubmission{
		LeaseID:      claim1.Lease.LeaseID,
		WorkerID:     "worker-1",
		FencingToken: claim1.Lease.FencingToken,
		Artifacts: []QAArtifact{
			{Kind: "trace", Name: "run.log", Path: "/qa/run.log", Bytes: 128, SHA256: "abc123"},
		},
	}); err != nil {
		t.Fatalf("SubmitArtifacts: %v", err)
	}

	// Advance past lease expiry; worker-1's lease expires and control plane reclaims it.
	now = now.Add(2 * time.Minute)
	reclaimed, err := coord.ReclaimExpiredLeases(ctx)
	if err != nil || reclaimed != 1 {
		t.Fatalf("expected 1 reclaimed lease, got reclaimed=%d err=%v", reclaimed, err)
	}

	// Stale worker-1 is fenced out on Heartbeat and CompleteWork.
	if _, err := coord.Heartbeat(ctx, WorkerHeartbeatRequest{
		LeaseID:      claim1.Lease.LeaseID,
		WorkerID:     "worker-1",
		FencingToken: claim1.Lease.FencingToken,
	}); !errors.Is(err, ErrWorkerLeaseNotFound) && !errors.Is(err, ErrStaleFencingToken) {
		t.Fatalf("expected stale worker-1 heartbeat rejection, got %v", err)
	}

	// Worker 2 claims the reclaimed job with a higher fencing token and completes it.
	claim2, err := coord.ClaimWork(ctx, WorkerClaimRequest{WorkerID: "worker-2", LeaseTTL: time.Minute})
	if err != nil {
		t.Fatalf("ClaimWork worker-2: %v", err)
	}
	if claim2.Lease.FencingToken <= claim1.Lease.FencingToken {
		t.Fatalf("expected higher fencing token for worker-2, got %d <= %d", claim2.Lease.FencingToken, claim1.Lease.FencingToken)
	}
	if err := coord.CompleteWork(ctx, WorkerCompleteRequest{
		LeaseID:      claim2.Lease.LeaseID,
		WorkerID:     "worker-2",
		FencingToken: claim2.Lease.FencingToken,
		Result:       WorkerResult{Exit: "Pass", Summary: "done"},
	}); err != nil {
		t.Fatalf("CompleteWork worker-2: %v", err)
	}

	jobs, err := q.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(jobs) != 1 || jobs[0].Status != "completed" || jobs[0].Result == nil || jobs[0].Result.Exit != "Pass" {
		t.Fatalf("unexpected final job state: %+v", jobs)
	}
}

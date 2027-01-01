package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	defaultWorkerLeaseTTL  = 2 * time.Minute
	maxWorkerTokenTTL      = 15 * time.Minute
	maxWorkerArtifactBytes = 16 << 20
)

var (
	ErrWorkerLeaseNotFound = errors.New("worker lease not found")
	ErrWorkerLeaseExpired  = errors.New("worker lease expired")
	ErrForbiddenScope      = errors.New("forbidden worker token scope: control plane retains all tracker/provider credentials")
	ErrCredentialLeak      = errors.New("checkout URL must not contain embedded credentials")
)

var allowedWorkerScopes = map[string]bool{
	"checkout:read":   true,
	"artifacts:write": true,
	"heartbeat:write": true,
}

// QueuedJob is a durable job entry in PersistentJobQueue.
type QueuedJob struct {
	Job            Job           `json:"job"`
	Status         string        `json:"status"` // queued | leased | completed | failed
	LeaseID        string        `json:"lease_id,omitempty"`
	WorkerID       string        `json:"worker_id,omitempty"`
	FencingToken   uint64        `json:"fencing_token,omitempty"`
	LeaseExpiresAt time.Time     `json:"lease_expires_at,omitempty"`
	Attempts       int           `json:"attempts,omitempty"`
	LastError      string        `json:"last_error,omitempty"`
	Result         *WorkerResult `json:"result,omitempty"`
	EnqueuedAt     time.Time     `json:"enqueued_at"`
	UpdatedAt      time.Time     `json:"updated_at"`
}

type persistentQueueSnapshot struct {
	NextFencingToken uint64      `json:"next_fencing_token"`
	Jobs             []QueuedJob `json:"jobs"`
}

// PersistentJobQueue is a durable, file-backed job queue that survives control-plane restarts.
type PersistentJobQueue struct {
	dir string
	now func() time.Time
}

func newPersistentJobQueue(dir string) *PersistentJobQueue {
	return &PersistentJobQueue{dir: dir, now: time.Now}
}

func (q *PersistentJobQueue) clock() time.Time {
	if q.now != nil {
		return q.now().UTC()
	}
	return time.Now().UTC()
}

func (q *PersistentJobQueue) withLock(ctx context.Context, fn func() error) error {
	if err := os.MkdirAll(q.dir, privateDirMode); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(q.dir, "queue.lock"), os.O_CREATE|os.O_RDWR, privateFileMode)
	if err != nil {
		return err
	}
	defer lock.Close()
	for {
		if err = lockFile(lock); err == nil {
			break
		}
		if !isLockHeld(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
	defer unlockFile(lock)
	return fn()
}

func (q *PersistentJobQueue) loadLocked() (persistentQueueSnapshot, error) {
	var snap persistentQueueSnapshot
	b, err := os.ReadFile(filepath.Join(q.dir, "queue.json"))
	if os.IsNotExist(err) {
		return snap, nil
	}
	if err != nil {
		return snap, err
	}
	if err := decodeStrict(b, &snap); err != nil {
		return snap, fmt.Errorf("corrupt persistent queue: %w", err)
	}
	return snap, nil
}

func (q *PersistentJobQueue) saveLocked(snap persistentQueueSnapshot) error {
	return writeJSONAtomic(filepath.Join(q.dir, "queue.json"), snap, true)
}

func (q *PersistentJobQueue) Enqueue(ctx context.Context, jobs []Job) error {
	now := q.clock()
	return q.withLock(ctx, func() error {
		snap, err := q.loadLocked()
		if err != nil {
			return err
		}
		for _, j := range jobs {
			snap.Jobs = append(snap.Jobs, QueuedJob{
				Job:        j,
				Status:     "queued",
				EnqueuedAt: now,
				UpdatedAt:  now,
			})
		}
		return q.saveLocked(snap)
	})
}

func (q *PersistentJobQueue) List(ctx context.Context) ([]QueuedJob, error) {
	var out []QueuedJob
	err := q.withLock(ctx, func() error {
		snap, err := q.loadLocked()
		if err != nil {
			return err
		}
		out = slices.Clone(snap.Jobs)
		return nil
	})
	return out, err
}

// ScopedWorkerToken is a short-lived, scope-restricted token issued to a remote worker.
// Control plane retains all GitHub/Jira/provider credentials; workers never receive them.
type ScopedWorkerToken struct {
	TokenID      string    `json:"token_id"`
	WorkerID     string    `json:"worker_id"`
	RunID        RunID     `json:"run_id"`
	FencingToken uint64    `json:"fencing_token"`
	Scopes       []string  `json:"scopes"`
	IssuedAt     time.Time `json:"issued_at"`
	ExpiresAt    time.Time `json:"expires_at"`
}

// IssueScopedToken validates scopes and TTL and returns a short-lived ScopedWorkerToken.
func IssueScopedToken(workerID string, runID RunID, fencingToken uint64, scopes []string, ttl time.Duration, now time.Time) (ScopedWorkerToken, error) {
	if strings.TrimSpace(workerID) == "" {
		return ScopedWorkerToken{}, fmt.Errorf("worker_id must not be empty")
	}
	if ttl <= 0 || ttl > maxWorkerTokenTTL {
		return ScopedWorkerToken{}, fmt.Errorf("worker token ttl %s must be in (0, %s]", ttl, maxWorkerTokenTTL)
	}
	if len(scopes) == 0 {
		return ScopedWorkerToken{}, fmt.Errorf("at least one worker scope is required")
	}
	for _, sc := range scopes {
		if !allowedWorkerScopes[sc] {
			return ScopedWorkerToken{}, fmt.Errorf("%w: %q", ErrForbiddenScope, sc)
		}
	}
	return ScopedWorkerToken{
		TokenID:      "wtok-" + rand.Text(),
		WorkerID:     workerID,
		RunID:        runID,
		FencingToken: fencingToken,
		Scopes:       slices.Clone(scopes),
		IssuedAt:     now.UTC(),
		ExpiresAt:    now.UTC().Add(ttl),
	}, nil
}

// WorkerCheckoutSpec describes a clean, credential-free checkout for a worker.
type WorkerCheckoutSpec struct {
	RepoURL   string `json:"repo_url"`
	Ref       string `json:"ref"`
	CommitSHA string `json:"commit_sha,omitempty"`
	ReadOnly  bool   `json:"read_only,omitempty"`
}

func sanitizeCheckoutSpec(spec WorkerCheckoutSpec) (WorkerCheckoutSpec, error) {
	if strings.TrimSpace(spec.RepoURL) == "" {
		return WorkerCheckoutSpec{}, fmt.Errorf("checkout repo_url must not be empty")
	}
	u, err := url.Parse(spec.RepoURL)
	if err == nil && u.User != nil {
		return WorkerCheckoutSpec{}, ErrCredentialLeak
	}
	if strings.TrimSpace(spec.Ref) == "" {
		spec.Ref = "HEAD"
	}
	return spec, nil
}

// WorkerLease represents an active lease held by a remote worker for one QueuedJob.
type WorkerLease struct {
	LeaseID      string    `json:"lease_id"`
	WorkerID     string    `json:"worker_id"`
	JobIndex     int       `json:"job_index"`
	RunID        RunID     `json:"run_id"`
	FencingToken uint64    `json:"fencing_token"`
	AcquiredAt   time.Time `json:"acquired_at"`
	ExpiresAt    time.Time `json:"expires_at"`
}

type WorkerClaimRequest struct {
	WorkerID string        `json:"worker_id"`
	LeaseTTL time.Duration `json:"lease_ttl,omitempty"`
	Scopes   []string      `json:"scopes,omitempty"`
}

type WorkerClaimResponse struct {
	Lease    WorkerLease        `json:"lease"`
	Job      Job                `json:"job"`
	Token    ScopedWorkerToken  `json:"token"`
	Checkout WorkerCheckoutSpec `json:"checkout"`
}

type WorkerHeartbeatRequest struct {
	LeaseID      string        `json:"lease_id"`
	WorkerID     string        `json:"worker_id"`
	FencingToken uint64        `json:"fencing_token"`
	LeaseTTL     time.Duration `json:"lease_ttl,omitempty"`
}

type WorkerHeartbeatResponse struct {
	LeaseID      string    `json:"lease_id"`
	FencingToken uint64    `json:"fencing_token"`
	ExpiresAt    time.Time `json:"expires_at"`
}

type WorkerArtifactSubmission struct {
	LeaseID      string       `json:"lease_id"`
	WorkerID     string       `json:"worker_id"`
	FencingToken uint64       `json:"fencing_token"`
	Artifacts    []QAArtifact `json:"artifacts"`
}

type WorkerResult struct {
	Exit      string       `json:"exit"`
	Summary   string       `json:"summary,omitempty"`
	Artifacts []QAArtifact `json:"artifacts,omitempty"`
}

type WorkerCompleteRequest struct {
	LeaseID      string       `json:"lease_id"`
	WorkerID     string       `json:"worker_id"`
	FencingToken uint64       `json:"fencing_token"`
	Result       WorkerResult `json:"result"`
	Err          string       `json:"err,omitempty"`
	Retryable    bool         `json:"retryable,omitempty"`
}

// WorkerCoordinator runs on the control plane, retaining all GitHub/Jira/provider credentials
// while leasing work, renewing heartbeats, accepting bounded artifacts, and reclaiming expired leases.
type WorkerCoordinator struct {
	queue     *PersistentJobQueue
	checkout  WorkerCheckoutSpec
	artifacts map[string][]QAArtifact
}

func newWorkerCoordinator(queue *PersistentJobQueue, checkout WorkerCheckoutSpec) (*WorkerCoordinator, error) {
	clean, err := sanitizeCheckoutSpec(checkout)
	if err != nil {
		return nil, err
	}
	return &WorkerCoordinator{
		queue:     queue,
		checkout:  clean,
		artifacts: map[string][]QAArtifact{},
	}, nil
}

func (c *WorkerCoordinator) ClaimWork(ctx context.Context, req WorkerClaimRequest) (WorkerClaimResponse, error) {
	if strings.TrimSpace(req.WorkerID) == "" {
		return WorkerClaimResponse{}, fmt.Errorf("worker_id must not be empty")
	}
	ttl := req.LeaseTTL
	if ttl <= 0 {
		ttl = defaultWorkerLeaseTTL
	}
	scopes := req.Scopes
	if len(scopes) == 0 {
		scopes = []string{"checkout:read", "artifacts:write", "heartbeat:write"}
	}
	now := c.queue.clock()
	var resp WorkerClaimResponse
	var claimErr error

	err := c.queue.withLock(ctx, func() error {
		snap, err := qLoadOrInit(c.queue)
		if err != nil {
			return err
		}
		idx := -1
		for i, qj := range snap.Jobs {
			if qj.Status == "queued" {
				idx = i
				break
			}
		}
		if idx < 0 {
			claimErr = fmt.Errorf("no queued jobs available")
			return nil
		}
		snap.NextFencingToken++
		tokenNum := snap.NextFencingToken
		leaseID := "lease-" + rand.Text()
		exp := now.Add(ttl)

		qj := &snap.Jobs[idx]
		qj.Status = "leased"
		qj.LeaseID = leaseID
		qj.WorkerID = req.WorkerID
		qj.FencingToken = tokenNum
		qj.LeaseExpiresAt = exp
		qj.Attempts++
		qj.UpdatedAt = now

		tokTTL := min(ttl, maxWorkerTokenTTL)
		tok, err := IssueScopedToken(req.WorkerID, qj.Job.RunID, tokenNum, scopes, tokTTL, now)
		if err != nil {
			claimErr = err
			return nil
		}
		if err := c.queue.saveLocked(snap); err != nil {
			return err
		}
		checkout := c.checkout
		if qj.Job.Base != "" {
			checkout.Ref = qj.Job.Base
		}
		resp = WorkerClaimResponse{
			Lease: WorkerLease{
				LeaseID:      leaseID,
				WorkerID:     req.WorkerID,
				JobIndex:     idx,
				RunID:        qj.Job.RunID,
				FencingToken: tokenNum,
				AcquiredAt:   now,
				ExpiresAt:    exp,
			},
			Job:      qj.Job,
			Token:    tok,
			Checkout: checkout,
		}
		return nil
	})
	if err != nil {
		return WorkerClaimResponse{}, err
	}
	if claimErr != nil {
		return WorkerClaimResponse{}, claimErr
	}
	return resp, nil
}

func qLoadOrInit(q *PersistentJobQueue) (persistentQueueSnapshot, error) {
	return q.loadLocked()
}

func findLeasedJob(snap *persistentQueueSnapshot, leaseID, workerID string, token uint64, now time.Time) (*QueuedJob, error) {
	for i := range snap.Jobs {
		qj := &snap.Jobs[i]
		if qj.LeaseID == leaseID {
			if qj.Status != "leased" {
				return nil, ErrStaleFencingToken
			}
			if qj.WorkerID != workerID || qj.FencingToken != token {
				return nil, ErrStaleFencingToken
			}
			if qj.LeaseExpiresAt.IsZero() || !now.Before(qj.LeaseExpiresAt) {
				return nil, ErrWorkerLeaseExpired
			}
			return qj, nil
		}
	}
	return nil, ErrWorkerLeaseNotFound
}

func (c *WorkerCoordinator) Heartbeat(ctx context.Context, req WorkerHeartbeatRequest) (WorkerHeartbeatResponse, error) {
	ttl := req.LeaseTTL
	if ttl <= 0 {
		ttl = defaultWorkerLeaseTTL
	}
	now := c.queue.clock()
	var resp WorkerHeartbeatResponse
	var hbErr error
	err := c.queue.withLock(ctx, func() error {
		snap, err := c.queue.loadLocked()
		if err != nil {
			return err
		}
		qj, err := findLeasedJob(&snap, req.LeaseID, req.WorkerID, req.FencingToken, now)
		if err != nil {
			hbErr = err
			return nil
		}
		qj.LeaseExpiresAt = now.Add(ttl)
		qj.UpdatedAt = now
		if err := c.queue.saveLocked(snap); err != nil {
			return err
		}
		resp = WorkerHeartbeatResponse{
			LeaseID:      qj.LeaseID,
			FencingToken: qj.FencingToken,
			ExpiresAt:    qj.LeaseExpiresAt,
		}
		return nil
	})
	if err != nil {
		return WorkerHeartbeatResponse{}, err
	}
	if hbErr != nil {
		return WorkerHeartbeatResponse{}, hbErr
	}
	return resp, nil
}

func (c *WorkerCoordinator) SubmitArtifacts(ctx context.Context, sub WorkerArtifactSubmission) error {
	for _, a := range sub.Artifacts {
		if a.Bytes < 0 || a.Bytes > maxWorkerArtifactBytes {
			return fmt.Errorf("artifact %q size %d exceeds limit %d", a.Name, a.Bytes, maxWorkerArtifactBytes)
		}
		if strings.TrimSpace(a.SHA256) == "" {
			return fmt.Errorf("artifact %q missing sha256 digest", a.Name)
		}
	}
	now := c.queue.clock()
	var subErr error
	err := c.queue.withLock(ctx, func() error {
		snap, err := c.queue.loadLocked()
		if err != nil {
			return err
		}
		if _, err := findLeasedJob(&snap, sub.LeaseID, sub.WorkerID, sub.FencingToken, now); err != nil {
			subErr = err
			return nil
		}
		c.artifacts[sub.LeaseID] = append(c.artifacts[sub.LeaseID], sub.Artifacts...)
		return nil
	})
	if err != nil {
		return err
	}
	return subErr
}

func (c *WorkerCoordinator) CompleteWork(ctx context.Context, req WorkerCompleteRequest) error {
	now := qNow(c.queue)
	var compErr error
	err := c.queue.withLock(ctx, func() error {
		snap, err := c.queue.loadLocked()
		if err != nil {
			return err
		}
		qj, err := findLeasedJob(&snap, req.LeaseID, req.WorkerID, req.FencingToken, now)
		if err != nil {
			compErr = err
			return nil
		}
		if req.Err != "" {
			qj.LastError = req.Err
			if req.Retryable {
				qj.Status = "queued"
				qj.LeaseID = ""
				qj.WorkerID = ""
				qj.LeaseExpiresAt = time.Time{}
			} else {
				qj.Status = "failed"
			}
		} else {
			qj.Status = "completed"
			res := req.Result
			if len(res.Artifacts) == 0 && len(c.artifacts[req.LeaseID]) > 0 {
				res.Artifacts = slices.Clone(c.artifacts[req.LeaseID])
			}
			qj.Result = &res
		}
		qj.UpdatedAt = now
		return c.queue.saveLocked(snap)
	})
	if err != nil {
		return err
	}
	return compErr
}

func qNow(q *PersistentJobQueue) time.Time {
	return q.clock()
}

// ReclaimExpiredLeases requeues leased jobs whose lease expired without a heartbeat,
// bumping NextFencingToken so any stale worker is fenced out.
func (c *WorkerCoordinator) ReclaimExpiredLeases(ctx context.Context) (int, error) {
	now := c.queue.clock()
	reclaimed := 0
	err := c.queue.withLock(ctx, func() error {
		snap, err := c.queue.loadLocked()
		if err != nil {
			return err
		}
		changed := false
		for i := range snap.Jobs {
			qj := &snap.Jobs[i]
			if qj.Status == "leased" && !qj.LeaseExpiresAt.IsZero() && !now.Before(qj.LeaseExpiresAt) {
				snap.NextFencingToken++
				qj.Status = "queued"
				qj.LeaseID = ""
				qj.WorkerID = ""
				qj.FencingToken = snap.NextFencingToken
				qj.LeaseExpiresAt = time.Time{}
				qj.LastError = "worker lease expired"
				qj.UpdatedAt = now
				reclaimed++
				changed = true
			}
		}
		if changed {
			return c.queue.saveLocked(snap)
		}
		return nil
	})
	return reclaimed, err
}

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var (
	ErrStaleFencingToken  = errors.New("stale fencing token: lease superseded or expired")
	ErrLeaseExpired       = errors.New("management lease expired")
	ErrMultiHostDualWrite = errors.New("multi-host management dual-writes are explicitly rejected; single-writer control-plane ownership is required")
)

const (
	defaultCompactThreshold = 64
	snapshotFileName        = "snapshot.json"
	legacyStateFileName     = "state.json"
	oplogFileName           = "oplog.jsonl"
	leaseFileName           = "lease.json"
)

// ManagementLogEntry is one append-only operation log record.
type ManagementLogEntry struct {
	Seq           uint64          `json:"seq"`
	Scope         string          `json:"scope,omitempty"`
	FencingToken  uint64          `json:"fencing_token,omitempty"`
	Timestamp     time.Time       `json:"timestamp"`
	Kind          string          `json:"kind"` // op-pending | op-done | op-error | item-update | preview-update | state-error
	OpID          string          `json:"op_id,omitempty"`
	ItemKey       string          `json:"item_key,omitempty"`
	PreviewDigest string          `json:"preview_digest,omitempty"`
	Payload       json.RawMessage `json:"payload,omitempty"`
}

// ManagementLease represents a time-bounded, fenced operation lease for single-writer control-plane ownership.
type ManagementLease struct {
	Holder           string    `json:"holder"`
	HostID           string    `json:"host_id"`
	WriterHostID     string    `json:"writer_host_id,omitempty"`
	FencingToken     uint64    `json:"fencing_token"`
	NextFencingToken uint64    `json:"next_fencing_token"`
	AcquiredAt       time.Time `json:"acquired_at,omitempty"`
	ExpiresAt        time.Time `json:"expires_at,omitempty"`
}

// ManagementStore abstracts management persistence behind snapshot + append-only op log + compaction + fenced leases.
type ManagementStore interface {
	WithLock(ctx context.Context, f func() error) error
	WithFencedLock(ctx context.Context, token uint64, f func() error) error
	Load(ctx context.Context, scope string) (managementState, error)
	AppendOp(ctx context.Context, entry ManagementLogEntry) error
	SaveSnapshot(ctx context.Context, state managementState) error
	Compact(ctx context.Context, state managementState) error
	LastSeq() uint64
	ShouldCompact() bool
	AcquireLease(ctx context.Context, holder, hostID string, ttl time.Duration) (ManagementLease, error)
	RenewLease(ctx context.Context, lease ManagementLease, ttl time.Duration) (ManagementLease, error)
	ReleaseLease(ctx context.Context, lease ManagementLease) error
	ValidateFencing(ctx context.Context, token uint64) error
	VerifySingleWriter(ctx context.Context, hostID string) error
}

type fileManagementStore struct {
	dir              string
	compactThreshold int
	now              func() time.Time
	lastSeq          uint64
	opCount          int
}

func newFileManagementStore(dir string) *fileManagementStore {
	return &fileManagementStore{
		dir:              dir,
		compactThreshold: defaultCompactThreshold,
		now:              time.Now,
	}
}

func (s *fileManagementStore) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *fileManagementStore) LastSeq() uint64 {
	return s.lastSeq
}

func (s *fileManagementStore) ShouldCompact() bool {
	threshold := s.compactThreshold
	if threshold <= 0 {
		threshold = defaultCompactThreshold
	}
	return s.opCount >= threshold
}

func (s *fileManagementStore) WithLock(ctx context.Context, f func() error) error {
	return withFileLock(ctx, filepath.Join(s.dir, "lock"), f)
}

func emptyManagementState(scope string) managementState {
	return managementState{
		Scope:    scope,
		Previews: map[string]*Preview{},
		Items:    map[string]*ManagedItem{},
		Ops:      map[string]*managementOp{},
	}
}

func (s *fileManagementStore) Load(ctx context.Context, scope string) (managementState, error) {
	if err := ctx.Err(); err != nil {
		return managementState{}, err
	}
	state := emptyManagementState(scope)
	snapPath := filepath.Join(s.dir, snapshotFileName)
	b, err := os.ReadFile(snapPath)
	if os.IsNotExist(err) {
		b, err = os.ReadFile(filepath.Join(s.dir, legacyStateFileName))
	}
	if err == nil {
		if err = decodeStrict(b, &state); err != nil {
			return managementState{}, fmt.Errorf("invalid management journal: %w", err)
		}
		if state.Scope != scope || state.Previews == nil || state.Items == nil || state.Ops == nil {
			return managementState{}, fmt.Errorf("incomplete management journal")
		}
	} else if !os.IsNotExist(err) {
		return managementState{}, err
	}
	s.lastSeq = state.LastOpSeq
	s.opCount = 0
	if err := s.replayOpLog(&state); err != nil {
		return managementState{}, err
	}
	return state, nil
}

func (s *fileManagementStore) replayOpLog(state *managementState) error {
	path := filepath.Join(s.dir, oplogFileName)
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()

	var count int
	maxSeq := state.LastOpSeq
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var entry ManagementLogEntry
		if err := json.Unmarshal(line, &entry); err != nil {
			// A crash mid-append can leave a truncated trailing line; stop replay at the corrupt tail.
			break
		}
		if entry.Scope != "" && entry.Scope != state.Scope {
			return fmt.Errorf("incomplete management journal: scope mismatch")
		}
		count++
		if entry.Seq > maxSeq {
			maxSeq = entry.Seq
		}
		applyLogEntry(state, entry)
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if maxSeq > state.LastOpSeq {
		state.LastOpSeq = maxSeq
	}
	s.lastSeq = maxSeq
	s.opCount = count
	return nil
}

func applyLogEntry(state *managementState, entry ManagementLogEntry) {
	if entry.Seq > state.LastOpSeq {
		state.LastOpSeq = entry.Seq
	}
	switch entry.Kind {
	case "op-pending":
		if entry.OpID != "" {
			state.Ops[entry.OpID] = &managementOp{State: "pending"}
		}
	case "op-done":
		if entry.OpID != "" {
			state.Ops[entry.OpID] = &managementOp{State: "done", Result: entry.Payload}
		}
	case "op-error":
		var msg string
		if json.Unmarshal(entry.Payload, &msg) == nil {
			state.Error = msg
		}
	case "item-update":
		if entry.ItemKey != "" {
			var item ManagedItem
			if json.Unmarshal(entry.Payload, &item) == nil {
				state.Items[entry.ItemKey] = &item
			}
		}
	case "preview-update":
		if entry.PreviewDigest != "" {
			var p Preview
			if json.Unmarshal(entry.Payload, &p) == nil {
				state.Previews[entry.PreviewDigest] = &p
			}
		}
	case "state-error":
		var msg string
		if json.Unmarshal(entry.Payload, &msg) == nil {
			state.Error = msg
		}
	}
}

func (s *fileManagementStore) AppendOp(ctx context.Context, entry ManagementLogEntry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.MkdirAll(s.dir, privateDirMode); err != nil {
		return err
	}
	if entry.Timestamp.IsZero() {
		entry.Timestamp = s.clock().UTC()
	}
	b, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	path := filepath.Join(s.dir, oplogFileName)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, privateFileMode)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if entry.Seq > s.lastSeq {
		s.lastSeq = entry.Seq
	}
	s.opCount++
	return nil
}

func (s *fileManagementStore) SaveSnapshot(ctx context.Context, state managementState) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := writeJSONAtomic(filepath.Join(s.dir, snapshotFileName), state, true); err != nil {
		return err
	}
	// Snapshot now contains the full state; reset oplog so older entries are never replayed over it.
	if err := s.resetOpLog(); err != nil {
		return err
	}
	s.opCount = 0
	s.lastSeq = state.LastOpSeq
	return nil
}

func (s *fileManagementStore) Compact(ctx context.Context, state managementState) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.lastSeq > state.LastOpSeq {
		state.LastOpSeq = s.lastSeq
	}
	if err := writeJSONAtomic(filepath.Join(s.dir, snapshotFileName), state, true); err != nil {
		return err
	}
	if err := s.resetOpLog(); err != nil {
		return err
	}
	s.opCount = 0
	s.lastSeq = state.LastOpSeq
	return nil
}

func (s *fileManagementStore) resetOpLog() error {
	return writeFileAtomic(filepath.Join(s.dir, oplogFileName), nil, privateFileMode)
}

func (s *fileManagementStore) opLogCount() int {
	b, err := os.ReadFile(filepath.Join(s.dir, oplogFileName))
	if err != nil || len(b) == 0 {
		return 0
	}
	return bytes.Count(b, []byte{'\n'})
}

func (s *fileManagementStore) readLease() (ManagementLease, error) {
	b, err := os.ReadFile(filepath.Join(s.dir, leaseFileName))
	if os.IsNotExist(err) {
		return ManagementLease{}, nil
	}
	if err != nil {
		return ManagementLease{}, err
	}
	var l ManagementLease
	if err := json.Unmarshal(b, &l); err != nil {
		return ManagementLease{}, fmt.Errorf("corrupt management lease: %w", err)
	}
	return l, nil
}

func (s *fileManagementStore) writeLease(l ManagementLease) error {
	return writeJSONAtomic(filepath.Join(s.dir, leaseFileName), l, true)
}

func (s *fileManagementStore) VerifySingleWriter(ctx context.Context, hostID string) error {
	if strings.TrimSpace(hostID) == "" {
		return fmt.Errorf("hostID must not be empty")
	}
	var checkErr error
	err := s.WithLock(ctx, func() error {
		cur, err := s.readLease()
		if err != nil {
			return err
		}
		now := s.clock().UTC()
		if cur.WriterHostID != "" && cur.WriterHostID != hostID && !cur.ExpiresAt.IsZero() && now.Before(cur.ExpiresAt) {
			checkErr = fmt.Errorf("%w: active writer host=%q, rejected host=%q", ErrMultiHostDualWrite, cur.WriterHostID, hostID)
			return nil
		}
		return nil
	})
	if err != nil {
		return err
	}
	return checkErr
}

func (s *fileManagementStore) AcquireLease(ctx context.Context, holder, hostID string, ttl time.Duration) (ManagementLease, error) {
	if strings.TrimSpace(holder) == "" || strings.TrimSpace(hostID) == "" {
		return ManagementLease{}, fmt.Errorf("holder and hostID must not be empty")
	}
	if ttl <= 0 {
		return ManagementLease{}, fmt.Errorf("lease ttl must be positive")
	}
	var acquired ManagementLease
	var acqErr error
	err := s.WithLock(ctx, func() error {
		cur, err := s.readLease()
		if err != nil {
			return err
		}
		now := s.clock().UTC()
		if cur.WriterHostID != "" && cur.WriterHostID != hostID && !cur.ExpiresAt.IsZero() && now.Before(cur.ExpiresAt) {
			acqErr = fmt.Errorf("%w: active writer host=%q, rejected host=%q", ErrMultiHostDualWrite, cur.WriterHostID, hostID)
			return nil
		}
		if !cur.ExpiresAt.IsZero() && now.Before(cur.ExpiresAt) && cur.Holder != holder {
			acqErr = fmt.Errorf("management lease already held by %q until %s", cur.Holder, cur.ExpiresAt.Format(time.RFC3339))
			return nil
		}
		token := cur.NextFencingToken + 1
		if token <= cur.FencingToken {
			token = cur.FencingToken + 1
		}
		acquired = ManagementLease{
			Holder:           holder,
			HostID:           hostID,
			WriterHostID:     hostID,
			FencingToken:     token,
			NextFencingToken: token,
			AcquiredAt:       now,
			ExpiresAt:        now.Add(ttl),
		}
		return s.writeLease(acquired)
	})
	if err != nil {
		return ManagementLease{}, err
	}
	if acqErr != nil {
		return ManagementLease{}, acqErr
	}
	return acquired, nil
}

func (s *fileManagementStore) RenewLease(ctx context.Context, lease ManagementLease, ttl time.Duration) (ManagementLease, error) {
	if ttl <= 0 {
		return ManagementLease{}, fmt.Errorf("lease ttl must be positive")
	}
	var renewed ManagementLease
	var renewErr error
	err := s.WithLock(ctx, func() error {
		cur, err := s.readLease()
		if err != nil {
			return err
		}
		now := s.clock().UTC()
		if cur.FencingToken != lease.FencingToken || cur.Holder != lease.Holder || cur.HostID != lease.HostID {
			renewErr = ErrStaleFencingToken
			return nil
		}
		if cur.ExpiresAt.IsZero() || !now.Before(cur.ExpiresAt) {
			renewErr = ErrLeaseExpired
			return nil
		}
		cur.ExpiresAt = now.Add(ttl)
		renewed = cur
		return s.writeLease(cur)
	})
	if err != nil {
		return ManagementLease{}, err
	}
	if renewErr != nil {
		return ManagementLease{}, renewErr
	}
	return renewed, nil
}

func (s *fileManagementStore) ReleaseLease(ctx context.Context, lease ManagementLease) error {
	return s.WithLock(ctx, func() error {
		cur, err := s.readLease()
		if err != nil {
			return err
		}
		if cur.FencingToken != lease.FencingToken || cur.Holder != lease.Holder {
			return nil
		}
		cur.ExpiresAt = time.Time{}
		return s.writeLease(cur)
	})
}

func (s *fileManagementStore) validateFencingLocked(token uint64) error {
	cur, err := s.readLease()
	if err != nil {
		return err
	}
	now := s.clock().UTC()
	if token == 0 || cur.FencingToken != token {
		return fmt.Errorf("%w: got token=%d current=%d", ErrStaleFencingToken, token, cur.FencingToken)
	}
	if cur.ExpiresAt.IsZero() || !now.Before(cur.ExpiresAt) {
		return fmt.Errorf("%w: token=%d", ErrLeaseExpired, token)
	}
	return nil
}

func (s *fileManagementStore) ValidateFencing(ctx context.Context, token uint64) error {
	var fenceErr error
	err := s.WithLock(ctx, func() error {
		fenceErr = s.validateFencingLocked(token)
		return nil
	})
	if err != nil {
		return err
	}
	return fenceErr
}

func (s *fileManagementStore) WithFencedLock(ctx context.Context, token uint64, f func() error) error {
	return s.WithLock(ctx, func() error {
		if err := s.validateFencingLocked(token); err != nil {
			return err
		}
		return f()
	})
}

package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestIntakeCaptureAuthIdempotencyAndPendingOnly(t *testing.T) {
	var linearCalls atomic.Int32
	linearSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		linearCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"issue":{"id":"u1","identifier":"ENG-77","title":"Linear intake item","description":"From Linear","url":"https://linear.app/t/ENG-77","state":{"name":"Triage"}}}}`))
	}))
	defer linearSrv.Close()

	voiceSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"transcript":"Add rate limit to capture endpoint. Keep intake human-confirmed."}`))
	}))
	defer voiceSrv.Close()

	prof := defaultProfile("pi")
	prof.Checks = []string{"go test ./..."}
	prof.Linear = LinearConfig{Mode: "intake", APIBase: linearSrv.URL, TeamID: "team-1", WebhookSecret: "sec-123"}

	lin := newLinearTrackerAdapter(prof.Linear, "lin_test", linearSrv.Client())
	store := newIntakeStore(t.TempDir(), prof, lin, voiceSrv.Client())

	mux := http.NewServeMux()
	authed := false
	captureRoutes(mux, store,
		func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method != http.MethodPost || !authed {
				http.Error(w, "forbidden", http.StatusForbidden)
				return false
			}
			return true
		},
		func(r *http.Request) bool { return authed },
	)

	// 1. Unauthenticated request must be rejected.
	req := httptest.NewRequest(http.MethodPost, "/api/capture", bytes.NewBufferString(`{"source":"voice","idempotency_key":"k1","transcript":"hi"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unauthed POST /api/capture = %d, want 403", rec.Code)
	}

	authed = true

	// 2. Missing idempotency key must be rejected.
	req = httptest.NewRequest(http.MethodPost, "/api/capture", bytes.NewBufferString(`{"source":"voice","transcript":"hi"}`))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing idempotency_key = %d, want 400", rec.Code)
	}

	// 3. Invalid Linear signature must be rejected when WebhookSecret is set.
	linBody := []byte(`{"source":"linear","idempotency_key":"wh-1","linear_id":"ENG-77"}`)
	req = httptest.NewRequest(http.MethodPost, "/api/capture", bytes.NewReader(linBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Linear-Signature", "deadbeef")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("invalid Linear-Signature = %d, want 403", rec.Code)
	}

	// 4. Valid signed Linear intake creates a pending draft proposal and deduplicates replay.
	mac := hmac.New(sha256.New, []byte("sec-123"))
	mac.Write(linBody)
	validSig := hex.EncodeToString(mac.Sum(nil))

	for i := 0; i < 2; i++ {
		req = httptest.NewRequest(http.MethodPost, "/api/capture", bytes.NewReader(linBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Linear-Signature", validSig)
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		wantCode := http.StatusCreated
		if i == 1 {
			wantCode = http.StatusOK
		}
		if rec.Code != wantCode {
			t.Fatalf("linear capture attempt %d status = %d, want %d: %s", i, rec.Code, wantCode, rec.Body.String())
		}
		var prop IntakeProposal
		if err := json.Unmarshal(rec.Body.Bytes(), &prop); err != nil {
			t.Fatalf("decode proposal: %v", err)
		}
		if prop.Status != intakeProposalPending || !prop.RequiresHuman {
			t.Fatalf("proposal must require human confirmation: %+v", prop)
		}
		if prop.Deduplicated != (i == 1) {
			t.Fatalf("attempt %d Deduplicated = %v, want %v", i, prop.Deduplicated, i == 1)
		}
		if prop.Draft == nil || prop.Draft.Title != "Linear intake item" {
			t.Fatalf("unexpected draft: %+v", prop.Draft)
		}
	}
	if linearCalls.Load() != 1 {
		t.Fatalf("linear API called %d times on replay, want 1", linearCalls.Load())
	}

	// 5. Voice transcript intake via transcript_url with mode=work_plan produces pending WorkPlan and deduplicates replay.
	voiceBody := `{"source":"voice","mode":"work_plan","transcript_url":"` + voiceSrv.URL + `","speaker":"alice"}`
	for i := 0; i < 2; i++ {
		req = httptest.NewRequest(http.MethodPost, "/api/capture", bytes.NewBufferString(voiceBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "voice-1")
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		wantCode := http.StatusCreated
		if i == 1 {
			wantCode = http.StatusOK
		}
		if rec.Code != wantCode {
			t.Fatalf("voice capture attempt %d status = %d, want %d: %s", i, rec.Code, wantCode, rec.Body.String())
		}
		var prop IntakeProposal
		if err := json.Unmarshal(rec.Body.Bytes(), &prop); err != nil {
			t.Fatalf("decode voice proposal: %v", err)
		}
		if prop.Status != intakeProposalPending || !prop.RequiresHuman || prop.PendingPlan == nil {
			t.Fatalf("voice proposal must be pending WorkPlan: %+v", prop)
		}
		if prop.SourceRef == nil || prop.SourceRef.Provider != "voice" {
			t.Fatalf("voice proposal missing voice SourceRef: %+v", prop.SourceRef)
		}
	}

	list, err := store.List()
	if err != nil {
		t.Fatalf("store.List: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("store.List len = %d, want 2 (1 linear + 1 voice)", len(list))
	}
}

func TestCaptureCLIRequiresAuthAndIdempotency(t *testing.T) {
	t.Setenv("SM_SCRATCH", t.TempDir())
	t.Setenv("SM_CAPTURE_TOKEN", "cli-secret")
	prof := defaultProfile("pi")
	prof.Checks = []string{"go test ./..."}

	if err := captureCLI(context.Background(), prof, []string{"--source", "voice", "--idempotency-key", "k1", "--transcript", "hello"}); err == nil {
		t.Fatalf("captureCLI without token succeeded, want error")
	}
	if err := captureCLI(context.Background(), prof, []string{"--source", "voice", "--auth-token", "wrong", "--idempotency-key", "k1", "--transcript", "hello"}); err == nil {
		t.Fatalf("captureCLI with wrong token succeeded, want error")
	}
	if err := captureCLI(context.Background(), prof, []string{"--source", "voice", "--auth-token", "cli-secret", "--idempotency-key", "k1", "--transcript", "hello world"}); err != nil {
		t.Fatalf("captureCLI valid failed: %v", err)
	}
}

func TestLinearConfigValidate(t *testing.T) {
	if err := (LinearConfig{Mode: "service"}).validate(); err == nil {
		t.Fatalf("LinearConfig with mode=service should fail validation (intake-only)")
	}
	if err := (LinearConfig{Mode: "intake", APIBase: "https://api.linear.app/graphql"}).validate(); err != nil {
		t.Fatalf("valid LinearConfig failed: %v", err)
	}
}

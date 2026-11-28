package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

type fakeGeneration struct {
	runArg    string
	cancelArg string
	cancelOK  bool
	status    GenerationStatus
}

func (f *fakeGeneration) RunNow(_ context.Context, taskID string) ([]string, error) {
	f.runArg = taskID
	return []string{taskID}, nil
}

func (f *fakeGeneration) RequestCancel(taskID string) bool {
	f.cancelArg = taskID
	return f.cancelOK
}

func (f *fakeGeneration) Status() GenerationStatus { return f.status }

func TestWebhook_SubmitsToGenerationQueueToo(t *testing.T) {
	review, gen := &fakeSubmitter{}, &fakeSubmitter{}
	mux := NewMux(Deps{Queue: review, GenQueue: gen, WebhookSecret: "s", Store: &fakePinger{}, Logger: discardLogger()})

	body := []byte(`{"event":"taskTagUpdated","task_id":"t1"}`)
	req := httptest.NewRequest(http.MethodPost, "/webhook/clickup", bytes.NewReader(body))
	req.Header.Set("X-Signature", sign("s", body))
	mux.ServeHTTP(httptest.NewRecorder(), req)

	if len(review.submitted) != 1 || len(gen.submitted) != 1 || gen.submitted[0] != "t1" {
		t.Fatalf("review=%v gen=%v", review.submitted, gen.submitted)
	}
}

func TestGenerateEndpoints(t *testing.T) {
	g := &fakeGeneration{status: GenerationStatus{InWindow: true, Active: "t9"}}
	mux := NewMux(Deps{Queue: &fakeSubmitter{}, Generation: g, Store: &fakePinger{}, Logger: discardLogger()})

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/generate", bytes.NewReader([]byte(`{"task_id":"t1"}`))))
	if rec.Code != http.StatusAccepted || g.runArg != "t1" {
		t.Fatalf("run: code=%d arg=%q", rec.Code, g.runArg)
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/generate", nil))
	var st GenerationStatus
	if err := json.NewDecoder(rec.Body).Decode(&st); err != nil || !st.InWindow || st.Active != "t9" {
		t.Fatalf("status: %+v err=%v", st, err)
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/generate/t9/cancel", nil))
	if rec.Code != http.StatusConflict || g.cancelArg != "t9" {
		t.Fatalf("cancel of inactive task: code=%d", rec.Code)
	}
}

func TestGenerateEndpoints_DisabledWithoutGeneration(t *testing.T) {
	mux := NewMux(Deps{Queue: &fakeSubmitter{}, Store: &fakePinger{}, Logger: discardLogger()})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/generate", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("code = %d, want 404", rec.Code)
	}
}

func TestReadyz_GenerationWorkdirMissing_Returns503(t *testing.T) {
	mux := NewMux(Deps{
		Queue: &fakeSubmitter{}, Store: &fakePinger{}, RepoPath: t.TempDir(),
		ClaudeBinary: fakeClaudeBinary(t), GenWorkdir: filepath.Join(t.TempDir(), "nope"),
		Logger: discardLogger(), ReadyzTimeout: 3 * time.Second,
	})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("code = %d, want 503", rec.Code)
	}
}

func TestReadyz_GenerationHealthy_Returns200(t *testing.T) {
	mux := NewMux(Deps{
		Queue: &fakeSubmitter{}, Store: &fakePinger{}, RepoPath: t.TempDir(),
		ClaudeBinary: fakeClaudeBinary(t), GenWorkdir: t.TempDir(), GenPHPBinary: fakeClaudeBinary(t),
		Logger: discardLogger(), ReadyzTimeout: 3 * time.Second,
	})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d, body %s", rec.Code, rec.Body.String())
	}
}

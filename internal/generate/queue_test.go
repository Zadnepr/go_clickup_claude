package generate

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Zadnepr/go_clickup_claude/internal/clickup"
	"github.com/Zadnepr/go_clickup_claude/internal/config"
	"github.com/Zadnepr/go_clickup_claude/internal/schedule"
	"github.com/Zadnepr/go_clickup_claude/internal/slack"
	"github.com/Zadnepr/go_clickup_claude/internal/store"
)

type fakeClickUp struct {
	mu        sync.Mutex
	task      clickup.Task
	statuses  []string
	assignees []int
	removed   []string
	comments  []string
}

func (f *fakeClickUp) GetTask(_ context.Context, _ string) (*clickup.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t := f.task
	return &t, nil
}

func (f *fakeClickUp) SetStatus(_ context.Context, _ string, status string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statuses = append(f.statuses, status)
	f.task.Status = status
	return nil
}

func (f *fakeClickUp) AddAssignees(_ context.Context, _ string, ids []int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.assignees = append(f.assignees, ids...)
	return nil
}

func (f *fakeClickUp) RemoveTag(_ context.Context, _ string, tag string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, tag)
	return nil
}

func (f *fakeClickUp) AddComment(_ context.Context, _ string, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.comments = append(f.comments, text)
	return nil
}

type fakeSlack struct {
	mu    sync.Mutex
	texts []string
}

func (f *fakeSlack) Send(_ context.Context, text string, _ []slack.Block) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.texts = append(f.texts, text)
	return nil
}

type fakeGenerator struct {
	calls []Request
	res   Result
	err   error
}

func (f *fakeGenerator) Generate(_ context.Context, req Request) (Result, error) {
	f.calls = append(f.calls, req)
	return f.res, f.err
}

type env struct {
	q   *Queue
	cu  *fakeClickUp
	sl  *fakeSlack
	gen *fakeGenerator
	st  *store.Store
}

func newEnv(t *testing.T, now time.Time, res Result, genErr error) *env {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	window, err := schedule.Parse("Mon-Fri 20:00-08:00; Sat-Sun *", time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		UsageLimitPause: 30 * time.Minute,
		Gen: config.GenConfig{
			Enabled: true, ListID: "gen-list", TriggerTag: "ai-gen",
			StatusTrigger: "to do", StatusRunning: "in progress", StatusDone: "review", StatusFail: "rework",
			AssigneeOnDone: "42", Timeout: time.Minute,
			FieldMethod: "Payment Name", FieldDocsURL: "Documentation", FieldCurrencies: "Currency",
		},
	}
	cu := &fakeClickUp{task: clickup.Task{
		ID: "t1", CustomID: "PNL-1234", Name: "CrystalPay", URL: "https://app.clickup.com/t/t1",
		Status: "to do", Tags: []string{"AI-Gen"}, ListID: "gen-list", CreatorID: 7, DeveloperIDs: []int{8},
		TextFields: map[string]string{
			"payment name":    "CrystalPay",
			"documentation": "https://docs.crystalpay.io/",
			"currency":        `{"USD":["EUR"]}`,
		},
	}}
	sl := &fakeSlack{}
	gen := &fakeGenerator{res: res, err: genErr}
	q := New(Deps{
		ClickUp: cu, Store: st, Slack: sl, Generator: gen, Cfg: cfg, Window: window,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:    func() time.Time { return now },
	})
	return &env{q: q, cu: cu, sl: sl, gen: gen, st: st}
}

// 2026-11-23 — понедельник.
var (
	night = time.Date(2026, 11, 23, 22, 0, 0, 0, time.UTC)
	day   = time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
)

func lastRun(t *testing.T, st *store.Store) store.Run {
	t.Helper()
	stats, err := st.Stats(context.Background(), time.Time{})
	if err != nil || len(stats.Runs) == 0 {
		t.Fatalf("no runs recorded: %v", err)
	}
	return stats.Runs[0]
}

func TestOutsideWindowDoesNothing(t *testing.T) {
	e := newEnv(t, day, Result{Status: StatusOK}, nil)
	e.q.process(item{taskID: "t1"})
	if len(e.gen.calls) != 0 || len(e.cu.statuses) != 0 {
		t.Fatal("generation must not start outside the window")
	}
}

func TestManualRunIgnoresWindowAndTag(t *testing.T) {
	e := newEnv(t, day, Result{Status: StatusOK}, nil)
	e.cu.task.Tags = nil
	e.cu.task.Status = "backlog"
	e.q.process(item{taskID: "t1", manual: true})
	if len(e.gen.calls) != 1 {
		t.Fatal("manual run must start generation")
	}
}

func TestManualRunRefusesOtherList(t *testing.T) {
	e := newEnv(t, night, Result{Status: StatusOK}, nil)
	e.cu.task.ListID = "review-list"
	e.q.process(item{taskID: "t1", manual: true})
	if len(e.gen.calls) != 0 {
		t.Fatal("task from another list must not be generated")
	}
}

func TestSuccess(t *testing.T) {
	e := newEnv(t, night, Result{Status: StatusOK, Branches: []string{"PNL-1234-crystalpay"}, CostUSD: 3.5}, nil)
	e.q.process(item{taskID: "t1"})

	if len(e.gen.calls) != 1 {
		t.Fatal("generator must be called once")
	}
	in := e.gen.calls[0].Input
	if in.Method != "CrystalPay" || in.TaskNumber != "PNL-1234" {
		t.Errorf("unexpected input %+v", in)
	}
	if strings.Join(e.cu.statuses, ",") != "in progress,review" {
		t.Errorf("statuses = %v", e.cu.statuses)
	}
	if len(e.cu.assignees) != 1 || e.cu.assignees[0] != 42 {
		t.Errorf("assignees = %v, want GEN_ASSIGNEE_ON_DONE", e.cu.assignees)
	}
	if len(e.cu.removed) != 1 || len(e.cu.comments) != 0 {
		t.Errorf("tag must be removed and no comment posted (generator comments itself): removed=%v comments=%v", e.cu.removed, e.cu.comments)
	}
	r := lastRun(t, e.st)
	if r.Kind != store.KindGenerate || r.Status != store.StatusDone || r.Verdict != StatusOK || r.CostUSD != 3.5 {
		t.Errorf("unexpected run %+v", r)
	}
}

func TestRejectedGoesToFailWithDeveloper(t *testing.T) {
	e := newEnv(t, night, Result{Status: StatusRejected, Error: "reviewer: 3 attempts"}, nil)
	e.q.process(item{taskID: "t1"})
	if strings.Join(e.cu.statuses, ",") != "in progress,rework" {
		t.Errorf("statuses = %v", e.cu.statuses)
	}
	if len(e.cu.assignees) != 1 || e.cu.assignees[0] != 8 {
		t.Errorf("assignees = %v, want Developer field", e.cu.assignees)
	}
	if len(e.cu.comments) != 1 || !strings.Contains(e.cu.comments[0], "reviewer: 3 attempts") {
		t.Errorf("comments = %v", e.cu.comments)
	}
}

func TestInvalidInputDoesNotRunGenerator(t *testing.T) {
	e := newEnv(t, night, Result{Status: StatusOK}, nil)
	delete(e.cu.task.TextFields, "documentation")
	e.q.process(item{taskID: "t1"})
	if len(e.gen.calls) != 0 {
		t.Fatal("generator must not run without input")
	}
	if len(e.cu.comments) != 1 || !strings.Contains(e.cu.comments[0], "Documentation") {
		t.Errorf("comments = %v", e.cu.comments)
	}
	if r := lastRun(t, e.st); r.Verdict != StatusInvalidInput {
		t.Errorf("verdict = %s", r.Verdict)
	}
}

func TestUsageLimitReturnsTaskAndPausesQueue(t *testing.T) {
	e := newEnv(t, night, Result{Status: StatusUsageLimit}, nil)
	e.q.process(item{taskID: "t1"})
	if strings.Join(e.cu.statuses, ",") != "in progress,to do" {
		t.Errorf("statuses = %v", e.cu.statuses)
	}
	if len(e.cu.removed) != 0 {
		t.Error("tag must stay for retry")
	}
	if r := lastRun(t, e.st); r.Status != store.StatusPaused {
		t.Errorf("run status = %s", r.Status)
	}
	e.q.process(item{taskID: "t1"})
	if len(e.gen.calls) != 1 {
		t.Fatal("paused queue must not start a new generation")
	}
}

func TestGeneratorCrashKeepsTaskForHuman(t *testing.T) {
	e := newEnv(t, night, Result{LogPath: "/data/generate/x.log"}, context.DeadlineExceeded)
	e.q.process(item{taskID: "t1"})
	if strings.Join(e.cu.statuses, ",") != "in progress" {
		t.Errorf("statuses = %v, card must stay in running status", e.cu.statuses)
	}
	if len(e.cu.removed) != 0 {
		t.Error("tag must not be removed on crash")
	}
	if r := lastRun(t, e.st); r.Status != store.StatusFailed {
		t.Errorf("run status = %s", r.Status)
	}
	if len(e.cu.comments) != 1 || !strings.Contains(e.cu.comments[0], "/data/generate/x.log") {
		t.Errorf("comments = %v", e.cu.comments)
	}
}

func TestHandleInterrupted(t *testing.T) {
	e := newEnv(t, night, Result{}, nil)
	ctx := context.Background()
	runID, _, err := e.st.TryEnqueueKind(ctx, "t1", store.KindGenerate)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.MarkRunning(ctx, runID); err != nil {
		t.Fatal(err)
	}
	recovered, err := e.st.RecoverFromRestart(ctx)
	if err != nil || len(recovered) != 1 || recovered[0].Kind != store.KindGenerate {
		t.Fatalf("recovered = %+v, err = %v", recovered, err)
	}
	e.q.HandleInterrupted(ctx, runID, "t1")
	if r := lastRun(t, e.st); r.Status != store.StatusFailed {
		t.Errorf("run status = %s", r.Status)
	}
	if len(e.cu.comments) != 1 || len(e.sl.texts) != 1 {
		t.Errorf("expected comment and slack message, got %v / %v", e.cu.comments, e.sl.texts)
	}
}

func TestSubmitDeduplicates(t *testing.T) {
	e := newEnv(t, night, Result{}, nil)
	if !e.q.Submit("t1") || e.q.Submit("t1") {
		t.Fatal("second submit of the same pending task must be rejected")
	}
}

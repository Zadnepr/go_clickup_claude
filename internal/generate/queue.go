package generate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Zadnepr/go_clickup_claude/internal/clickup"
	"github.com/Zadnepr/go_clickup_claude/internal/config"
	"github.com/Zadnepr/go_clickup_claude/internal/schedule"
	"github.com/Zadnepr/go_clickup_claude/internal/slack"
	"github.com/Zadnepr/go_clickup_claude/internal/store"
)

// Этапы прогона генерации (run_stages).
const (
	stageSetup    = "setup"    // перевод в GEN_STATUS_RUNNING, уведомление о начале
	stageInput    = "input"    // разбор custom fields задачи
	stageGenerate = "generate" // php yii payment-generator/generate
	stageDecide   = "decide"   // статус/исполнитель/тег/комментарий по итогу
)

// maxCommentTail — сколько последних символов вывода генератора класть в
// комментарий задачи при провале.
const maxCommentTail = 3000

// ClickUp — часть API ClickUp, нужная генерации.
type ClickUp interface {
	GetTask(ctx context.Context, taskID string) (*clickup.Task, error)
	SetStatus(ctx context.Context, taskID, status string) error
	AddAssignees(ctx context.Context, taskID string, userIDs []int) error
	RemoveTag(ctx context.Context, taskID, tagName string) error
	AddComment(ctx context.Context, taskID, text string) error
}

// Notifier — отправка в Slack.
type Notifier interface {
	Send(ctx context.Context, text string, blocks []slack.Block) error
}

// Deps — зависимости очереди генерации.
type Deps struct {
	ClickUp   ClickUp
	Store     *store.Store
	Slack     Notifier
	Generator Generator
	Cfg       *config.Config
	Window    *schedule.Window
	Logger    *slog.Logger
	// Now — источник времени (подменяется в тестах). nil — time.Now.
	Now func() time.Time
}

type item struct {
	taskID string
	manual bool
}

// Queue — очередь генерации с одним воркером: генератор переключает ветки
// в общей рабочей копии PaymentsMethods и берёт следующий номер константы,
// поэтому два прогона одновременно идти не могут.
type Queue struct {
	deps Deps
	ch   chan item
	wg   sync.WaitGroup

	mu          sync.Mutex
	pending     map[string]bool
	active      string
	cancel      context.CancelFunc
	pausedUntil time.Time
}

// New создаёт очередь генерации.
func New(deps Deps) *Queue {
	if deps.Now == nil {
		deps.Now = time.Now
	}
	return &Queue{deps: deps, ch: make(chan item, 100), pending: map[string]bool{}}
}

// Submit ставит задачу в очередь (вебхук, сверка). Условие триггера и окно
// проверяются при обработке.
func (q *Queue) Submit(taskID string) bool {
	return q.submit(item{taskID: taskID})
}

// SubmitManual — явный запуск оператором: без проверки окна времени и
// тега/статуса, только принадлежность списку GEN_LIST_ID.
func (q *Queue) SubmitManual(taskID string) bool {
	return q.submit(item{taskID: taskID, manual: true})
}

func (q *Queue) submit(it item) bool {
	q.mu.Lock()
	if q.pending[it.taskID] || q.active == it.taskID {
		q.mu.Unlock()
		return false
	}
	q.pending[it.taskID] = true
	q.mu.Unlock()

	select {
	case q.ch <- it:
		return true
	default:
		q.mu.Lock()
		delete(q.pending, it.taskID)
		q.mu.Unlock()
		q.deps.Logger.Warn("generate: queue buffer is full, dropping event; reconcile will pick it up later", "task_id", it.taskID)
		return false
	}
}

// InWindow сообщает, открыто ли сейчас окно генерации.
func (q *Queue) InWindow() bool {
	return q.deps.Window.Contains(q.deps.Now())
}

// Active возвращает task_id идущей генерации или "".
func (q *Queue) Active() string {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.active
}

// Pending возвращает задачи, ожидающие воркера.
func (q *Queue) Pending() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]string, 0, len(q.pending))
	for id := range q.pending {
		out = append(out, id)
	}
	return out
}

// RequestCancel прерывает идущую генерацию задачи taskID.
func (q *Queue) RequestCancel(taskID string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.active != taskID || q.cancel == nil {
		return false
	}
	q.cancel()
	return true
}

// Start запускает единственный воркер.
func (q *Queue) Start() {
	q.wg.Add(1)
	go func() {
		defer q.wg.Done()
		for it := range q.ch {
			q.mu.Lock()
			delete(q.pending, it.taskID)
			q.mu.Unlock()
			q.process(it)
		}
	}()
}

// Shutdown закрывает приём задач и ждёт текущую генерацию не дольше grace.
func (q *Queue) Shutdown(grace time.Duration) {
	close(q.ch)
	done := make(chan struct{})
	go func() {
		q.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(grace):
		q.deps.Logger.Warn("generate: shutdown grace period elapsed while generation was still running")
	}
}

func (q *Queue) pausedFor() time.Duration {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.pausedUntil.Sub(q.deps.Now())
}

func (q *Queue) pauseFor(d time.Duration) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if until := q.deps.Now().Add(d); until.After(q.pausedUntil) {
		q.pausedUntil = until
	}
}

func (q *Queue) eligible(task *clickup.Task, manual bool) bool {
	g := q.deps.Cfg.Gen
	if task.ListID != g.ListID {
		return false
	}
	if manual {
		return true
	}
	if config.NormalizeStatus(task.Status) != config.NormalizeStatus(g.StatusTrigger) {
		return false
	}
	want := config.NormalizeStatus(g.TriggerTag)
	for _, tag := range task.Tags {
		if config.NormalizeStatus(tag) == want {
			return true
		}
	}
	return false
}

func (q *Queue) process(it item) {
	log := q.deps.Logger.With("task_id", it.taskID, "pipeline", "generate")
	g := q.deps.Cfg.Gen

	if !it.manual && !q.InWindow() {
		log.Debug("generate: outside of the generation window, skipping until reconcile inside the window", "window", q.deps.Window.String())
		return
	}
	if remaining := q.pausedFor(); remaining > 0 {
		log.Debug("generate: queue is paused after claude usage limit", "remaining", remaining.Round(time.Second))
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), g.Timeout)
	defer cancel()

	task, err := q.deps.ClickUp.GetTask(ctx, it.taskID)
	if err != nil {
		log.Error("generate: failed to fetch task", "error", err.Error())
		return
	}
	if !q.eligible(task, it.manual) {
		if it.manual {
			log.Warn("generate: manual run refused, task is not in GEN_LIST_ID", "list_id", task.ListID)
		}
		return
	}

	runID, enqueued, err := q.deps.Store.TryEnqueueKind(ctx, task.ID, store.KindGenerate)
	if err != nil {
		log.Error("generate: failed to record run", "error", err.Error())
		return
	}
	if !enqueued {
		log.Debug("generate: task already has an active run")
		return
	}
	log = log.With("run_id", runID)
	if err := q.deps.Store.SetRunTaskInfo(ctx, runID, task.CustomID, task.Name); err != nil {
		log.Error("generate: failed to record task info", "error", err.Error())
	}
	if err := q.deps.Store.MarkRunning(ctx, runID); err != nil {
		log.Error("generate: failed to mark run running", "error", err.Error())
	}

	q.mu.Lock()
	q.active, q.cancel = task.ID, cancel
	q.mu.Unlock()
	defer func() {
		q.mu.Lock()
		q.active, q.cancel = "", nil
		q.mu.Unlock()
	}()

	q.run(ctx, log, task, runID)
}

func (q *Queue) run(ctx context.Context, log *slog.Logger, task *clickup.Task, runID int64) {
	g := q.deps.Cfg.Gen

	q.stage(ctx, log, runID, stageSetup, func() (any, error) {
		if err := q.deps.ClickUp.SetStatus(ctx, task.ID, g.StatusRunning); err != nil {
			log.Error("generate: failed to move task to running status", "status", g.StatusRunning, "available", task.AvailableStatuses, "error", err.Error())
		}
		text, blocks := slack.BuildGenerationStartedMessage(task.Name, task.URL)
		q.send(ctx, log, text, blocks)
		return nil, nil
	})

	var in Input
	if err := q.stage(ctx, log, runID, stageInput, func() (any, error) {
		var err error
		in, err = ResolveInput(task, g)
		return in, err
	}); err != nil {
		var inputErr *InputError
		problems := []string{err.Error()}
		if errors.As(err, &inputErr) {
			problems = inputErr.Problems
		}
		q.finish(log, task, runID, Result{Status: StatusInvalidInput, Error: strings.Join(problems, "\n")}, nil)
		return
	}
	log.Info("generate: starting generator", "method", in.Method, "docs_url", in.DocsURL, "currencies", in.Currencies, "task_number", in.TaskNumber)

	var res Result
	genErr := q.stage(ctx, log, runID, stageGenerate, func() (any, error) {
		var err error
		res, err = q.deps.Generator.Generate(ctx, Request{Input: in, RunID: runID})
		return res, err
	})
	log.Info("generate: generator finished", "status", res.Status, "exit_code", res.ExitCode, "branches", res.Branches,
		"cost_usd", res.CostUSD, "duration", res.Duration.Round(time.Second), "log", res.LogPath)

	q.finish(log, task, runID, res, genErr)
}

// finish переводит карточку и прогон в итоговое состояние.
func (q *Queue) finish(log *slog.Logger, task *clickup.Task, runID int64, res Result, genErr error) {
	g := q.deps.Cfg.Gen
	cfg := q.deps.Cfg
	// Генерация могла съесть весь GEN_TIMEOUT — завершающие вызовы идут на
	// своём контексте.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	usage := store.Usage{CostUSD: res.CostUSD}
	n := slack.GenerationNotification{
		TaskName: task.Name, TaskURL: task.URL, Status: res.Status, Branches: res.Branches,
		CostUSD: res.CostUSD, Duration: res.Duration, Error: res.Error,
	}

	// Сбой процесса/таймаут/отмена или неизвестный итог — не результат
	// генерации. Карточка остаётся в GEN_STATUS_RUNNING с тегом: человек
	// смотрит лог и возвращает её в GEN_STATUS_TRIGGER для повтора. Тег не
	// снимается, но и сверка не подберёт задачу — статус уже не триггерный.
	if genErr != nil || res.Status == StatusError || res.Status == "" {
		reason := res.Error
		if genErr != nil {
			reason = genErr.Error()
		}
		if reason == "" {
			reason = fmt.Sprintf("генератор завершился с кодом %d", res.ExitCode)
		}
		n.Status, n.Error = StatusError, reason
		q.comment(ctx, log, task, fmt.Sprintf(
			"🔥 Автогенерация упала: %s\n\nЛог: %s\nЧтобы повторить, верните задачу в «%s».%s",
			reason, res.LogPath, g.StatusTrigger, tailBlock(res.OutputTail)))
		text, blocks := slack.BuildGenerationResultMessage(n)
		q.send(ctx, log, text, blocks)
		q.recordSlack(ctx, log, runID, text)
		if err := q.deps.Store.MarkFailed(ctx, runID, "", reason, usage); err != nil {
			log.Error("generate: failed to mark run failed", "error", err.Error())
		}
		return
	}

	if res.Status == StatusUsageLimit {
		if err := q.deps.ClickUp.SetStatus(ctx, task.ID, g.StatusTrigger); err != nil {
			log.Error("generate: failed to return task to trigger status", "error", err.Error())
		}
		q.pauseFor(cfg.UsageLimitPause)
		text, blocks := slack.BuildPausedMessage(task.Name, task.URL, cfg.UsageLimitPause, "генерация: исчерпан лимит claude")
		q.send(ctx, log, text, blocks)
		q.recordSlack(ctx, log, runID, text)
		if err := q.deps.Store.MarkPaused(ctx, runID, "", res.Error, usage); err != nil {
			log.Error("generate: failed to mark run paused", "error", err.Error())
		}
		return
	}

	targetStatus, assignee := g.StatusFail, g.AssigneeOnFail
	if res.Status == StatusOK {
		targetStatus, assignee = g.StatusDone, g.AssigneeOnDone
	}

	_ = q.stage(ctx, log, runID, stageDecide, func() (any, error) {
		if targetStatus != "" {
			if err := q.deps.ClickUp.SetStatus(ctx, task.ID, targetStatus); err != nil {
				log.Error("generate: failed to move task", "status", targetStatus, "available", task.AvailableStatuses, "error", err.Error())
			}
		}
		ids := pickAssignees(assignee, task)
		if len(ids) > 0 {
			if err := q.deps.ClickUp.AddAssignees(ctx, task.ID, ids); err != nil {
				log.Error("generate: failed to add assignees", "assignees", ids, "error", err.Error())
			}
		}
		if err := q.deps.ClickUp.RemoveTag(ctx, task.ID, g.TriggerTag); err != nil {
			log.Error("generate: failed to remove trigger tag", "error", err.Error())
		}
		// При ok ветки и логи в задачу публикует сам генератор (--task).
		if res.Status != StatusOK {
			q.comment(ctx, log, task, failureComment(res))
		}
		n.ToStatus = targetStatus
		return map[string]any{"target_status": targetStatus, "assignees": ids}, nil
	})

	text, blocks := slack.BuildGenerationResultMessage(n)
	q.send(ctx, log, text, blocks)
	q.recordSlack(ctx, log, runID, text)
	if err := q.deps.Store.MarkDone(ctx, runID, res.Status, "", usage); err != nil {
		log.Error("generate: failed to mark run done", "error", err.Error())
	}
}

// HandleInterrupted закрывает прогон генерации, оборванный рестартом
// сервиса. Генерация не идемпотентна (ветки, файлы метода, миграции), поэтому
// автоматически не повторяется: прогон помечается failed, человеку уходит
// комментарий и уведомление.
func (q *Queue) HandleInterrupted(ctx context.Context, runID int64, taskID string) {
	log := q.deps.Logger.With("task_id", taskID, "run_id", runID, "pipeline", "generate")
	const reason = "генерация прервана перезапуском сервиса"
	if err := q.deps.Store.MarkFailed(ctx, runID, "", reason, store.Usage{}); err != nil {
		log.Error("generate: failed to mark interrupted run failed", "error", err.Error())
	}
	task, err := q.deps.ClickUp.GetTask(ctx, taskID)
	if err != nil {
		log.Error("generate: failed to fetch interrupted task", "error", err.Error())
		return
	}
	q.comment(ctx, log, task, fmt.Sprintf(
		"⚠️ %s. В рабочей копии могли остаться файлы метода и миграции — проверьте и верните задачу в «%s» для повтора (при необходимости с --force в GEN_EXTRA_ARGS).",
		reason, q.deps.Cfg.Gen.StatusTrigger))
	text, blocks := slack.BuildGenerationResultMessage(slack.GenerationNotification{
		TaskName: task.Name, TaskURL: task.URL, Status: StatusError, Error: reason,
	})
	q.send(ctx, log, text, blocks)
}

func (q *Queue) stage(ctx context.Context, log *slog.Logger, runID int64, name string, fn func() (any, error)) error {
	if err := q.deps.Store.StartStage(ctx, runID, name); err != nil {
		log.Error("generate: failed to record stage start", "stage", name, "error", err.Error())
	}
	data, err := fn()
	// Запись журнала не должна зависеть от того, жив ли ещё ctx прогона.
	fctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err != nil {
		if ferr := q.deps.Store.FailStage(fctx, runID, name, err.Error()); ferr != nil {
			log.Error("generate: failed to record stage failure", "stage", name, "error", ferr.Error())
		}
		return err
	}
	raw, merr := json.Marshal(data)
	if merr != nil {
		raw = []byte("{}")
	}
	if ferr := q.deps.Store.FinishStage(fctx, runID, name, raw); ferr != nil {
		log.Error("generate: failed to record stage finish", "stage", name, "error", ferr.Error())
	}
	return nil
}

func (q *Queue) comment(ctx context.Context, log *slog.Logger, task *clickup.Task, text string) {
	if err := q.deps.ClickUp.AddComment(ctx, task.ID, text); err != nil {
		log.Error("generate: failed to add comment", "error", err.Error())
	}
}

func (q *Queue) send(ctx context.Context, log *slog.Logger, text string, blocks []slack.Block) {
	if err := q.deps.Slack.Send(ctx, text, blocks); err != nil {
		log.Error("generate: failed to send slack message", "error", err.Error())
	}
}

func (q *Queue) recordSlack(ctx context.Context, log *slog.Logger, runID int64, text string) {
	if err := q.deps.Store.SetRunSlackMessage(ctx, runID, text); err != nil {
		log.Error("generate: failed to record slack message", "error", err.Error())
	}
}

// pickAssignees: явный ID из конфигурации → custom field Developer → автор.
func pickAssignees(configured string, task *clickup.Task) []int {
	if id, err := strconv.Atoi(strings.TrimSpace(configured)); err == nil && id > 0 {
		return []int{id}
	}
	if len(task.DeveloperIDs) > 0 {
		return task.DeveloperIDs
	}
	if task.CreatorID > 0 {
		return []int{task.CreatorID}
	}
	return nil
}

func failureComment(res Result) string {
	var title string
	switch res.Status {
	case StatusRejected:
		title = "❌ Автогенерация: reviewer не принял класс за отведённые попытки."
	case StatusBlocked:
		title = "⛔ Автогенерация: по этой документации метод реализовать нельзя — нужна другая документация."
	case StatusInvalidInput:
		title = "✍️ Автогенерация не запущена: исправьте входные данные и верните задачу в очередь."
	default:
		title = "Автогенерация завершилась со статусом " + res.Status + "."
	}
	text := title
	if res.Error != "" {
		text += "\n\n" + res.Error
	}
	if res.LogPath != "" {
		text += "\n\nЛог: " + res.LogPath
	}
	return text + tailBlock(res.OutputTail)
}

func tailBlock(out string) string {
	out = strings.TrimSpace(out)
	if out == "" {
		return ""
	}
	if r := []rune(out); len(r) > maxCommentTail {
		out = "…" + string(r[len(r)-maxCommentTail:])
	}
	return "\n\nКонец вывода генератора:\n```\n" + out + "\n```"
}

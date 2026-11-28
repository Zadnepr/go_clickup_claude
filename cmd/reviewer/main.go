// Команда reviewer — микросервис автоматического ревью задач ClickUp
// силами claude -p. См. README.md для деталей эксплуатации.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Zadnepr/go_clickup_claude/internal/clickup"
	"github.com/Zadnepr/go_clickup_claude/internal/config"
	"github.com/Zadnepr/go_clickup_claude/internal/generate"
	"github.com/Zadnepr/go_clickup_claude/internal/httpapi"
	"github.com/Zadnepr/go_clickup_claude/internal/queue"
	"github.com/Zadnepr/go_clickup_claude/internal/review"
	"github.com/Zadnepr/go_clickup_claude/internal/schedule"
	"github.com/Zadnepr/go_clickup_claude/internal/slack"
	"github.com/Zadnepr/go_clickup_claude/internal/store"
)

// registeredWebhookEvents — события, на которые сервис подписывается при
// регистрации вебхука (см. Требование 1.1).
var registeredWebhookEvents = []string{
	"taskStatusUpdated",
	"taskTagUpdated",
	"taskCreated",
	"taskMoved",
}

func main() {
	registerWebhook := flag.Bool("register-webhook", false, "создать вебхук ClickUp, напечатать секрет и завершить работу")
	webhookURL := flag.String("webhook-url", "", "публичный URL для --register-webhook, например https://host/webhook/clickup")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	cfg, err := config.Load(nil)
	if err != nil {
		logger.Error("invalid configuration", "error", err.Error())
		os.Exit(1)
	}

	if *registerWebhook {
		if err := runRegisterWebhook(cfg, *webhookURL, logger); err != nil {
			logger.Error("failed to register webhook", "error", err.Error())
			os.Exit(1)
		}
		return
	}

	if err := run(cfg, logger); err != nil {
		logger.Error("service exited with error", "error", err.Error())
		os.Exit(1)
	}
}

func runRegisterWebhook(cfg *config.Config, webhookURL string, logger *slog.Logger) error {
	if webhookURL == "" {
		return fmt.Errorf("--webhook-url обязателен для --register-webhook")
	}

	cuClient := clickup.NewClient(cfg.CUAPIToken, cfg.CUTeamID, clickup.WithLogger(logger))
	defer cuClient.Close()

	id, secret, err := cuClient.CreateWebhook(context.Background(), webhookURL, registeredWebhookEvents)
	if err != nil {
		return err
	}

	fmt.Printf("Вебхук создан: id=%s\nCU_WEBHOOK_SECRET=%s\n", id, secret)
	fmt.Println("Положите CU_WEBHOOK_SECRET в .env — без неё эндпоинт вебхука не поднимется.")
	return nil
}

func run(cfg *config.Config, logger *slog.Logger) error {
	if cfg.RepoURL != "" {
		if err := cloneRepoIfMissing(cfg, logger); err != nil {
			return fmt.Errorf("clone repository: %w", err)
		}
	}

	st, err := store.Open(cfg.DBPath)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer st.Close()

	var recoveredTaskIDs []string
	var interruptedGen []store.RecoveredRun
	if runs, err := st.RecoverFromRestart(context.Background()); err != nil {
		logger.Error("failed to recover runs after restart", "error", err.Error())
	} else if len(runs) > 0 {
		for _, r := range runs {
			if r.Kind == store.KindGenerate {
				interruptedGen = append(interruptedGen, r)
				continue
			}
			recoveredTaskIDs = append(recoveredTaskIDs, r.TaskID)
		}
		logger.Warn("recovered runs left running by a previous instance", "count", len(runs),
			"review_task_ids", recoveredTaskIDs, "interrupted_generations", len(interruptedGen))
	}

	cuClient := clickup.NewClient(cfg.CUAPIToken, cfg.CUTeamID, clickup.WithLogger(logger))
	defer cuClient.Close()

	notifier := slack.NewNotifier(cfg.SlackWebhookURL)
	runner := review.NewRunner(cfg.RepoPath, cfg.Home, cfg.ClaudeModel, cfg.ClaudeEffort)
	// Настройки, изменённые через веб-интерфейс (PUT /api/config/model),
	// переживают перезапуск сервиса в БД (см. store.SetSetting) — если там
	// что-то есть, оно приоритетнее .env, потому что оно новее.
	applyStoredModelEffort(context.Background(), st, runner, logger)

	q := queue.New(queue.Deps{
		ClickUp: cuClient,
		Store:   st,
		Slack:   notifier,
		Runner:  runner,
		Cfg:     cfg,
		Logger:  logger,
	}, 100)
	q.Start(cfg.WorkerConcurrency)

	// Прогоны, прерванные предыдущим падением/убийством процесса, доводятся
	// до конца в первую очередь, независимо от того, как сейчас выглядит
	// карточка задачи в ClickUp (см. Queue.SubmitResume).
	for _, taskID := range recoveredTaskIDs {
		q.SubmitResume(taskID)
	}

	genQueue, err := startGeneration(cfg, cuClient, st, notifier, logger)
	if err != nil {
		return err
	}
	if genQueue != nil {
		for _, r := range interruptedGen {
			genQueue.HandleInterrupted(context.Background(), r.RunID, r.TaskID)
		}
	} else if len(interruptedGen) > 0 {
		logger.Warn("generation is disabled (GEN_LIST_ID is empty) but interrupted generation runs were found", "count", len(interruptedGen))
	}

	var genSubmitter httpapi.Submitter
	var genControl httpapi.GenerationControl
	if genQueue != nil {
		genSubmitter = genQueue
		genControl = &generationTrigger{cfg: cfg, cuClient: cuClient, queue: genQueue}
	}

	mux := httpapi.NewMux(httpapi.Deps{
		Queue:         q,
		GenQueue:      genSubmitter,
		Generation:    genControl,
		GenWorkdir:    genWorkdir(cfg),
		GenPHPBinary:  cfg.Gen.PHPBinary,
		Trigger:       &manualRunner{cfg: cfg, cuClient: cuClient, queue: q, logger: logger},
		WebhookSecret: cfg.CUWebhookSecret,
		Store:         st,
		ClickUp:       cuClient,
		Runner:        runner,
		Cfg:           cfg,
		RepoPath:      cfg.RepoPath,
		ClaudeBinary:  "claude",
		Logger:        logger,
	})

	httpServer := &http.Server{
		Addr:    fmt.Sprintf(":%d", cfg.Port),
		Handler: mux,
	}

	serverErr := make(chan error, 1)
	go func() {
		logger.Info("http server listening", "port", cfg.Port)
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			serverErr <- err
		}
	}()

	stopReconcile := make(chan struct{})
	if cfg.ReconcileInterval > 0 {
		logger.Info("reconcile loop starting", "interval", cfg.ReconcileInterval.String())
		go runReconcileLoop(cfg, cuClient, q, genQueue, logger, stopReconcile)
	} else {
		logger.Warn("reconcile loop disabled (RECONCILE_INTERVAL <= 0)")
	}

	// Обычный signal.Notify, а не NotifyContext: NotifyContext перехватывает
	// сигнал только один раз и после первого срабатывания возвращает его
	// обработку в дефолтный режим — повторный SIGTERM (обычное дело при
	// docker stop/пересоздании через Compose) тогда убивает процесс мгновенно
	// и обрывает текущий прогон ревью, даже не дав graceful shutdown начаться
	// толком. Регистрация здесь остаётся активной до конца жизни процесса,
	// поэтому любые последующие SIGTERM/SIGINT продолжают уходить в канал,
	// а не в дефолтный обработчик ОС.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)

	select {
	case <-sigCh:
		logger.Info("shutdown signal received")
	case err := <-serverErr:
		logger.Error("http server failed", "error", err.Error())
	}

	close(stopReconcile)

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		logger.Error("http server shutdown error", "error", err.Error())
	}

	if genQueue != nil {
		// Параллельно с очередью ревью: обе ждут свои прогоны.
		done := make(chan struct{})
		go func() {
			genQueue.Shutdown(cfg.Gen.Timeout)
			close(done)
		}()
		q.Shutdown(cfg.ReviewTimeout)
		<-done
	} else {
		q.Shutdown(cfg.ReviewTimeout)
	}

	return nil
}

func genWorkdir(cfg *config.Config) string {
	if !cfg.Gen.Enabled {
		return ""
	}
	return cfg.Gen.Workdir
}

// startGeneration поднимает очередь генерации платёжных методов, если задан
// GEN_LIST_ID; иначе возвращает nil.
func startGeneration(cfg *config.Config, cuClient *clickup.Client, st *store.Store, notifier *slack.Notifier, logger *slog.Logger) (*generate.Queue, error) {
	if !cfg.Gen.Enabled {
		logger.Info("generation pipeline disabled (GEN_LIST_ID is empty)")
		return nil, nil
	}
	loc, err := time.LoadLocation(cfg.Gen.Timezone)
	if err != nil {
		return nil, fmt.Errorf("GEN_TZ: %w", err)
	}
	window, err := schedule.Parse(cfg.Gen.Window, loc)
	if err != nil {
		return nil, fmt.Errorf("GEN_WINDOW: %w", err)
	}
	gq := generate.New(generate.Deps{
		ClickUp: cuClient,
		Store:   st,
		Slack:   notifier,
		Generator: &generate.PHPRunner{
			PHPBinary: cfg.Gen.PHPBinary,
			Workdir:   cfg.Gen.Workdir,
			ResultDir: cfg.Gen.ResultDir,
			ExtraArgs: cfg.Gen.ExtraArgs,
		},
		Cfg:    cfg,
		Window: window,
		Logger: logger,
	})
	gq.Start()
	logger.Info("generation pipeline enabled", "list_id", cfg.Gen.ListID, "tag", cfg.Gen.TriggerTag,
		"status", cfg.Gen.StatusTrigger, "window", window.String(), "timeout", cfg.Gen.Timeout.String(), "workdir", cfg.Gen.Workdir)
	return gq, nil
}

// scanAndSubmitGeneration — сверка списка генерации: задачи с тегом
// GEN_TRIGGER_TAG в колонке GEN_STATUS_TRIGGER. Вне окна не сканирует —
// задачи всё равно не стартуют, а лишние запросы к ClickUp не нужны.
func scanAndSubmitGeneration(ctx context.Context, cfg *config.Config, cuClient *clickup.Client, gq *generate.Queue) ([]string, error) {
	if !gq.InWindow() {
		return nil, nil
	}
	scanCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	tasks, err := cuClient.ListTasksByTagAndStatus(scanCtx, cfg.Gen.ListID, cfg.Gen.TriggerTag, cfg.Gen.StatusTrigger)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(tasks))
	for _, t := range tasks {
		gq.Submit(t.ID)
		ids = append(ids, t.ID)
	}
	return ids, nil
}

// generationTrigger реализует httpapi.GenerationControl.
type generationTrigger struct {
	cfg      *config.Config
	cuClient *clickup.Client
	queue    *generate.Queue
}

func (g *generationTrigger) RunNow(ctx context.Context, taskID string) ([]string, error) {
	if taskID != "" {
		g.queue.SubmitManual(taskID)
		return []string{taskID}, nil
	}
	return scanAndSubmitGeneration(ctx, g.cfg, g.cuClient, g.queue)
}

func (g *generationTrigger) RequestCancel(taskID string) bool {
	return g.queue.RequestCancel(taskID)
}

func (g *generationTrigger) Status() httpapi.GenerationStatus {
	return httpapi.GenerationStatus{
		InWindow: g.queue.InWindow(),
		Active:   g.queue.Active(),
		Pending:  g.queue.Pending(),
	}
}

// runReconcileLoop — сверка (Требование 1.2): раз в ReconcileInterval
// запрашивает задачи списка с нужным тегом и статусом и ставит в очередь
// всё, что ещё не обрабатывалось. Закрывает класс проблем с потерянными
// вебхуками.
func runReconcileLoop(cfg *config.Config, cuClient *clickup.Client, q *queue.Queue, gq *generate.Queue, logger *slog.Logger, stop <-chan struct{}) {
	logger.Info("reconcile loop entered")
	ticker := time.NewTicker(cfg.ReconcileInterval)
	defer ticker.Stop()

	reconcileAll := func() {
		reconcileOnce(cfg, cuClient, q, logger)
		if gq != nil {
			if _, err := scanAndSubmitGeneration(context.Background(), cfg, cuClient, gq); err != nil {
				logger.Error("reconcile: failed to list generation tasks", "error", err.Error())
			}
		}
	}
	reconcileAll()

	for {
		select {
		case <-ticker.C:
			reconcileAll()
		case <-stop:
			return
		}
	}
}

func reconcileOnce(cfg *config.Config, cuClient *clickup.Client, q *queue.Queue, logger *slog.Logger) {
	logger.Info("reconcile: scan started")
	if _, err := scanAndSubmit(context.Background(), cfg, cuClient, q); err != nil {
		logger.Error("reconcile: failed to list tasks", "error", err.Error())
		return
	}
}

// scanAndSubmit запрашивает задачи списка с нужным тегом и статусом и
// ставит в очередь всё, что ещё не обрабатывалось. Используется и сверкой,
// и ручным запуском через POST /api/run без task_id — это и есть та самая
// «одна функция постановки в очередь», в которую ведут оба источника.
func scanAndSubmit(ctx context.Context, cfg *config.Config, cuClient *clickup.Client, q *queue.Queue) ([]string, error) {
	scanCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	tasks, err := cuClient.ListTasksByTagAndStatus(scanCtx, cfg.CUListID, cfg.TriggerTag, cfg.StatusTrigger)
	if err != nil {
		return nil, err
	}

	if len(tasks) == 0 {
		slog.Info("сверка: подходящих задач не найдено", "list_id", cfg.CUListID, "tag", cfg.TriggerTag, "status", cfg.StatusTrigger)
		return nil, nil
	}

	ids := make([]string, 0, len(tasks))
	for _, t := range tasks {
		q.Submit(t.ID)
		ids = append(ids, t.ID)
	}
	return ids, nil
}

// applyStoredModelEffort применяет модель/effort, сохранённые через
// PUT /api/config/model в предыдущем запуске сервиса (см. store.SetSetting),
// поверх значений из .env — БД приоритетнее, потому что она новее (веб-
// интерфейс мог поменять модель уже после того, как .env был прочитан в
// прошлый раз). Если в БД ничего не сохранено — значения из .env остаются
// как есть (уже применены через review.NewRunner).
func applyStoredModelEffort(ctx context.Context, st *store.Store, runner *review.Runner, logger *slog.Logger) {
	model, effort := runner.ModelEffort()
	if v, ok, err := st.GetSetting(ctx, httpapi.SettingClaudeModel); err != nil {
		logger.Error("failed to load stored claude_model setting", "error", err.Error())
	} else if ok {
		model = v
	}
	if v, ok, err := st.GetSetting(ctx, httpapi.SettingClaudeEffort); err != nil {
		logger.Error("failed to load stored claude_effort setting", "error", err.Error())
	} else if ok {
		effort = v
	}
	runner.SetModelEffort(model, effort)
	logger.Info("claude model/effort in effect", "model", model, "effort", effort)
}

// manualRunner реализует httpapi.ManualRunner: ручной запуск конкретной
// задачи (если передан task_id) или немедленное пересканирование доски
// (та же логика, что и у сверки).
type manualRunner struct {
	cfg      *config.Config
	cuClient *clickup.Client
	queue    *queue.Queue
	logger   *slog.Logger
}

func (m *manualRunner) RunNow(ctx context.Context, taskID, model, effort string) ([]string, error) {
	if taskID != "" {
		// model/effort — переопределение только на этот прогон (см.
		// Требование «выбрать модель для текущей задачи»); для массового
		// пересканирования ниже это не имеет смысла и игнорируется.
		//
		// SkipEligibility: true — явный ручной запуск конкретного task_id
		// не обязан ждать тега TRIGGER_TAG на карточке (в отличие от
		// вебхука и сверки, см. scanAndSubmit) — иначе, например, кнопка
		// «Запустить проверку» для задач без тега в дашборде («Остальные
		// задачи в колонке-триггере без тега») молча ничего не делала бы:
		// processTask отбрасывал бы прогон на проверке тега, а HTTP-ответ
		// всё равно уходил бы 202 (Submit ставит в буфер, не дожидаясь
		// результата обработки).
		m.queue.SubmitWithOptions(taskID, queue.RunOptions{Model: model, Effort: effort, SkipEligibility: true})
		return []string{taskID}, nil
	}
	ids, err := scanAndSubmit(ctx, m.cfg, m.cuClient, m.queue)
	if err != nil {
		return nil, err
	}
	return ids, nil
}

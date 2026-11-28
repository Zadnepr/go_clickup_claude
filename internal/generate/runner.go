package generate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Статусы итога генератора (поле status JSON-итога, см. README
// PaymentsMethods, «Итог для автоматического запуска»).
const (
	StatusOK           = "ok"
	StatusRejected     = "rejected"
	StatusBlocked      = "blocked"
	StatusInvalidInput = "invalid_input"
	StatusUsageLimit   = "usage_limit"
	StatusError        = "error"
)

// Коды выхода генератора — запасной источник статуса, если JSON итога нет.
var exitCodeStatus = map[int]string{
	0:  StatusOK,
	3:  StatusRejected,
	4:  StatusBlocked,
	65: StatusInvalidInput,
	75: StatusUsageLimit,
}

// outputTailSize — сколько последних байт вывода PHP держать в памяти для
// комментария/Slack; полный вывод — в лог-файле прогона.
const outputTailSize = 16 << 10

// hiddenEnv — переменные сервиса, которые PHP-процессу не нужны. Токены
// claude/ClickUp генератору нужны и остаются; от агентов их скрывает сам
// генератор (--unattended).
var hiddenEnv = []string{"SLACK_WEBHOOK_URL", "CU_WEBHOOK_SECRET"}

// Request — один запуск генератора.
type Request struct {
	Input Input
	RunID int64
}

// Result — итог запуска генератора.
type Result struct {
	Status   string   `json:"status"`
	Method   string   `json:"method"`
	Task     string   `json:"task"`
	Branches []string `json:"branches"`
	Error    string   `json:"error"`
	Calls    int      `json:"calls"`
	CostUSD  float64  `json:"cost_usd"`
	ExitCode int      `json:"exit_code"`
	// FromFile — статус взят из JSON итога, а не выведен из кода выхода.
	FromFile   bool          `json:"from_file"`
	LogPath    string        `json:"log_path"`
	OutputTail string        `json:"output_tail"`
	Duration   time.Duration `json:"duration"`
}

// Generator запускает генератор. error — только если процесс не удалось
// запустить или он был прерван (таймаут/отмена); любой завершившийся сам
// процесс даёт Result со статусом.
type Generator interface {
	Generate(ctx context.Context, req Request) (Result, error)
}

// PHPRunner запускает `php yii payment-generator/generate` в рабочей
// директории приложения panels.
type PHPRunner struct {
	PHPBinary string
	Workdir   string
	ResultDir string
	ExtraArgs []string
	// KillGrace — сколько ждать после SIGTERM группе процессов (php и
	// запущенные им claude), прежде чем добить её SIGKILL.
	KillGrace time.Duration
}

// Args возвращает аргументы командной строки генератора (без бинарника).
func (r *PHPRunner) Args(in Input, resultFile string) []string {
	args := []string{
		"yii", "payment-generator/generate",
		in.Method, in.DocsURL, in.Currencies,
		"--task=" + in.TaskNumber,
		"--unattended",
		"--result-file=" + resultFile,
		"--interactive=0",
	}
	return append(args, r.ExtraArgs...)
}

// Generate запускает генератор и ждёт его завершения.
func (r *PHPRunner) Generate(ctx context.Context, req Request) (Result, error) {
	if err := os.MkdirAll(r.ResultDir, 0o755); err != nil {
		return Result{}, fmt.Errorf("create result dir: %w", err)
	}
	base := fmt.Sprintf("%s-run%d", req.Input.TaskNumber, req.RunID)
	resultFile := filepath.Join(r.ResultDir, base+".json")
	logPath := filepath.Join(r.ResultDir, base+".log")
	// Итог прошлой попытки того же прогона не должен выдать себя за новый.
	_ = os.Remove(resultFile)

	logFile, err := os.Create(logPath)
	if err != nil {
		return Result{}, fmt.Errorf("create log file: %w", err)
	}
	defer logFile.Close()

	tail := &tailBuffer{max: outputTailSize}
	out := io.MultiWriter(logFile, tail)

	cmd := exec.CommandContext(ctx, r.PHPBinary, r.Args(req.Input, resultFile)...)
	cmd.Dir = r.Workdir
	cmd.Env = filterEnv(os.Environ(), hiddenEnv)
	cmd.Stdout = out
	cmd.Stderr = out
	// Своя группа процессов: при таймауте/отмене нужно остановить не только
	// php, но и запущенные им процессы claude.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	}
	grace := r.KillGrace
	if grace <= 0 {
		grace = 30 * time.Second
	}
	cmd.WaitDelay = grace

	started := time.Now()
	if err := cmd.Start(); err != nil {
		return Result{LogPath: logPath}, fmt.Errorf("start %s: %w", r.PHPBinary, err)
	}
	pgid := cmd.Process.Pid
	waitErr := cmd.Wait()
	// Добиваем всё, что осталось в группе (например, claude, переживший php).
	_ = syscall.Kill(-pgid, syscall.SIGKILL)

	res := Result{
		LogPath:    logPath,
		OutputTail: tail.String(),
		Duration:   time.Since(started),
		ExitCode:   cmd.ProcessState.ExitCode(),
	}

	if ctxErr := ctx.Err(); ctxErr != nil {
		return res, fmt.Errorf("генератор прерван: %w", ctxErr)
	}
	var exitErr *exec.ExitError
	if waitErr != nil && !errors.As(waitErr, &exitErr) {
		return res, fmt.Errorf("wait %s: %w", r.PHPBinary, waitErr)
	}

	if fileRes, ok := readResultFile(resultFile); ok {
		fileRes.LogPath, fileRes.OutputTail, fileRes.Duration, fileRes.ExitCode = res.LogPath, res.OutputTail, res.Duration, res.ExitCode
		fileRes.FromFile = true
		if fileRes.Status == "" {
			fileRes.Status = statusFromExitCode(res.ExitCode)
		}
		return fileRes, nil
	}

	res.Status = statusFromExitCode(res.ExitCode)
	return res, nil
}

func statusFromExitCode(code int) string {
	if s, ok := exitCodeStatus[code]; ok {
		return s
	}
	return StatusError
}

// resultFileJSON — формат --result-file генератора.
type resultFileJSON struct {
	Status   string   `json:"status"`
	Method   string   `json:"method"`
	Task     string   `json:"task"`
	Branches []string `json:"branches"`
	Error    string   `json:"error"`
	Metrics  struct {
		Calls        int     `json:"calls"`
		TotalCostUSD float64 `json:"total_cost_usd"`
	} `json:"metrics"`
}

func readResultFile(path string) (Result, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Result{}, false
	}
	var parsed resultFileJSON
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return Result{}, false
	}
	return Result{
		Status:   parsed.Status,
		Method:   parsed.Method,
		Task:     parsed.Task,
		Branches: parsed.Branches,
		Error:    parsed.Error,
		Calls:    parsed.Metrics.Calls,
		CostUSD:  parsed.Metrics.TotalCostUSD,
	}, true
}

func filterEnv(env, hidden []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		skip := false
		for _, h := range hidden {
			if name == h {
				skip = true
				break
			}
		}
		if !skip {
			out = append(out, kv)
		}
	}
	return out
}

// tailBuffer хранит последние max байт записанного.
type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.max; over > 0 {
		t.buf = append([]byte(nil), t.buf[over:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

package httpapi

import (
	"encoding/json"
	"net/http"
	"strings"
)

// newGenerationStatusHandler обрабатывает GET /api/generate — открыто ли
// окно генерации, что выполняется и что ждёт воркера.
func newGenerationStatusHandler(deps Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(deps.Generation.Status())
	}
}

// newGenerationRunHandler обрабатывает POST /api/generate: с task_id —
// запуск генерации конкретной задачи сразу, без окна и тега (проверяется
// только список GEN_LIST_ID); без тела — пересканирование списка (задачи
// стартуют только в окне).
func newGenerationRunHandler(deps Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			TaskID string `json:"task_id"`
		}
		if r.ContentLength != 0 {
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, "invalid JSON body", http.StatusBadRequest)
				return
			}
		}
		submitted, err := deps.Generation.RunNow(r.Context(), strings.TrimSpace(req.TaskID))
		if err != nil {
			deps.Logger.Error("manual generation run failed", "task_id", req.TaskID, "error", err.Error())
			http.Error(w, "manual generation run failed: "+err.Error(), http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		json.NewEncoder(w).Encode(map[string]any{"submitted": submitted})
	}
}

// newGenerationCancelHandler обрабатывает POST /api/generate/{task_id}/cancel
// — прерывает идущую генерацию (SIGTERM группе процессов php/claude).
func newGenerationCancelHandler(deps Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		taskID := r.PathValue("task_id")
		if !deps.Generation.RequestCancel(taskID) {
			http.Error(w, "generation for this task is not running", http.StatusConflict)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"task_id": taskID, "accepted": true})
	}
}

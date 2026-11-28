package slack

import (
	"fmt"
	"strings"
	"time"
)

// GenerationNotification — итог одного прогона генерации платёжного метода.
type GenerationNotification struct {
	TaskName string
	TaskURL  string
	Status   string // ok | rejected | blocked | invalid_input | error
	ToStatus string
	Branches []string
	CostUSD  float64
	Duration time.Duration
	Error    string
}

// BuildGenerationStartedMessage — генерация взята в работу.
func BuildGenerationStartedMessage(taskName, taskURL string) (text string, blocks []Block) {
	text = fmt.Sprintf("🛠️ Генерация метода начата: %s — %s", taskName, taskURL)
	blocks = []Block{
		Header("🛠️ Генерация метода начата"),
		Section(fmt.Sprintf("*Задача:* <%s|%s>", taskURL, taskName)),
	}
	return text, blocks
}

// BuildGenerationResultMessage — итог генерации.
func BuildGenerationResultMessage(n GenerationNotification) (text string, blocks []Block) {
	emoji, label := generationPresentation(n.Status)
	text = fmt.Sprintf("%s Генерация: %s — %s — %s", emoji, label, n.TaskName, n.TaskURL)

	lines := fmt.Sprintf("*Задача:* <%s|%s>\n*Итог:* %s %s", n.TaskURL, n.TaskName, emoji, label)
	if n.ToStatus != "" {
		lines += fmt.Sprintf("\n*Колонка:* `%s`", n.ToStatus)
	}
	if len(n.Branches) > 0 {
		lines += "\n*Ветки:* `" + strings.Join(n.Branches, "`, `") + "`"
	}
	if n.CostUSD > 0 {
		lines += fmt.Sprintf("\n*Стоимость:* $%.2f", n.CostUSD)
	}
	if n.Duration > 0 {
		lines += fmt.Sprintf("\n*Длительность:* %s", n.Duration.Round(time.Second))
	}
	if n.Error != "" {
		errText := n.Error
		if r := []rune(errText); len(r) > 1500 {
			errText = string(r[:1500]) + "…"
		}
		lines += "\n*Причина:* " + errText
	}

	blocks = []Block{
		Header(fmt.Sprintf("%s Генерация метода: %s", emoji, label)),
		Section(lines),
	}
	return text, blocks
}

func generationPresentation(status string) (emoji, label string) {
	switch status {
	case "ok":
		return "✅", "ветки опубликованы"
	case "rejected":
		return "❌", "класс не принят reviewer'ом"
	case "blocked":
		return "⛔", "документация не подходит"
	case "invalid_input":
		return "✍️", "некорректные входные данные"
	case "error":
		return "🔥", "сбой генератора"
	default:
		return "❔", status
	}
}

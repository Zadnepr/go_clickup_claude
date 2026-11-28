// Package generate — ночная генерация платёжных методов: Go берёт задачу из
// списка ClickUp и в окне нерабочего времени запускает в том же контейнере
// `php yii payment-generator/generate ... --unattended --result-file=...`
// (репозиторий PaymentsMethods). Содержательную работу (researcher, coder,
// reviewer, миграции, публикация веток, логи в задаче) делает PHP — Go
// отвечает за очередь, окно, статусы карточки, Slack и учёт прогонов.
package generate

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/Zadnepr/go_clickup_claude/internal/clickup"
	"github.com/Zadnepr/go_clickup_claude/internal/config"
)

// Input — аргументы генератора, собранные из карточки задачи.
type Input struct {
	Method     string `json:"method"`
	DocsURL    string `json:"docs_url"`
	Currencies string `json:"currencies"`
	TaskNumber string `json:"task_number"`
}

// InputError — карточка задачи не содержит корректных входных данных.
// Problems — человекочитаемый список того, что исправить; уходит
// комментарием в задачу.
type InputError struct {
	Problems []string
}

func (e *InputError) Error() string {
	return "некорректные входные данные: " + strings.Join(e.Problems, "; ")
}

var (
	methodNamePattern = regexp.MustCompile(`^[A-Z][A-Za-z0-9]*$`)
	// taskNumberPattern — формат, который принимает генератор (--task),
	// см. ClickupTaskAttachmentService::isValidTaskNumber в PaymentsMethods.
	taskNumberPattern = regexp.MustCompile(`^[A-Z][A-Z0-9]*-\d+$`)
)

// ResolveInput достаёт метод, ссылку на документацию и валюты из custom
// fields задачи (имена полей — GEN_FIELD_*) и проверяет их так же строго,
// как генератор: дешевле отказать до запуска, чем после скачивания
// документации.
func ResolveInput(task *clickup.Task, cfg config.GenConfig) (Input, error) {
	in := Input{
		Method:     strings.TrimSpace(task.TextField(cfg.FieldMethod)),
		DocsURL:    strings.TrimSpace(task.TextField(cfg.FieldDocsURL)),
		Currencies: strings.TrimSpace(task.TextField(cfg.FieldCurrencies)),
		TaskNumber: strings.TrimSpace(task.CustomID),
	}

	var problems []string
	switch {
	case in.Method == "":
		problems = append(problems, fmt.Sprintf("не заполнено поле «%s» (имя класса метода, например CrystalPay)", cfg.FieldMethod))
	case !methodNamePattern.MatchString(in.Method):
		problems = append(problems, fmt.Sprintf("поле «%s» = %q: нужно имя класса латиницей с заглавной буквы, без пробелов", cfg.FieldMethod, in.Method))
	}

	if in.DocsURL == "" {
		problems = append(problems, fmt.Sprintf("не заполнено поле «%s» (ссылка на документацию API)", cfg.FieldDocsURL))
	} else if u, err := url.Parse(in.DocsURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		problems = append(problems, fmt.Sprintf("поле «%s» = %q: нужна ссылка http(s)", cfg.FieldDocsURL, in.DocsURL))
	}

	if in.Currencies == "" {
		problems = append(problems, fmt.Sprintf("не заполнено поле «%s» (JSON, например {\"USD\":[\"EUR\"]})", cfg.FieldCurrencies))
	} else if !validCurrencies(in.Currencies) {
		problems = append(problems, fmt.Sprintf("поле «%s» = %s: нужен JSON вида {\"USD\":[\"EUR\"]} или [{\"USD\":[]},{\"PEN\":[\"USD\"]}]", cfg.FieldCurrencies, in.Currencies))
	}

	if !taskNumberPattern.MatchString(in.TaskNumber) {
		problems = append(problems, fmt.Sprintf("у задачи нет номера вида PNL-1234 (custom id = %q) — генератору некуда публиковать ветки", in.TaskNumber))
	}

	if len(problems) > 0 {
		return in, &InputError{Problems: problems}
	}
	return in, nil
}

// validCurrencies — грубая проверка формы JSON валют; точную проверку
// (коды валют и т.п.) делает генератор (MethodCurrencies::fromJson).
func validCurrencies(s string) bool {
	var obj map[string][]string
	if json.Unmarshal([]byte(s), &obj) == nil {
		return len(obj) > 0
	}
	var list []map[string][]string
	if json.Unmarshal([]byte(s), &list) == nil {
		if len(list) == 0 {
			return false
		}
		for _, m := range list {
			if len(m) == 0 {
				return false
			}
		}
		return true
	}
	return false
}

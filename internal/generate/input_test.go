package generate

import (
	"errors"
	"strings"
	"testing"

	"github.com/Zadnepr/go_clickup_claude/internal/clickup"
	"github.com/Zadnepr/go_clickup_claude/internal/config"
)

func genCfg() config.GenConfig {
	return config.GenConfig{
		FieldMethod:     "Payment Name",
		FieldDocsURL:    "Documentation",
		FieldCurrencies: "Currency",
	}
}

func taskWithFields(customID string, fields map[string]string) *clickup.Task {
	return &clickup.Task{ID: "abc", CustomID: customID, TextFields: fields}
}

func TestResolveInputOK(t *testing.T) {
	for _, cur := range []string{`{"USD":["EUR","GBP"]}`, `[{"USD":[]},{"PEN":["USD"]}]`} {
		in, err := ResolveInput(taskWithFields("PNL-1234", map[string]string{
			"payment name":    "CrystalPay",
			"documentation": "https://docs.crystalpay.io/",
			"currency":        cur,
		}), genCfg())
		if err != nil {
			t.Fatalf("unexpected error for %s: %v", cur, err)
		}
		if in.Method != "CrystalPay" || in.TaskNumber != "PNL-1234" || in.Currencies != cur {
			t.Errorf("unexpected input: %+v", in)
		}
	}
}

func TestResolveInputCollectsAllProblems(t *testing.T) {
	_, err := ResolveInput(taskWithFields("", map[string]string{
		"payment name":    "crystal pay",
		"documentation": "ftp://x",
		"currency":        `{"USD":"EUR"}`,
	}), genCfg())
	var inputErr *InputError
	if !errors.As(err, &inputErr) {
		t.Fatalf("expected InputError, got %v", err)
	}
	if len(inputErr.Problems) != 4 {
		t.Fatalf("expected 4 problems, got %d: %s", len(inputErr.Problems), strings.Join(inputErr.Problems, "\n"))
	}
}

func TestResolveInputMissingFields(t *testing.T) {
	_, err := ResolveInput(taskWithFields("PNL-1", nil), genCfg())
	var inputErr *InputError
	if !errors.As(err, &inputErr) || len(inputErr.Problems) != 3 {
		t.Fatalf("expected 3 missing-field problems, got %v", err)
	}
	if !strings.Contains(inputErr.Problems[0], "Payment Name") {
		t.Errorf("problem must name the field: %s", inputErr.Problems[0])
	}
}

package generate

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakePHP пишет исполняемый скрипт, который подменяет php: body получает
// путь к файлу итога в $RESULT.
func fakePHP(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "php")
	script := `#!/bin/sh
RESULT=""
for a in "$@"; do
  case "$a" in --result-file=*) RESULT="${a#--result-file=}";; esac
done
echo "args: $*"
` + body + "\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func testInput() Input {
	return Input{Method: "CrystalPay", DocsURL: "https://docs.example/", Currencies: `{"USD":["EUR"]}`, TaskNumber: "PNL-1234"}
}

func TestPHPRunnerReadsResultFile(t *testing.T) {
	php := fakePHP(t, `cat > "$RESULT" <<'JSON'
{"status":"ok","method":"CrystalPay","task":"PNL-1234","branches":["PNL-1234-crystalpay-constant","PNL-1234-crystalpay-method"],"error":"","metrics":{"calls":7,"total_cost_usd":3.41}}
JSON
exit 0`)
	r := &PHPRunner{PHPBinary: php, Workdir: t.TempDir(), ResultDir: t.TempDir(), ExtraArgs: []string{"--effort=high"}}

	res, err := r.Generate(context.Background(), Request{Input: testInput(), RunID: 5})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusOK || !res.FromFile || len(res.Branches) != 2 || res.CostUSD != 3.41 || res.Calls != 7 {
		t.Fatalf("unexpected result: %+v", res)
	}
	for _, want := range []string{"payment-generator/generate CrystalPay https://docs.example/", "--task=PNL-1234", "--unattended", "--effort=high"} {
		if !strings.Contains(res.OutputTail, want) {
			t.Errorf("args must contain %q, output: %s", want, res.OutputTail)
		}
	}
	if !strings.HasSuffix(res.LogPath, "PNL-1234-run5.log") {
		t.Errorf("unexpected log path %s", res.LogPath)
	}
}

func TestPHPRunnerFallsBackToExitCode(t *testing.T) {
	cases := map[int]string{3: StatusRejected, 4: StatusBlocked, 65: StatusInvalidInput, 75: StatusUsageLimit, 1: StatusError, 255: StatusError}
	for code, want := range cases {
		php := fakePHP(t, "echo boom >&2\nexit "+strconv.Itoa(code))
		r := &PHPRunner{PHPBinary: php, Workdir: t.TempDir(), ResultDir: t.TempDir()}
		res, err := r.Generate(context.Background(), Request{Input: testInput(), RunID: 1})
		if err != nil {
			t.Fatalf("code %d: unexpected error %v", code, err)
		}
		if res.Status != want || res.ExitCode != code || res.FromFile {
			t.Errorf("code %d: got %+v, want status %s", code, res, want)
		}
		if !strings.Contains(res.OutputTail, "boom") {
			t.Errorf("stderr must be captured, got %q", res.OutputTail)
		}
	}
}

func TestPHPRunnerKillsProcessGroupOnTimeout(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "child-survived")
	// Дочерний процесс (как claude, запущенный php) должен умереть вместе с php.
	php := fakePHP(t, `(sleep 3; touch `+marker+`) &
sleep 30`)
	r := &PHPRunner{PHPBinary: php, Workdir: t.TempDir(), ResultDir: t.TempDir(), KillGrace: time.Second}

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err := r.Generate(ctx, Request{Input: testInput(), RunID: 1})
	if err == nil {
		t.Fatal("expected error on timeout")
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("generator was not stopped in time: %s", elapsed)
	}
	time.Sleep(3500 * time.Millisecond)
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("child process survived the timeout")
	}
}

func TestPHPRunnerIgnoresStaleResultFile(t *testing.T) {
	dir := t.TempDir()
	stale := filepath.Join(dir, "PNL-1234-run9.json")
	if err := os.WriteFile(stale, []byte(`{"status":"ok"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	php := fakePHP(t, "exit 4")
	r := &PHPRunner{PHPBinary: php, Workdir: t.TempDir(), ResultDir: dir}
	res, err := r.Generate(context.Background(), Request{Input: testInput(), RunID: 9})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusBlocked {
		t.Fatalf("stale result file must not be used, got %+v", res)
	}
}

func TestFilterEnv(t *testing.T) {
	got := filterEnv([]string{"A=1", "SLACK_WEBHOOK_URL=x", "CU_API_TOKEN=t", "CU_WEBHOOK_SECRET=s"}, hiddenEnv)
	if strings.Join(got, ",") != "A=1,CU_API_TOKEN=t" {
		t.Fatalf("unexpected env: %v", got)
	}
}

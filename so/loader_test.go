package so

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLoadMissingLibrary — понятная ошибка вместо паники.
func TestLoadMissingLibrary(t *testing.T) {
	_, err := Load("./does-not-exist.so")
	if err == nil {
		t.Fatal("ожидалась ошибка для несуществующего файла")
	}
	if !strings.Contains(err.Error(), "does-not-exist.so") {
		t.Fatalf("в ошибке нет пути: %v", err)
	}
}

// TestLoadNotALibrary — обычный файл не загружается как библиотека.
func TestLoadNotALibrary(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "fake.so")
	if err := os.WriteFile(path, []byte("не ELF"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := Load(path); err == nil {
		t.Fatal("ожидалась ошибка dlopen для не-ELF файла")
	}
}

// TestNilHandleIsSafe — методы на нулевом Handle не паникуют.
//
// Обёртка отдаётся наружу, и вызывающий код может забыть проверить ошибку
// Load. Паника в чужом приложении из-за nil-хендла — недопустимое поведение.
func TestNilHandleIsSafe(t *testing.T) {
	var h *Handle

	if got := h.Path(); got != "" {
		t.Fatalf("Path=%q", got)
	}
	if got := h.Version(); got != "" {
		t.Fatalf("Version=%q", got)
	}
	if got := h.WorkerBinaryPath(); got != "" {
		t.Fatalf("WorkerBinaryPath=%q", got)
	}
	if err := h.SetWorkerBinaryPath("x"); !errors.Is(err, ErrNotLoaded) {
		t.Fatalf("SetWorkerBinaryPath: %v", err)
	}
	if _, err := h.NewPool(PoolConfig{}); !errors.Is(err, ErrNotLoaded) {
		t.Fatalf("NewPool: %v", err)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := h.String(); got == "" {
		t.Fatal("String пустой")
	}
}

// TestClosedPoolIsNoop — закрытие и Stats на закрытом пуле безопасны.
func TestClosedPoolIsNoop(t *testing.T) {
	p := &Pool{}
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := p.Stats(); got.Started != 0 || got.Recycled != 0 {
		t.Fatalf("Stats=%+v", got)
	}
	if _, err := p.Get(context.Background()); !errors.Is(err, ErrNotLoaded) {
		t.Fatalf("Get: %v", err)
	}
	if _, err := p.Execute(context.Background(), Request{Script: "/a.php"}); !errors.Is(err, ErrNotLoaded) {
		t.Fatalf("Execute: %v", err)
	}
}

// TestWorkerReleasedTwice — повторный Run после Release даёт ошибку, а не гонку.
func TestWorkerReleasedTwice(t *testing.T) {
	w := &Worker{p: &Pool{h: &Handle{}}}
	w.Release()

	if _, err := w.Run(context.Background(), Request{Script: "/a.php"}); err == nil {
		t.Fatal("Run после Release должен возвращать ошибку")
	}
	if w.Requests() != 0 {
		t.Fatalf("Requests=%d после Release-прежде-чем-Run", w.Requests())
	}
}

// TestWorkerNilSafe — методы на nil-воркере безопасны.
func TestWorkerNilSafe(t *testing.T) {
	var w *Worker
	w.Release()
	w.Kill()
	if w.Requests() != 0 {
		t.Fatal("Requests на nil должен быть 0")
	}
	if _, err := w.Run(context.Background(), Request{Script: "/a.php"}); !errors.Is(err, ErrNotLoaded) {
		t.Fatalf("Run на nil: %v", err)
	}
}

// TestExecuteCancelledContext — отменённый контекст не доходит до .so.
func TestExecuteCancelledContext(t *testing.T) {
	p := &Pool{h: &Handle{}, id: 1}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := p.Get(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Get с отменённым контекстом: %v", err)
	}
	if _, err := p.Execute(ctx, Request{Script: "/a.php"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Execute с отменённым контекстом: %v", err)
	}
}

// TestLoadSoMissingFile — синоним LoadSo ведёт себя как Load.
func TestLoadSoMissingFile(t *testing.T) {
	if _, err := LoadSo("./nope.so"); err == nil {
		t.Fatal("ожидалась ошибка для несуществующего файла")
	}
}

// TestDetectWorkerIsSafeOnNil — detectWorker не паникует на пустом хендле.
//
// Метод вызывается из LoadSo до того, как известно что-либо о раскладке,
// и не должен ронять приложение, если рядом ничего нет.
func TestDetectWorkerIsSafeOnNil(t *testing.T) {
	var h *Handle
	h.detectWorker()

	h2 := &Handle{path: "/nonexistent/projectA.so"}
	h2.detectWorker()
}

// TestRequestScriptRequired — пустой Script отсекается до вызова .so.
func TestRequestScriptRequired(t *testing.T) {
	w := &Worker{p: &Pool{h: &Handle{}, id: 1}}
	if _, err := w.Run(context.Background(), Request{}); err == nil {
		t.Fatal("ожидалась ошибка для пустого Script")
	}
}

// TestEnvelopeDecoding — протокол cg_call разбирается как ожидается.
func TestEnvelopeDecoding(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		wantOK  bool
		wantErr string
	}{
		{
			name:   "успех с результатом",
			raw:    `{"ok":true,"result":"0.1.0"}`,
			wantOK: true,
		},
		{
			name:    "ошибка операции",
			raw:     `{"ok":false,"error":"unknown operation \"nope\""}`,
			wantErr: "unknown operation",
		},
		{
			name:    "ошибка без текста",
			raw:     `{"ok":false}`,
			wantErr: "unknown error",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var e env
			if err := json.Unmarshal([]byte(tc.raw), &e); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if e.OK != tc.wantOK {
				t.Fatalf("ok=%v, ожидалось %v", e.OK, tc.wantOK)
			}
			if tc.wantErr != "" {
				msg := e.Error
				if msg == "" {
					msg = "unknown error"
				}
				if !strings.Contains(msg, tc.wantErr) {
					t.Fatalf("error=%q, ожидалась подстрока %q", msg, tc.wantErr)
				}
			}
		})
	}
}

// TestResponseJSONContract — JSON-теги обёртки совпадают с phpsapi.Response.
//
// Совпадение обязательно: .so сериализует phpsapi.Response, а обёртка
// разбирает свой Response. Расхождение в тегах не даёт ошибки — поля просто
// остаются нулевыми, что хуже падения.
func TestResponseJSONContract(t *testing.T) {
	// Форма, которую отдаёт .so (см. phpsapi.Response).
	raw := `{"body":"ok","headers":["X-Test: 1"],"status":201}`

	var resp Response
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Body != "ok" {
		t.Fatalf("Body=%q", resp.Body)
	}
	if resp.Status != 201 {
		t.Fatalf("Status=%d", resp.Status)
	}
	if len(resp.Headers) != 1 || resp.Headers[0] != "X-Test: 1" {
		t.Fatalf("Headers=%v", resp.Headers)
	}
}

// TestRequestJSONContract — Request сериализуется в форму, которую ждёт .so.
func TestRequestJSONContract(t *testing.T) {
	raw, err := json.Marshal(Request{
		Script: "/app/index.php",
		Server: map[string]string{"REQUEST_METHOD": "GET"},
		Get:    map[string]string{"a": "1"},
	})
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	for _, want := range []string{
		`"script":"/app/index.php"`,
		`"server":{"REQUEST_METHOD":"GET"}`,
		`"get":{"a":"1"}`,
	} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("в JSON нет %s: %s", want, raw)
		}
	}
	// Пустые поля не должны попадать в payload.
	if strings.Contains(string(raw), `"post"`) {
		t.Fatalf("пустой post попал в JSON: %s", raw)
	}
}

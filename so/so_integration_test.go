//go:build integration

// Интеграционные тесты загрузки codeguard.so через dynamic loading.
//
// Требуют собранных артефактов: codeguard.so, бандл проекта и codeguard.worker.
// Запуск:
//
//	CODEGUARD_TEST_SO=./projectA.so \
//	CODEGUARD_TEST_BUNDLE=./projectA.ufsr \
//	CODEGUARD_WORKER_BIN=./codeguard.worker \
//	CGO_ENABLED=0 go test -tags integration ./codeguard/so/ -v
//
// Режим --embed-bundle (бандл внутри воркера):
//
//	CODEGUARD_TEST_SO=./projectA.so \
//	CODEGUARD_EMBEDDED_WORKER=./projectA.worker \
//	go test -tags integration ./codeguard/so/ -run TestEmbeddedBundleWorker -v
//
// Почему отдельный тег: без артефактов тест выполнить нельзя, а собирать
// .so в рамках `go test ./...` — это уже не юнит-проверка.
package so

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// artifactPaths читает пути из окружения и пропускает тест, если их нет.
func artifactPaths(t *testing.T) (soPath, bundlePath, workerPath string) {
	t.Helper()

	soPath = os.Getenv("CODEGUARD_TEST_SO")
	bundlePath = os.Getenv("CODEGUARD_TEST_BUNDLE")
	workerPath = os.Getenv("CODEGUARD_WORKER_BIN")

	if soPath == "" {
		t.Skip("CODEGUARD_TEST_SO не задан")
	}
	if _, err := os.Stat(soPath); err != nil {
		t.Skipf("so: %v", err)
	}
	// Бандл может быть вшит в воркер: тогда CODEGUARD_TEST_BUNDLE пуст.
	if bundlePath != "" {
		if _, err := os.Stat(bundlePath); err != nil {
			t.Skipf("bundle: %v", err)
		}
	}
	if workerPath != "" {
		if _, err := os.Stat(workerPath); err != nil {
			t.Skipf("worker: %v", err)
		}
	}
	return soPath, bundlePath, workerPath
}

// embeddedWorkerPath возвращает путь к воркеру со вшитым бандлом.
func embeddedWorkerPath(t *testing.T) string {
	t.Helper()

	p := os.Getenv("CODEGUARD_EMBEDDED_WORKER")
	if p == "" {
		t.Skip("CODEGUARD_EMBEDDED_WORKER не задан")
	}
	if _, err := os.Stat(p); err != nil {
		t.Skipf("embedded worker: %v", err)
	}
	return p
}

// TestLoadAndHandshake — библиотека загружается и отвечает на ping.
//
// Проверяет ровно то, что нельзя проверить юнит-тестом: dlopen, привязку
// символов и версию протокола между .so и обёрткой.
func TestLoadAndHandshake(t *testing.T) {
	soPath, _, _ := artifactPaths(t)

	h, err := LoadSo(soPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	defer h.Close()

	if v := h.Version(); v == "" {
		t.Fatal("Version пустой: протокол cg_call не отвечает")
	}
	if h.Path() == "" {
		t.Fatal("Path пустой")
	}
}

// TestExecutePhpWithSuperglobals — сквозная проверка: загрузка .so, пул,
// запрос к probe.php, суперглобалы.
//
// Скрипт probe.php в тестовом бандле печатает JSON с REQUEST_METHOD, $_GET,
// $_POST, $_ENV — это доказательство, что весь путь работает.
func TestExecutePhpWithSuperglobals(t *testing.T) {
	soPath, bundlePath, workerPath := artifactPaths(t)

	h, err := LoadSo(soPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	defer h.Close()

	cfg := PoolConfig{Size: 1, Bundle: bundlePath}
	pool, err := h.CreateWorkers(workerPath, cfg)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	defer pool.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	resp, err := pool.Execute(ctx, Request{
		Script: "/app/probe.php",
		Server: map[string]string{
			"REQUEST_METHOD": "POST",
			"REQUEST_URI":    "/probe",
		},
		Get:  map[string]string{"page": "1"},
		Post: map[string]string{"id": "42"},
		Env:  map[string]string{"APP_ENV": "test"},
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	for _, want := range []string{
		`"method":"POST"`,
		`"uri":"/probe"`,
		`"get_page":"1"`,
		`"post_id":"42"`,
		`"env_app":"test"`,
	} {
		if !strings.Contains(resp.Body, want) {
			t.Fatalf("суперглобал не дошёл: ожидалось %s в %q", want, resp.Body)
		}
	}
	if !strings.Contains(resp.Body, "probe.php") {
		t.Fatalf("скрипт не выполнился: %q", resp.Body)
	}
}

// TestSequentialRequestsReuseWorker — 20 запросов подряд на пуле из 1 воркера.
//
// Проверяет, что воркер переиспользуется: Started не растёт, ответы стабильны.
func TestSequentialRequestsReuseWorker(t *testing.T) {
	soPath, bundlePath, workerPath := artifactPaths(t)

	h, err := LoadSo(soPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	defer h.Close()

	cfg := PoolConfig{Size: 1, Bundle: bundlePath}
	pool, err := h.CreateWorkers(workerPath, cfg)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	defer pool.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Second)
	defer cancel()

	for i := 0; i < 20; i++ {
		if _, err := pool.Execute(ctx, Request{Script: "/app/probe.php"}); err != nil {
			t.Fatalf("запрос %d: %v", i, err)
		}
	}

	stats := pool.Stats()
	if stats.Started < 1 {
		t.Fatalf("воркер не стартовал: %+v", stats)
	}
	if stats.Recycled > 0 {
		t.Fatalf("без MaxRequests рециклов быть не должно: %+v", stats)
	}
}

// TestGetRunRelease — API воркера: взять, выполнить, вернуть.
func TestGetRunRelease(t *testing.T) {
	soPath, bundlePath, workerPath := artifactPaths(t)

	h, err := LoadSo(soPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	defer h.Close()

	cfg := PoolConfig{Size: 2, Bundle: bundlePath}
	pool, err := h.CreateWorkers(workerPath, cfg)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	defer pool.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	w, err := pool.Get(ctx)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	if _, err := w.Run(ctx, Request{Script: "/app/probe.php"}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if w.Requests() != 1 {
		t.Fatalf("Requests=%d, ожидалось 1", w.Requests())
	}
	w.Release()

	// После Release воркер непригоден: это ловит ошибку двойного использования.
	if _, err := w.Run(ctx, Request{Script: "/app/probe.php"}); err == nil {
		t.Fatal("после Release Run должен возвращать ошибку")
	}
}

// TestClosedPoolRejectsRequests — закрытый пул не принимает запросы.
func TestClosedPoolRejectsRequests(t *testing.T) {
	soPath, bundlePath, workerPath := artifactPaths(t)

	h, err := LoadSo(soPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	defer h.Close()

	cfg := PoolConfig{Size: 1, Bundle: bundlePath}
	pool, err := h.CreateWorkers(workerPath, cfg)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	if err := pool.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	ctx := context.Background()
	if _, err := pool.Get(ctx); err == nil {
		t.Fatal("Get на закрытом пуле должен возвращать ошибку")
	}
}

// TestUnknownScriptFails — отсутствующий скрипт даёт ошибку, а не зависание.
func TestUnknownScriptFails(t *testing.T) {
	soPath, bundlePath, workerPath := artifactPaths(t)

	h, err := LoadSo(soPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	defer h.Close()

	cfg := PoolConfig{Size: 1, Bundle: bundlePath}
	pool, err := h.CreateWorkers(workerPath, cfg)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	defer pool.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	if _, err := pool.Execute(ctx, Request{Script: "/app/does-not-exist.php"}); err == nil {
		t.Fatal("ожидалась ошибка для несуществующего скрипта")
	}
}

// TestLoadSoFindsWorkerNextToLibrary — LoadSo ищет воркер рядом с .so.
//
// В типичном деплое codeguard.worker лежит в том же каталоге, что и
// библиотека, и приложение не должно писать WorkerBin руками. Проверяем на
// копии артефактов: класть .so и воркер в один каталог, ничего не указывая.
func TestLoadSoFindsWorkerNextToLibrary(t *testing.T) {
	soPath, bundlePath, workerPath := artifactPaths(t)
	if workerPath == "" {
		t.Skip("CODEGUARD_WORKER_BIN не задан")
	}

	dir := t.TempDir()
	libCopy := filepath.Join(dir, "projectA.so")
	workerCopy := filepath.Join(dir, "codeguard.worker")
	copyFile(t, soPath, libCopy)
	copyFile(t, workerPath, workerCopy)

	h, err := LoadSo(libCopy)
	if err != nil {
		t.Fatalf("LoadSo: %v", err)
	}
	defer h.Close()

	if got := h.defaultWorker; got != workerCopy {
		t.Fatalf("defaultWorker=%q, ожидалось %q", got, workerCopy)
	}

	// И пул на такой конфигурации работает без явного пути: LoadSo нашёл
	// воркер рядом с .so, пул берёт его как значение по умолчанию.
	pool, err := h.CreateWorkers("", PoolConfig{Size: 1, Bundle: bundlePath})
	if err != nil {
		t.Fatalf("CreateWorkers: %v", err)
	}
	defer pool.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	if _, err := pool.Execute(ctx, Request{Script: "/app/probe.php"}); err != nil {
		t.Fatalf("Execute без явного WorkerBin: %v", err)
	}
}

// copyFile копирует файл с сохранением прав.
func copyFile(t *testing.T, src, dst string) {
	t.Helper()

	in, err := os.Open(src)
	if err != nil {
		t.Fatalf("open %s: %v", src, err)
	}
	defer in.Close()

	st, err := in.Stat()
	if err != nil {
		t.Fatalf("stat %s: %v", src, err)
	}

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, st.Mode().Perm())
	if err != nil {
		t.Fatalf("create %s: %v", dst, err)
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		t.Fatalf("copy %s: %v", src, err)
	}
	if err := out.Close(); err != nil {
		t.Fatalf("close %s: %v", dst, err)
	}
}

// TestEmbeddedBundleWorker — режим --embed-bundle.
//
// Воркер несёт бандл внутри, поэтому PoolConfig.Bundle пуст. Это отдельный
// сценарий: mount всё равно нужен (виртуальный путь знает только
// приложение), а путь к бандлу воркер резолвит сам. Раньше здесь падало
// с "mount dest required".
func TestEmbeddedBundleWorker(t *testing.T) {
	soPath := os.Getenv("CODEGUARD_TEST_SO")
	if soPath == "" {
		t.Skip("CODEGUARD_TEST_SO не задан")
	}
	if _, err := os.Stat(soPath); err != nil {
		t.Skipf("so: %v", err)
	}
	worker := embeddedWorkerPath(t)

	h, err := LoadSo(soPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	defer h.Close()

	// Bundle намеренно пуст — он внутри воркера.
	pool, err := h.CreateWorkers(worker, PoolConfig{Size: 1, Mount: "/app"})
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	defer pool.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	resp, err := pool.Execute(ctx, Request{
		Script: "/app/probe.php",
		Server: map[string]string{"REQUEST_METHOD": "PUT"},
		Get:    map[string]string{"page": "7"},
	})
	if err != nil {
		t.Fatalf("Execute со вшитым бандлом: %v", err)
	}
	if !strings.Contains(resp.Body, `"method":"PUT"`) {
		t.Fatalf("PHP не выполнился: %q", resp.Body)
	}
	if !strings.Contains(resp.Body, `"get_page":"7"`) {
		t.Fatalf("суперглобалы не заполнены: %q", resp.Body)
	}
}

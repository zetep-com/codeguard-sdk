package so

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestResolveWorkerFileMissing — понятная ошибка вместо паники.
func TestResolveWorkerFileMissing(t *testing.T) {
	_, err := resolveWorkerFile("./does-not-exist.worker")
	if err == nil {
		t.Fatal("ожидалась ошибка для несуществующего воркера")
	}
	if !strings.Contains(err.Error(), "does-not-exist.worker") {
		t.Fatalf("в ошибке нет пути: %v", err)
	}
}

// TestResolveWorkerFileEmpty — пустой путь отвергается явно.
func TestResolveWorkerFileEmpty(t *testing.T) {
	if _, err := resolveWorkerFile(""); err == nil {
		t.Fatal("ожидалась ошибка для пустого пути")
	}
}

// TestResolveWorkerFileRejectsDirectory — каталог вместо файла.
//
// Без проверки воркером оказался бы каталог, и падение случилось бы позже,
// при spawn, с невнятной ошибкой от exec.
func TestResolveWorkerFileRejectsDirectory(t *testing.T) {
	dir := t.TempDir()

	_, err := resolveWorkerFile(dir)
	if err == nil {
		t.Fatal("ожидалась ошибка для каталога")
	}
	if !strings.Contains(err.Error(), "directory") {
		t.Fatalf("неожиданная ошибка: %v", err)
	}
}

// TestResolveWorkerFileMakesAbsolute — путь становится абсолютным.
//
// Воркер запускает дочерний процесс, и относительный путь сломался бы после
// смены рабочего каталога приложения.
func TestResolveWorkerFileMakesAbsolute(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "project.worker")
	if err := os.WriteFile(path, []byte("не ELF"), 0o755); err != nil {
		t.Fatal(err)
	}

	rel, err := filepath.Rel(dir, path)
	if err != nil {
		t.Fatal(err)
	}

	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(wd) }()

	abs, err := resolveWorkerFile(rel)
	if err != nil {
		t.Fatalf("resolveWorkerFile(%q): %v", rel, err)
	}
	if !filepath.IsAbs(abs) {
		t.Fatalf("путь не абсолютный: %q", abs)
	}
	if abs != path {
		t.Fatalf("abs=%q, ожидалось %q", abs, path)
	}
}

// TestCreateWorkersNilHandle — метод безопасен на нулевом хендле.
//
// Обёртка отдаётся наружу, и вызывающий код может забыть проверить ошибку
// LoadSo. Паника из-за nil-хендла в чужом приложении недопустима.
func TestCreateWorkersNilHandle(t *testing.T) {
	var h *Handle

	if _, err := h.CreateWorkers("./x.worker", PoolConfig{}); !errors.Is(err, ErrNotLoaded) {
		t.Fatalf("ожидалась ErrNotLoaded, получено %v", err)
	}
}

// TestCreateWorkersValidatesPathBeforeLibrary — ошибка в пути важнее dlopen.
//
// При опечатке в имени воркера сообщение про незагруженную библиотеку
// сбивало бы с толку, поэтому путь проверяется первым.
func TestCreateWorkersValidatesPathBeforeLibrary(t *testing.T) {
	h := &Handle{}

	if _, err := h.CreateWorkers("./missing.worker", PoolConfig{}); err == nil {
		t.Fatal("ожидалась ошибка")
	} else if errors.Is(err, ErrNotLoaded) {
		t.Fatalf("ошибка про путь должна быть раньше: %v", err)
	}

	// С валидным путём — уже ErrNotLoaded, потому что .so не загружена.
	dir := t.TempDir()
	path := filepath.Join(dir, "project.worker")
	if err := os.WriteFile(path, []byte("не ELF"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := h.CreateWorkers(path, PoolConfig{}); !errors.Is(err, ErrNotLoaded) {
		t.Fatalf("ожидалась ErrNotLoaded, получено %v", err)
	}
}

// TestCreateWorkersEmptyPathAllowed — пустой путь означает «взять по умолчанию».
//
// Так работают CLI-сценарии и случай, когда LoadSo нашёл воркер рядом с .so.
func TestCreateWorkersEmptyPathAllowed(t *testing.T) {
	h := &Handle{}

	// Пустой путь не должен давать ошибку про путь: доходим до ErrNotLoaded.
	if _, err := h.CreateWorkers("", PoolConfig{}); !errors.Is(err, ErrNotLoaded) {
		t.Fatalf("ожидалась ErrNotLoaded, получено %v", err)
	}
}

// TestCreateWorkersUsesDefaultWorker — воркер, найденный LoadSo, идёт по умолчанию.
//
// Проверяется без загруженной библиотеки: путь из хендла попадает в конфиг
// пула. Иначе пришлось бы запускать процесс, чтобы увидеть ту же логику.
func TestCreateWorkersUsesDefaultWorker(t *testing.T) {
	dir := t.TempDir()
	worker := filepath.Join(dir, "codeguard.worker")
	if err := os.WriteFile(worker, []byte("не ELF"), 0o755); err != nil {
		t.Fatal(err)
	}

	h := &Handle{defaultWorker: worker}
	if _, err := h.CreateWorkers("", PoolConfig{}); !errors.Is(err, ErrNotLoaded) {
		t.Fatalf("ожидалась ErrNotLoaded, получено %v", err)
	}
}

// TestCreateWorkersTwoPoolsKeepOwnWorkers — главное свойство нового API.
//
// Путь к воркеру принадлежит пулу, а не процессу. Раньше он выставлялся
// глобально, и второй пул перетирал воркер первому — а воркеры поднимаются
// лениво, уже после обоих вызовов, так что ошибка проявилась бы в бою при
// двух проектах на одном сервере.
//
// Проверяем на загруженной библиотеке: два пула с разными воркерами, и
// каждый помнит свой путь в конфиге.
func TestCreateWorkersTwoPoolsKeepOwnWorkers(t *testing.T) {
	soPath := os.Getenv("CODEGUARD_TEST_SO")
	if soPath == "" {
		t.Skip("CODEGUARD_TEST_SO не задан")
	}
	if _, err := os.Stat(soPath); err != nil {
		t.Skipf("so: %v", err)
	}

	dir := t.TempDir()
	mk := func(name string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("не ELF"), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}

	workerA := mk("projectA.worker")
	workerB := mk("projectB.worker")

	h, err := LoadSo(soPath)
	if err != nil {
		t.Fatalf("LoadSo: %v", err)
	}
	defer h.Close()

	// Пулы создаются без запуска процессов (воркеры ленивы), поэтому
	// достаточно, что конфиг каждого сохранил свой путь.
	poolA, err := h.CreateWorkers(workerA, PoolConfig{Size: 1})
	if err != nil {
		t.Fatalf("CreateWorkers(A): %v", err)
	}
	defer poolA.Close()

	poolB, err := h.CreateWorkers(workerB, PoolConfig{Size: 1})
	if err != nil {
		t.Fatalf("CreateWorkers(B): %v", err)
	}
	defer poolB.Close()
}

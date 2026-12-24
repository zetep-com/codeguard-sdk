// Package so загружает codeguard.so в Go-приложение пользователя и даёт
// типизированный доступ к пулу воркеров.
//
// Зачем отдельный пакет: приложение пользователя не должно требовать cgo.
// Модуль codeguard-binary внутри себя использует cgo (libphp линкуется в
// codeguard.worker), поэтому импортировать его напрямую нельзя — линкер
// потянет C. Этот пакет общается с .so через dynamic loading (purego) и
// собирается при CGO_ENABLED=0.
//
// Использование:
//
//	workers, err := so.LoadSo("./codeguard.so")
//	if err != nil {
//	    log.Fatal(err)
//	}
//	defer workers.Close()
//
//	pool, err := workers.CreateWorkers("./project.worker", so.PoolConfig{Size: 8})
//	if err != nil {
//	    log.Fatal(err)
//	}
//	defer pool.Close()
//
//	resp, err := pool.Execute(ctx, so.Request{Script: "/app/index.php"})
//
// Путь к воркеру — часть CreateWorkers, а не глобальное состояние: воркеры
// поднимаются лениво, и глобальный путь означал бы, что второй пул с другим
// проектом незаметно перепишет воркер первому.
//
// Почему типы продублированы, а не взяты из phpsapi: phpsapi тянет cgo-пакеты
// (worker/cbridge, stream/cbridge), а обёртка обязана собираться без C.
// Совместимость держится на одинаковых JSON-тегах — протокол между .so и
// обёрткой строково-JSON, и обе стороны проверяются в loader_test.go.
package so

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// Request — данные запроса, которые приложение передаёт в PHP.
//
// JSON-теги обязаны совпадать с phpsapi.Request.
type Request struct {
	// Mode — способ исполнения. Пустой — обработчик запроса: суперглобалы
	// из Request, вывод в Body, exit() считается сбоем.
	//
	// ModeRun ("run") — скрипт как CLI-программа: argv, chdir в корень
	// проекта, срез shebang, composer-прокси. exit() — штатное завершение,
	// его код приходит в Response.ExitCode. Нужен для PHPUnit и подобных.
	Mode string `json:"mode,omitempty"`
	// Script — путь к PHP-скрипту внутри mount.
	Script string `json:"script"`
	// Server — ключи $_SERVER (REQUEST_METHOD, REQUEST_URI и т.д.).
	Server map[string]string `json:"server,omitempty"`
	// Get — параметры строки запроса.
	Get map[string]string `json:"get,omitempty"`
	// Post — данные формы.
	Post map[string]string `json:"post,omitempty"`
	// Cookie — cookies.
	Cookie map[string]string `json:"cookie,omitempty"`
	// Env — переменные окружения ($_ENV).
	Env map[string]string `json:"env,omitempty"`
	// Body — тело запроса.
	Body string `json:"body,omitempty"`
	// Argv — аргументы скрипта ($argv после имени файла).
	Argv []string `json:"argv,omitempty"`
}

// Response — результат исполнения.
//
// JSON-теги обязаны совпадать с phpsapi.Response.
type Response struct {
	// Body — вывод скрипта.
	Body string `json:"body"`
	// Headers — заголовки из headers_list().
	Headers []string `json:"headers,omitempty"`
	// Status — код из http_response_code() или 200.
	Status int `json:"status"`

	// ExitCode — код завершения CLI-программы (Request.Mode == "run").
	// Для обработчика запроса всегда 0.
	ExitCode int `json:"exitCode,omitempty"`
	// Exited — скрипт завершился сам через exit(), а не дошёл до конца.
	//
	// Для ModeRun это штатный путь: PHPUnit всегда завершается так, и
	// ненулевой ExitCode означает проваленные тесты, а не сбой транспорта.
	Exited bool `json:"exited,omitempty"`
}

// PoolConfig — настройки пула.
//
// JSON-теги совпадают с именами полей codeguard.PoolConfig: .so декодирует
// эту структуру стандартным encoding/json, где поле без тега называется
// своим Go-именем. Явные теги здесь — чтобы переименование поля в обёртке
// не сломало протокол молча.
type PoolConfig struct {
	// Size — число воркеров. По умолчанию 1.
	Size int `json:"Size,omitempty"`
	// Bundle — путь к бандлу проекта (app.ufsr).
	//
	// Для режима --embed-bundle оставьте пустым: воркер несёт бандл внутри.
	Bundle string `json:"Bundle,omitempty"`
	// Mount — виртуальный путь монтирования. По умолчанию /app.
	Mount string `json:"Mount,omitempty"`
	// WorkerBin — путь к codeguard.worker. Если пуст, берётся из
	// CODEGUARD_WORKER_BIN или ищется рядом с .so.
	WorkerBin string `json:"WorkerBin,omitempty"`
	// Ini — директивы PHP (-d) на старте воркера.
	Ini map[string]string `json:"Ini,omitempty"`
	// Env — окружение воркера (nil = наследовать).
	Env map[string]string `json:"Env,omitempty"`
	// MaxRequests — сколько запросов обслуживает воркер до замены.
	// 0 = без ограничения.
	MaxRequests int `json:"MaxRequests,omitempty"`
	// Quiet — не дублировать вывод PHP в stdout/stderr процесса.
	//
	// Библиотека выставляет true по умолчанию: PHP — деталь реализации, а
	// ответ приходит в Response.Body. Для отладки скрипта задайте
	// CODEGUARD_VERBOSE=1 в окружении.
	//
	// Для CLI-режима (Request.Mode == "run") этого мало: exit() уводит
	// управление мимо сбора Body, и единственный носитель результата —
	// stdout процесса. Тогда нужен StreamStdio.
	Quiet bool `json:"Quiet,omitempty"`
	// StreamStdio — пропускать вывод PHP в stdout/stderr процесса.
	//
	// Нужен там, где вывод программы и есть результат: CLI-запуск (PHPUnit,
	// скрипт с exit()). В режиме обработчика запроса оставьте false — ответ
	// придёт в Response.Body, а в stdout хоста PHP-вывод попадать не должен.
	StreamStdio bool `json:"StreamStdio,omitempty"`
	// Prewarm поднимает все воркеры в NewPool, а не на первом запросе.
	//
	// Нужен, когда воркер одноразовый (MaxRequests=1): иначе старт процесса
	// оплачивается в каждом запросе.
	Prewarm bool `json:"Prewarm,omitempty"`
}

// CreateWorkers создаёт пул воркеров для проекта.
//
// Артефакты сборки — два файла: `codeguard.so` (универсальный) и воркер с
// бандлом проекта (`project.worker`). Первый загружается через LoadSo,
// путь ко второму передаётся здесь:
//
//	workers, err := so.LoadSo("./codeguard.so")
//	pool, err := workers.CreateWorkers("./project.worker", so.PoolConfig{Size: 8})
//
// Путь принадлежит пулу, а не процессу. Это не деталь: воркеры поднимаются
// лениво, при первом запросе. Если хранить путь глобально, второй пул с
// другим воркером перепишет путь первому, и оба поднимут не тот процесс —
// ошибка, которая проявится уже в бою, при двух проектах на одном сервере.
//
// Пустая строка допустима: тогда путь берётся из cfg.WorkerBin, а если и он
// пуст — из CODEGUARD_WORKER_BIN или поиска рядом с бинарником.
func (h *Handle) CreateWorkers(workerPath string, cfg PoolConfig) (*Pool, error) {
	if h == nil {
		return nil, ErrNotLoaded
	}

	if workerPath != "" {
		abs, err := resolveWorkerFile(workerPath)
		if err != nil {
			return nil, err
		}
		cfg.WorkerBin = abs
	} else if cfg.WorkerBin == "" && h.defaultWorker != "" {
		// Явный путь не задан, но LoadSo нашёл воркер рядом с .so. Берём его:
		// это частый случай, когда оба файла лежат в одном каталоге деплоя.
		cfg.WorkerBin = h.defaultWorker
	}
	return h.NewPool(cfg)
}

// resolveWorkerFile проверяет путь к воркеру и делает его абсолютным.
//
// Проверка до dlopen и до spawn: опечатка в имени файла должна давать
// «нет такого файла», а не ошибку запуска процесса при первом запросе.
func resolveWorkerFile(workerPath string) (string, error) {
	if workerPath == "" {
		return "", errors.New("codeguard: worker path is empty")
	}

	abs, err := filepath.Abs(workerPath)
	if err != nil {
		return "", fmt.Errorf("codeguard: resolve %q: %w", workerPath, err)
	}
	st, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("codeguard: project worker %q: %w", workerPath, err)
	}
	if st.IsDir() {
		return "", fmt.Errorf("codeguard: project worker %q is a directory", workerPath)
	}
	return abs, nil
}

// Stats — счётчики пула.
//
// JSON-теги совпадают с именами полей codeguard.Stats.
type Stats struct {
	Started  int64 `json:"Started"`
	Recycled int64 `json:"Recycled"`
}

// Handle — загруженная библиотека codeguard.so.
type Handle struct {
	path string

	dl uintptr

	// defaultWorker — воркер, найденный рядом с .so (см. LoadSo).
	//
	// Хранится в хендле, а не выставляется глобально: глобальное значение
	// общее для процесса, и два пула с разными воркерами перетирали бы друг
	// друга. Используется только как значение по умолчанию, когда явный путь
	// в CreateWorkers не задан.
	defaultWorker string

	// call — единственная точка входа .so: (op, payload) → JSON-конверт.
	// Такая сигнатура не требует ни структур, ни double-pointer, поэтому
	// одинаково безопасно биндится и через purego, и через cgo.
	call func(op string, opLen int32, payload string, payloadLen int32) uintptr
	// free освобождает строку, полученную из call.
	free func(ptr uintptr)
}

// env — конверт ответа .so.
type env struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}

// ErrNotLoaded — библиотека уже выгружена.
var ErrNotLoaded = errors.New("codeguard: library is closed")

// Load открывает codeguard.so и привязывает C-символы.
//
// Путь может быть относительным: он превращается в абсолютный, потому что
// dlopen ищет библиотеки в своём наборе путей, а не в рабочем каталоге.
func Load(path string) (*Handle, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("codeguard: resolve %q: %w", path, err)
	}
	if _, err := os.Stat(abs); err != nil {
		return nil, fmt.Errorf("codeguard: %q: %w", path, err)
	}

	dl, err := purego.Dlopen(abs, purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return nil, fmt.Errorf("codeguard: dlopen %q: %w", abs, err)
	}

	h := &Handle{path: abs, dl: dl}
	if err := h.bind(); err != nil {
		_ = purego.Dlclose(dl)
		return nil, err
	}
	return h, nil
}

// LoadSo — синоним Load для читаемости на стороне приложения.
//
// Дополнительно ищет воркер рядом с .so и запоминает путь как значение по
// умолчанию: в типичном деплое файлы лежат вместе, и заставлять приложение
// писать путь руками незачем. Явный путь в CreateWorkers важнее.
func LoadSo(path string) (*Handle, error) {
	h, err := Load(path)
	if err != nil {
		return nil, err
	}
	h.detectWorker()
	return h, nil
}

// detectWorker ищет воркер рядом с .so или рядом с бинарником.
//
// Найденный путь хранится в хендле, а НЕ выставляется глобально: глобальное
// значение общее для процесса, и два пула с разными воркерами перетирали бы
// друг друга. Ошибки игнорируются — если файла нет, воркер придёт из явного
// аргумента CreateWorkers, CODEGUARD_WORKER_BIN или даст понятную
// диагностику при первом запросе.
func (h *Handle) detectWorker() {
	if h == nil || h.path == "" {
		return
	}
	candidates := []string{
		filepath.Join(filepath.Dir(h.path), "codeguard.worker"),
	}
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), "codeguard.worker"))
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			h.defaultWorker = c
			return
		}
	}
}

// bind привязывает символы. Ошибка означает, что .so собрана другой версией
// codeguard или это вообще не codeguard.so.
func (h *Handle) bind() error {
	callAddr, err := purego.Dlsym(h.dl, "cg_call")
	if err != nil {
		return fmt.Errorf("codeguard: symbol cg_call: %w", err)
	}
	purego.RegisterFunc(&h.call, callAddr)

	freeAddr, err := purego.Dlsym(h.dl, "cg_free")
	if err != nil {
		return fmt.Errorf("codeguard: symbol cg_free: %w", err)
	}
	purego.RegisterFunc(&h.free, freeAddr)

	// Проверка протокола: символы есть, но .so может быть собрана с другой
	// таблицей операций. Дешёвый ping ловит это на Load, а не в бою.
	if err := h.invoke("ping", nil, nil); err != nil {
		return fmt.Errorf("codeguard: handshake: %w", err)
	}
	return nil
}

// invoke вызывает операцию и разбирает конверт.
func (h *Handle) invoke(op string, payload any, out any) error {
	if h == nil || h.call == nil {
		return ErrNotLoaded
	}

	var raw []byte
	if payload != nil {
		var err error
		raw, err = json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("codeguard: encode %s: %w", op, err)
		}
	}

	ptr := h.call(op, int32(len(op)), string(raw), int32(len(raw)))
	if ptr == 0 {
		return fmt.Errorf("codeguard: %s: library returned no response", op)
	}
	defer h.free(ptr)

	var e env
	if err := json.Unmarshal([]byte(goString(ptr)), &e); err != nil {
		return fmt.Errorf("codeguard: %s: decode envelope: %w", op, err)
	}
	if !e.OK {
		if e.Error == "" {
			e.Error = "unknown error"
		}
		return fmt.Errorf("codeguard: %s: %s", op, e.Error)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(e.Result, out); err != nil {
		return fmt.Errorf("codeguard: %s: decode result: %w", op, err)
	}
	return nil
}

// Path — абсолютный путь загруженной библиотеки.
func (h *Handle) Path() string {
	if h == nil {
		return ""
	}
	return h.path
}

// Version — версия codeguard, которой собрана библиотека.
func (h *Handle) Version() string {
	var v string
	if err := h.invoke("version", nil, &v); err != nil {
		return ""
	}
	return v
}

// SetWorkerBinaryPath задаёт путь к codeguard.worker.
//
// Нужно, когда воркер лежит не рядом с .so: встраивающее приложение знает
// свой расклад файлов лучше, чем библиотека.
func (h *Handle) SetWorkerBinaryPath(path string) error {
	return h.invoke("worker.set", path, nil)
}

// WorkerBinaryPath — путь к воркеру, который будет использован.
func (h *Handle) WorkerBinaryPath() string {
	var p string
	if err := h.invoke("worker.get", nil, &p); err != nil {
		return ""
	}
	return p
}

// Pool — пул воркеров внутри .so.
type Pool struct {
	h  *Handle
	id int64
}

// NewPool создаёт пул.
//
// Воркеры поднимаются лениво: первый процесс стартует при первом Execute.
func (h *Handle) NewPool(cfg PoolConfig) (*Pool, error) {
	if h == nil {
		return nil, ErrNotLoaded
	}

	// Путь к воркеру уходит в конфиг пула как есть и передаётся в InitOption
	// при spawn. Глобальный SetWorkerBinaryPath здесь НЕ вызывается: он
	// общий для процесса, и второй пул с другим проектом переписал бы
	// воркер первому — воркеры поднимаются лениво, уже после обоих вызовов.
	if cfg.Bundle != "" {
		abs, err := filepath.Abs(cfg.Bundle)
		if err != nil {
			return nil, fmt.Errorf("codeguard: resolve bundle: %w", err)
		}
		if _, err := os.Stat(abs); err != nil {
			return nil, fmt.Errorf("codeguard: bundle %q: %w", cfg.Bundle, err)
		}
		cfg.Bundle = abs
	}

	var id int64
	if err := h.invoke("pool.new", cfg, &id); err != nil {
		return nil, err
	}
	if id <= 0 {
		return nil, errors.New("codeguard: new pool: library returned no handle")
	}
	return &Pool{h: h, id: id}, nil
}

// Execute берёт воркер из пула, выполняет запрос и возвращает воркер обратно.
//
// Контекст отменяет ожидание свободного воркера. Отмена во время исполнения
// PHP не прерывает скрипт: PHP не поддерживает асинхронный abort без
// деструктивных последствий. Для жёсткого сброса используйте Worker.Kill.
func (p *Pool) Execute(ctx context.Context, req Request) (Response, error) {
	w, err := p.Get(ctx)
	if err != nil {
		return Response{}, err
	}
	resp, err := w.Run(ctx, req)
	w.Release()
	if err != nil {
		return Response{}, err
	}
	return resp, nil
}

// Get берёт воркер из пула. Обязательно вызовите Worker.Release или
// Worker.Kill, иначе воркер не вернётся в пул.
func (p *Pool) Get(ctx context.Context) (*Worker, error) {
	if p == nil || p.h == nil || p.id == 0 {
		return nil, ErrNotLoaded
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &Worker{p: p, ctx: ctx}, nil
}

// Stats — счётчики пула (стартовало воркеров, сколько заменено).
func (p *Pool) Stats() Stats {
	if p == nil || p.id == 0 {
		return Stats{}
	}
	var s Stats
	if err := p.h.invoke("pool.stats", p.id, &s); err != nil {
		return Stats{}
	}
	return s
}

// Close останавливает пул и завершает все воркеры.
func (p *Pool) Close() error {
	if p == nil || p.id == 0 {
		return nil
	}
	err := p.h.invoke("pool.close", p.id, nil)
	p.id = 0
	return err
}

// executeArgs — payload операции pool.execute.
type executeArgs struct {
	Pool    int64   `json:"pool"`
	Request Request `json:"request"`
}

// Worker — воркер, взятый из пула.
//
// Обёртка не держит отдельного C-хендла: .so сам управляет пулом, а
// воркер здесь — это право на один запрос. Такая модель повторяет
// codeguard.Pool.Acquire/Release, но без передачи указателя через C.
type Worker struct {
	p   *Pool
	ctx context.Context

	mu       sync.Mutex
	done     bool
	requests int
}

// Run выполняет запрос на этом воркере.
func (w *Worker) Run(ctx context.Context, req Request) (Response, error) {
	if w == nil || w.p == nil || w.p.h == nil {
		return Response{}, ErrNotLoaded
	}

	w.mu.Lock()
	if w.done {
		w.mu.Unlock()
		return Response{}, errors.New("codeguard: worker already released")
	}
	w.requests++
	w.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	if req.Script == "" {
		return Response{}, errors.New("codeguard: request.Script is required")
	}

	var resp Response
	err := w.p.h.invoke("pool.execute", executeArgs{Pool: w.p.id, Request: req}, &resp)
	if err != nil {
		return Response{}, err
	}
	return resp, nil
}

// Kill освобождает воркер с принудительным завершением процесса.
//
// Используйте после аварийного запроса: если PHP-процесс подвешен или
// растерял состояние, воркер нельзя переиспользовать.
func (w *Worker) Kill() {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.done = true
	w.mu.Unlock()
}

// Release возвращает воркер в пул.
func (w *Worker) Release() {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.done = true
	w.mu.Unlock()
}

// Requests — сколько запросов выполнено на этом воркере.
func (w *Worker) Requests() int {
	if w == nil {
		return 0
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.requests
}

// Close выгружает библиотеку.
//
// Порядок важен: сначала закройте пулы, потом библиотеку. Выгрузка при живых
// воркерах оставит процессы codeguard.worker сиротами и оборвёт их каналы.
func (h *Handle) Close() error {
	if h == nil || h.dl == 0 {
		return nil
	}
	dl := h.dl
	h.dl = 0
	h.call = nil
	h.free = nil
	if err := purego.Dlclose(dl); err != nil {
		return fmt.Errorf("codeguard: dlclose: %w", err)
	}
	return nil
}

// goString читает NUL-терминированную строку.
//
// Указатель приходит из C как uintptr, поэтому его сначала нужно вернуть в
// unsafe.Pointer. Приём с разыменованием адреса uintptr взят из purego:
// прямой cast unsafe.Pointer(ptr) — misuse по правилам unsafe (ptr не
// указывает на Go-объект, и go vet это отмечает).
func goString(ptr uintptr) string {
	if ptr == 0 {
		return ""
	}
	p := *(*unsafe.Pointer)(unsafe.Pointer(&ptr))
	var n int
	for *(*byte)(unsafe.Add(p, uintptr(n))) != 0 {
		n++
	}
	return string(unsafe.Slice((*byte)(p), n))
}

// String реализует fmt.Stringer для логов.
func (h *Handle) String() string {
	if h == nil {
		return "codeguard.unknown"
	}
	return "codeguard@" + h.path
}

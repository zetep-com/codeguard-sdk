# codeguard-sdk

Публичный Go SDK для подключения PHP-проекта, собранного codeguard, в
Go-приложение.

```bash
go get github.com/zetep-com/codeguard-sdk
```

## Что это

Компилятор `codeguard` (поставляется отдельно) собирает PHP-проект в два файла:

| Файл | Что внутри |
|---|---|
| `codeguard.so` | тонкий клиент: RPC, пул, конфиг. 5 MB, DT_NEEDED = libc |
| `project.worker` | PHP + расширения + бандл проекта. ~37 MB, исполняемый |

Этот SDK загружает их в приложение:

```go
package main

import (
	"context"
	"log"

	"github.com/zetep-com/codeguard-sdk/so"
)

func main() {
	workers, err := so.LoadSo("./codeguard.so")
	if err != nil {
		log.Fatal(err)
	}
	defer workers.Close()

	pool, err := workers.CreateWorkers("./project.worker", so.PoolConfig{
		Size:  8,     // воркеров; PHP не потокобезопасен
		Mount: "/app",
	})
	if err != nil {
		log.Fatal(err)
	}
	defer pool.Close()          // до workers.Close(): иначе воркеры останутся сиротами

	resp, err := pool.Execute(context.Background(), so.Request{
		Script: "/app/index.php",
		Server: map[string]string{
			"REQUEST_METHOD": "GET",
			"REQUEST_URI":    "/hello",
		},
		Get: map[string]string{"name": "мир"},
	})
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("%d %q", resp.Status, resp.Body)
}
```

Сборка приложения:

```bash
CGO_ENABLED=0 go build -o myapp .
```

## Почему без cgo

Модуль собирается с `CGO_ENABLED=0`. Обёртка общается с `.so` через dynamic
loading (`purego`), а PHP живёт в **отдельном процессе**. Поэтому:

- не нужны ни PHP-заголовки, ни `libphp` на машине приложения;
- падение или `exit()` внутри PHP не убивает ваш сервис — перезапускается
  только процесс-воркер;
- один бинарник собирается под любую платформу, где есть `purego`.

## Модель воркеров

`pool.Execute` — взять воркер, выполнить, вернуть:

```go
resp, err := pool.Execute(ctx, so.Request{Script: "/app/index.php"})
```

Когда нужен воркер на несколько запросов (сессии, состояние в PHP):

```go
w, err := pool.Get(ctx)
// ... несколько w.Run(ctx, req) ...
w.Release()
```

`w.Kill()` вместо `Release()` — если PHP-процесс подвешен или растерял
состояние. Пул поднимет замену.

`PoolConfig.MaxRequests` ограничивает число запросов на воркер: защита от
утечек в сторонних расширениях. `Pool.Stats()` показывает `Started` и
`Recycled` — по ним видно, когда воркеры начали падать.

## Несколько проектов на одном сервере

Путь к воркеру принадлежит пулу, а не процессу:

```go
poolA, _ := workers.CreateWorkers("./projectA.worker", so.PoolConfig{Size: 4})
poolB, _ := workers.CreateWorkers("./projectB.worker", so.PoolConfig{Size: 4})
```

Оба пула работают одновременно и не перетирают воркеры друг друга. Это не
формальность: воркеры поднимаются лениво, при первом запросе. Если бы путь
хранился глобально, второй пул переписал бы первый.

## Суперглобалы

`so.Request` заполняет в PHP:

| Поле | Что получает PHP |
|---|---|
| `Server` | `$_SERVER` (базовые ключи добавляются автоматически) |
| `Get` | `$_GET` |
| `Post` | `$_POST` |
| `Cookie` | `$_COOKIE` |
| `Env` | `$_ENV` |
| `Body` | тело запроса (см. ограничение ниже) |
| `Argv` | `$argv` после имени скрипта |

`$_REQUEST` собирается как `$_GET + $_POST`. Скрипт исполняется в своём
каталоге (`chdir`), вывод собирается через `ob_start`, заголовки — через
`headers_list()`, код — через `http_response_code()`.

**Ограничения:**

- Все значения — строки. Массивы вида `a[]=1&a[]=2` придут первым значением.
- `php://input` не заполнен. Тело приходит в `HTTP_CONTENT_LENGTH` и в
  `Response`, но не потоком: если скрипту нужен `php://input`, читайте его из
  `$_POST` или из собственного канала приложения. Для Yii и Symfony это
  значит, что JSON-тело запроса нужно передавать в `$_POST` либо подменять
  `getRawBody()` в приложении.
- `getallheaders()` и `apache_request_headers()` есть: расширение
  регистрирует их в MINIT и собирает массив из `$_SERVER` по ключам
  `HTTP_*` плюс `CONTENT_TYPE`/`CONTENT_LENGTH`/`CONTENT_MD5`. Это снимает
  ограничение SAPI embed, где этих функций нет вовсе. Значения заголовков
  нужно передавать в `Server` с префиксом `HTTP_`, как это делает FPM
  (например, `Server["HTTP_TOKEN"] = "..."`).
- `$_FILES` не заполняется: multipart-загрузок через воркер нет. Файлы
  передавайте путями на нативном диске или через свой канал.
- `header()` внутри скрипта не отправляет заголовки наружу — они попадают в
  `Response.Headers`, и приложение само решает, что с ними делать.
- Отмена `context` не прерывает PHP: она действует на ожидание воркера и на
  срок жизни запроса со стороны Go. Для жёсткого сброса — `Worker.Kill()`.

## Отладка

По умолчанию вывод PHP не дублируется в stdout приложения: PHP — деталь
реализации. Чтобы видеть `echo` и предупреждения скрипта:

```bash
CODEGUARD_VERBOSE=1 ./myapp
```

## Диагностика

| Симптом | Причина | Что делать |
|---|---|---|
| `dlopen ... cannot open shared object file` | нет `.so` или неверный путь | проверьте путь; `LoadSo` делает его абсолютным |
| `symbol cg_call: not found` | `.so` собрана старой версией codeguard | пересоберите проект компилятором |
| `handshake` | протокол не совпал | версии `.so` и SDK разошлись |
| `codeguard: project worker ...: no such file` | опечатка в пути воркера | проверьте путь; ошибка появляется до первого запроса |
| `script not found: /app/x.php` | неверный путь в бандле | `Mount` + путь внутри проекта |

## Тесты

```bash
# Юнит: без артефактов, CGO не нужен.
CGO_ENABLED=0 go test ./...

# E2E: с реальными .so и воркером.
CODEGUARD_TEST_SO=./codeguard.so \
CODEGUARD_EMBEDDED_WORKER=./project.worker \
CGO_ENABLED=0 go test -tags integration ./so/ -v
```

## Происхождение кода

Здесь живёт источник истины для пакета `so` — обёртки для загрузки `.so` и
пула воркеров. Ранее он был копией пакета из приватного репозитория; копия
убрана, потому что два экземпляра одного пакета означают, что правка в одном
не доходит до другого.

## Лицензия

**Проприетарное ПО.** Использование регулируется Лицензионным договором
(публичной офертой) Zetep:

<https://www.zetep.com/license>

Репозиторий открыт для чтения, но это **не** open source: без действующей
лицензии нельзя использовать, модифицировать, распространять или передавать
ПО третьим лицам. Полный текст условий — в файле [LICENSE](LICENSE).

По вопросам лицензирования: help@zetep.com

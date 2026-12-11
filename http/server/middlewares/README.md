# http/server/middlewares

Стандартные `net/http`-middleware, которые `http/server` подключает к каждому роутеру сам:
идентификатор запроса, реальный IP клиента за прокси и access-лог через `observability/logger`.
Отдельно пакет нужен, если вы собираете свой роутер без `http/server` или хотите из обработчика
передать причину 5xx в лог (`SetError`).

## Подключение

```bash
go get github.com/arrowwhi/infrastructure@latest
```

```go
import "github.com/arrowwhi/infrastructure/http/server/middlewares"
```

## Пример

```go
package main

import (
	"errors"
	"log"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/arrowwhi/infrastructure/http/server/middlewares"
)

func main() {
	r := chi.NewRouter()
	// Перед сервисом один обратный прокси (Traefik, nginx) — адрес клиента берём из X-Forwarded-For.
	r.Use(middlewares.RequestID, middlewares.RealIP(1), middlewares.Log)

	r.Get("/orders/{id}", func(w http.ResponseWriter, r *http.Request) {
		requestID, _ := r.Context().Value(middlewares.RequestIDKey).(string)
		_ = requestID

		if err := errors.New("db is down"); err != nil {
			middlewares.SetError(r, err) // попадёт в access-лог как error
			http.Error(w, "internal error", http.StatusInternalServerError)

			return
		}
	})

	log.Fatal(http.ListenAndServe(":8080", r))
}
```

## Что делает каждая

| Middleware | Поведение |
|---|---|
| `RequestID` | берёт `X-Request-ID` из запроса или генерирует UUID v4; кладёт в контекст под `RequestIDKey` |
| `RealIP(trustedProxyHops)` | выставляет `r.RemoteAddr` в `trustedProxyHops`-й элемент `X-Forwarded-For` справа (без порта; IPv4-in-IPv6 — как IPv4). При `trustedProxyHops <= 0`, без заголовка, при элементах меньше `trustedProxyHops` или не-IP в нужном элементе `r.RemoteAddr` не меняется. `True-Client-IP` и `X-Real-IP` не читаются |
| `Log` / `NewLog(LogOptions)` | одна запись `incoming HTTP request` после ответа: info (<400), warn (4xx), error (5xx; с ошибкой из `SetError`, если она есть) |

Поля access-лога: `remote_addr`, `path`, `protocol`, `method`, `user_agent`, `status`, `status_code`,
`latency`, `bytes_in`, `request_id`, `request_body`, `response_body` (JSON-тела встраиваются как
объект, остальные — строкой; каждое до 512 КБ). Маскирование `observability/logger` применяется
к этим полям так же, как к остальным.

## Конфигурация

`Log` — access-лог с настройками по умолчанию (тела логируются). Для настройки — `NewLog`:

```go
r.Use(middlewares.NewLog(middlewares.LogOptions{DisableBodies: true}))
```

| Поле `LogOptions` | По умолчанию | Смысл |
|---|---|---|
| `DisableBodies` | `false` | не писать `request_body` / `response_body`; тело запроса не читается заранее, тело ответа не копится в буфер |

В `http/server` это поле выставляется из `Config.DisableBodyLogging` (`HTTP_DISABLE_BODY_LOGGING`).

## Связь с другими пакетами

- `http/server.New` подключает `Recoverer`, `RequestID`, `RealIP(cfg.TrustedProxyHops)`,
  `NewLog(LogOptions{DisableBodies: cfg.DisableBodyLogging})` в этом порядке.
- Логи пишутся через `observability/logger` (уровень, маскирование, формат — из его конфигурации).

## Подводные камни

- `RealIP` берёт элемент справа: каждый прокси дописывает в конец `X-Forwarded-For` адрес того, кто к
  нему подключился, поэтому правые `trustedProxyHops` элементов записали ваши прокси, а левее — что
  угодно от клиента. Число должно точно совпадать с числом прокси: больше — и адрес снова
  подделывается (клиент подставит лишний элемент слева), меньше — в лог попадёт адрес прокси.
  При `0` сервис должен принимать соединения напрямую, иначе в `r.RemoteAddr` будет адрес прокси.
- `True-Client-IP` и `X-Real-IP` не читаются: Traefik и многие другие прокси пропускают их от
  клиента без изменений.
- `RequestID` не возвращает `X-Request-ID` в ответе и не проверяет формат входящего значения.
- `Log` читает тело запроса в память (до 512 КБ + 1 байт) и буферизует тело ответа (кроме режима
  `DisableBodies`): не подходит для больших загрузок.
- Обёртка `ResponseWriter` в `Log` реализует `http.Hijacker`, `http.Flusher` и `Unwrap` (для
  `http.ResponseController`), поэтому WebSocket (апгрейд через `Hijack`) и SSE (`Flush`) работают за
  access-логом. Если исходный `ResponseWriter` их не поддерживает, `Hijack` вернёт ошибку
  `http.ErrNotSupported`, а `Flush` ничего не сделает. Запись о таком запросе появляется, когда
  обработчик завершится (для WebSocket — после закрытия соединения).
- Стриминг при логировании тел (режим по умолчанию): обёртка копит ответ в памяти (до 512 КБ) всё
  время работы обработчика — для SSE это всё время жизни соединения — и в конце пишет накопленное в
  `response_body`. Для SSE и других потоковых ответов включайте `DisableBodies`
  (`DisableBodyLogging` в конфиге `http/server`). К WebSocket это не относится: после `Hijack`
  запись идёт мимо обёртки.
- Для WebSocket и SSE в лог попадает только статус, выставленный через `WriteHeader` (до `Hijack`).
  Если `WriteHeader` не вызывается — ответ 101 пишется прямо в соединение после `Hijack` или SSE
  сразу делает `Write`/`Flush`, — в записи будет `status_code: 0`.
- `trace_id` попадает в access-лог только если спан создан **до** `Log` (в `http/server` это не так).
- Если обработчик пишет тело без `WriteHeader`, в лог попадает `status_code: 0`.
- `SetError` меняет `*r` на месте, и `Log` увидит ошибку, только если между ним и обработчиком никто
  не заменил запрос через `r.WithContext`. `tracing.Middleware` (otelhttp) заменяет — с ним ошибка
  в access-лог не попадёт, хотя уровень `error` по статусу останется.

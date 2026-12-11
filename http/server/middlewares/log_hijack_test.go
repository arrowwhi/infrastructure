package middlewares

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const testTimeout = 5 * time.Second

var logModes = []struct {
	name string
	opts LogOptions
}{
	{name: "bodies logged", opts: LogOptions{}},
	{name: "DisableBodies", opts: LogOptions{DisableBodies: true}},
}

// serveLogged поднимает httptest.NewServer с handler, обёрнутым в NewLog(opts), вызывает client
// и ждёт, пока обработчик (вместе с отложенной записью access-лога) завершится. Возвращает вывод лога.
// Сервер создаётся уже после подмены os.Stdout, чтобы запись лога из горутины сервера
// была упорядочена с подменой.
func serveLogged(t *testing.T, opts LogOptions, handler http.HandlerFunc, client func(url string)) string {
	t.Helper()

	return captureStdout(t, func() {
		done := make(chan struct{})
		logged := NewLog(opts)(handler)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(done)
			logged.ServeHTTP(w, r)
		}))
		defer srv.Close()

		client(srv.URL)

		select {
		case <-done:
		case <-time.After(testTimeout):
			t.Fatal("handler did not finish")
		}
	})
}

// upgradeHandler имитирует апгрейд соединения (как websocket.Accept): выставляет 101,
// захватывает соединение через hijack и пишет в него напрямую.
func upgradeHandler(t *testing.T, hijack func(http.ResponseWriter) (net.Conn, *bufio.ReadWriter, error)) http.HandlerFunc {
	t.Helper()

	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Connection", "Upgrade")
		w.Header().Set("Upgrade", "test-proto")
		w.WriteHeader(http.StatusSwitchingProtocols)

		conn, brw, err := hijack(w)
		if err != nil {
			t.Errorf("Hijack: %v", err)
			return
		}
		defer conn.Close()

		_, _ = brw.WriteString("pong")
		if err := brw.Flush(); err != nil {
			t.Errorf("write to hijacked conn: %v", err)
		}
	}
}

// dialUpgrade отправляет запрос на апгрейд по сырому TCP и возвращает статус ответа
// и всё, что сервер написал в соединение после заголовков.
func dialUpgrade(t *testing.T, url, path string) (int, string) {
	t.Helper()

	conn, err := net.DialTimeout("tcp", strings.TrimPrefix(url, "http://"), testTimeout)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(testTimeout))

	_, err = io.WriteString(conn, "GET "+path+" HTTP/1.1\r\nHost: test\r\nConnection: Upgrade\r\nUpgrade: test-proto\r\n\r\n")
	if err != nil {
		t.Fatalf("write request: %v", err)
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}

	rest, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("read hijacked data: %v", err)
	}

	return resp.StatusCode, string(rest)
}

func TestLogHijack(t *testing.T) {
	hijackers := []struct {
		name   string
		hijack func(http.ResponseWriter) (net.Conn, *bufio.ReadWriter, error)
	}{
		{
			name: "http.Hijacker",
			hijack: func(w http.ResponseWriter) (net.Conn, *bufio.ReadWriter, error) {
				hj, ok := w.(http.Hijacker)
				if !ok {
					return nil, nil, errors.New("ResponseWriter does not implement http.Hijacker")
				}
				return hj.Hijack()
			},
		},
		{
			name: "http.ResponseController",
			hijack: func(w http.ResponseWriter) (net.Conn, *bufio.ReadWriter, error) {
				return http.NewResponseController(w).Hijack()
			},
		},
	}

	for _, mode := range logModes {
		for _, hj := range hijackers {
			t.Run(mode.name+"/"+hj.name, func(t *testing.T) {
				var (
					status int
					data   string
				)

				out := serveLogged(t, mode.opts, upgradeHandler(t, hj.hijack), func(url string) {
					status, data = dialUpgrade(t, url, "/ws")
				})

				if status != http.StatusSwitchingProtocols {
					t.Errorf("status = %d, want %d", status, http.StatusSwitchingProtocols)
				}
				if data != "pong" {
					t.Errorf("hijacked data = %q, want %q", data, "pong")
				}

				// Запись access-лога пишется и после захвата соединения, со статусом,
				// выставленным до Hijack.
				logRec := accessLogRecord(t, out)
				if logRec["path"] != "/ws" {
					t.Errorf("path = %v, want /ws", logRec["path"])
				}
				if logRec["status_code"] != float64(http.StatusSwitchingProtocols) {
					t.Errorf("status_code = %v, want %d", logRec["status_code"], http.StatusSwitchingProtocols)
				}
			})
		}
	}
}

func TestLogFlush(t *testing.T) {
	for _, mode := range logModes {
		t.Run(mode.name, func(t *testing.T) {
			release := make(chan struct{})

			handler := func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "chunk1")

				f, ok := w.(http.Flusher)
				if !ok {
					t.Errorf("ResponseWriter does not implement http.Flusher")
					return
				}
				f.Flush()

				// Второй кусок — только после того, как клиент получил первый.
				select {
				case <-release:
				case <-time.After(testTimeout):
					t.Errorf("client did not receive the first chunk before the handler finished")
				}
				_, _ = io.WriteString(w, "chunk2")
			}

			var first, rest string

			out := serveLogged(t, mode.opts, handler, func(url string) {
				client := &http.Client{Timeout: 2 * testTimeout}
				resp, err := client.Get(url + "/events")
				if err != nil {
					t.Fatalf("GET: %v", err)
				}
				defer resp.Body.Close()

				buf := make([]byte, len("chunk1"))
				if _, err := io.ReadFull(resp.Body, buf); err != nil {
					t.Fatalf("read first chunk: %v", err)
				}
				first = string(buf)
				close(release)

				b, err := io.ReadAll(resp.Body)
				if err != nil {
					t.Fatalf("read rest: %v", err)
				}
				rest = string(b)
			})

			if first != "chunk1" || rest != "chunk2" {
				t.Errorf("got %q + %q, want %q + %q", first, rest, "chunk1", "chunk2")
			}

			logRec := accessLogRecord(t, out)
			if logRec["status_code"] != float64(http.StatusOK) {
				t.Errorf("status_code = %v, want %d", logRec["status_code"], http.StatusOK)
			}
		})
	}
}

// minimalWriter — ResponseWriter без Hijack, Flush и Unwrap
// (httptest.ResponseRecorder не подходит: он умеет Flush).
type minimalWriter struct {
	header http.Header
	code   int
}

func (m *minimalWriter) Header() http.Header {
	if m.header == nil {
		m.header = http.Header{}
	}
	return m.header
}

func (m *minimalWriter) Write(b []byte) (int, error) { return len(b), nil }

func (m *minimalWriter) WriteHeader(code int) { m.code = code }

func TestLogUnsupportedWriter(t *testing.T) {
	for _, mode := range logModes {
		t.Run(mode.name, func(t *testing.T) {
			mw := &minimalWriter{}

			h := NewLog(mode.opts)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if u, ok := w.(interface{ Unwrap() http.ResponseWriter }); !ok || u.Unwrap() != mw {
					t.Errorf("Unwrap does not return the original ResponseWriter")
				}

				hj, ok := w.(http.Hijacker)
				if !ok {
					t.Fatalf("ResponseWriter does not implement http.Hijacker")
				}
				if _, _, err := hj.Hijack(); !errors.Is(err, http.ErrNotSupported) {
					t.Errorf("Hijack error = %v, want http.ErrNotSupported", err)
				}
				if _, _, err := http.NewResponseController(w).Hijack(); !errors.Is(err, http.ErrNotSupported) {
					t.Errorf("ResponseController.Hijack error = %v, want http.ErrNotSupported", err)
				}

				f, ok := w.(http.Flusher)
				if !ok {
					t.Fatalf("ResponseWriter does not implement http.Flusher")
				}
				f.Flush() // не должен паниковать

				w.WriteHeader(http.StatusAccepted)
			}))

			out := captureStdout(t, func() {
				h.ServeHTTP(mw, httptest.NewRequest(http.MethodGet, "/", nil))
			})

			if mw.code != http.StatusAccepted {
				t.Errorf("status passed to writer = %d, want %d", mw.code, http.StatusAccepted)
			}
			if logRec := accessLogRecord(t, out); logRec["status_code"] != float64(http.StatusAccepted) {
				t.Errorf("status_code = %v, want %d", logRec["status_code"], http.StatusAccepted)
			}
		})
	}
}

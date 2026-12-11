package server

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}

	orig := os.Stdout
	os.Stdout = w

	done := make(chan []byte)
	go func() {
		b, _ := io.ReadAll(r)
		done <- b
	}()

	func() {
		defer func() { os.Stdout = orig }()
		fn()
	}()

	_ = w.Close()
	out := <-done
	_ = r.Close()

	return string(out)
}

func TestServerDisableBodyLogging(t *testing.T) {
	tests := []struct {
		name       string
		disable    bool
		wantBodies bool
	}{
		{name: "bodies logged by default", disable: false, wantBodies: true},
		{name: "DisableBodyLogging hides bodies", disable: true, wantBodies: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, err := New(Config{Host: "127.0.0.1", Port: "0", DisableBodyLogging: tt.disable})
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			srv.Router().Post("/echo", func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(b)
			})

			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/echo", bytes.NewBufferString(`{"player":"Alice"}`))

			out := captureStdout(t, func() { srv.Handler().ServeHTTP(rec, req) })

			if rec.Body.String() != `{"player":"Alice"}` {
				t.Fatalf("response body = %q", rec.Body.String())
			}
			if !strings.Contains(out, `"path":"/echo"`) {
				t.Fatalf("access log record not found: %q", out)
			}

			for _, key := range []string{`"request_body"`, `"response_body"`} {
				if got := strings.Contains(out, key); got != tt.wantBodies {
					t.Errorf("%s present = %v, want %v; output: %q", key, got, tt.wantBodies, out)
				}
			}
		})
	}
}

// TestServerTrustedProxyHops проверяет, какой адрес попадает в access-лог за
// штатной цепочкой middleware server.New.
func TestServerTrustedProxyHops(t *testing.T) {
	tests := []struct {
		name string
		hops int
		want string
	}{
		{name: "hops 0 logs the connection address", hops: 0, want: `"remote_addr":"10.0.0.5:41234"`},
		{name: "hops 1 logs the address added by the proxy", hops: 1, want: `"remote_addr":"203.0.113.7"`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, err := New(Config{Host: "127.0.0.1", Port: "0", DisableBodyLogging: true, TrustedProxyHops: tt.hops})
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			srv.Router().Get("/ip", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			})

			req := httptest.NewRequest(http.MethodGet, "/ip", nil)
			req.RemoteAddr = "10.0.0.5:41234"
			req.Header.Set("True-Client-IP", "198.51.100.1")
			req.Header.Set("X-Real-IP", "198.51.100.2")
			req.Header.Set("X-Forwarded-For", "198.51.100.3, 203.0.113.7")

			out := captureStdout(t, func() { srv.Handler().ServeHTTP(httptest.NewRecorder(), req) })

			if !strings.Contains(out, tt.want) {
				t.Fatalf("access log has no %s: %q", tt.want, out)
			}
		})
	}
}

// TestServerHijack проверяет апгрейд соединения (как у websocket.Accept) за штатной
// цепочкой middleware server.New, включая access-лог.
func TestServerHijack(t *testing.T) {
	const timeout = 5 * time.Second

	tests := []struct {
		name    string
		disable bool
	}{
		{name: "bodies logged", disable: false},
		{name: "DisableBodyLogging", disable: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, err := New(Config{Host: "127.0.0.1", Port: "0", DisableBodyLogging: tt.disable})
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			srv.Router().Get("/ws", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Connection", "Upgrade")
				w.Header().Set("Upgrade", "test-proto")
				w.WriteHeader(http.StatusSwitchingProtocols)

				hj, ok := w.(http.Hijacker)
				if !ok {
					t.Errorf("ResponseWriter does not implement http.Hijacker")
					return
				}
				conn, brw, err := hj.Hijack()
				if err != nil {
					t.Errorf("Hijack: %v", err)
					return
				}
				defer conn.Close()

				_, _ = brw.WriteString("pong")
				_ = brw.Flush()
			})

			var (
				status int
				data   string
			)

			out := captureStdout(t, func() {
				done := make(chan struct{})
				ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					defer close(done)
					srv.Handler().ServeHTTP(w, r)
				}))
				defer ts.Close()

				conn, err := net.DialTimeout("tcp", strings.TrimPrefix(ts.URL, "http://"), timeout)
				if err != nil {
					t.Fatalf("dial: %v", err)
				}
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(timeout))

				_, err = io.WriteString(conn, "GET /ws HTTP/1.1\r\nHost: test\r\nConnection: Upgrade\r\nUpgrade: test-proto\r\n\r\n")
				if err != nil {
					t.Fatalf("write request: %v", err)
				}

				br := bufio.NewReader(conn)
				resp, err := http.ReadResponse(br, nil)
				if err != nil {
					t.Fatalf("read response: %v", err)
				}
				status = resp.StatusCode

				rest, err := io.ReadAll(br)
				if err != nil {
					t.Fatalf("read hijacked data: %v", err)
				}
				data = string(rest)

				select {
				case <-done:
				case <-time.After(timeout):
					t.Fatal("handler did not finish")
				}
			})

			if status != http.StatusSwitchingProtocols {
				t.Errorf("status = %d, want %d", status, http.StatusSwitchingProtocols)
			}
			if data != "pong" {
				t.Errorf("hijacked data = %q, want %q", data, "pong")
			}
			if !strings.Contains(out, `"path":"/ws"`) || !strings.Contains(out, `"status_code":101`) {
				t.Errorf("access log record for /ws with status_code 101 not found: %q", out)
			}
		})
	}
}

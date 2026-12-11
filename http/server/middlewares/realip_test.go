package middlewares

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRealIP(t *testing.T) {
	const remote = "10.0.0.5:41234" // адрес прокси, подключившегося к сервису

	tests := []struct {
		name    string
		hops    int
		headers map[string][]string
		want    string
	}{
		{
			name:    "hops 0 ignores X-Forwarded-For",
			hops:    0,
			headers: map[string][]string{"X-Forwarded-For": {"203.0.113.7"}},
			want:    remote,
		},
		{
			name:    "negative hops ignores X-Forwarded-For",
			hops:    -1,
			headers: map[string][]string{"X-Forwarded-For": {"203.0.113.7"}},
			want:    remote,
		},
		{
			name: "hops 0 ignores True-Client-IP and X-Real-IP",
			hops: 0,
			headers: map[string][]string{
				"True-Client-IP": {"198.51.100.1"},
				"X-Real-IP":      {"198.51.100.2"},
			},
			want: remote,
		},
		{
			name:    "hops 1 takes the only element",
			hops:    1,
			headers: map[string][]string{"X-Forwarded-For": {"203.0.113.7"}},
			want:    "203.0.113.7",
		},
		{
			name:    "hops 1 ignores client-supplied elements on the left",
			hops:    1,
			headers: map[string][]string{"X-Forwarded-For": {"198.51.100.1, 203.0.113.7"}},
			want:    "203.0.113.7",
		},
		{
			name: "hops 1 ignores spoofed True-Client-IP and X-Real-IP",
			hops: 1,
			headers: map[string][]string{
				"True-Client-IP":  {"198.51.100.1"},
				"X-Real-IP":       {"198.51.100.2"},
				"X-Forwarded-For": {"203.0.113.7"},
			},
			want: "203.0.113.7",
		},
		{
			name:    "hops 2 takes the second element from the right",
			hops:    2,
			headers: map[string][]string{"X-Forwarded-For": {"198.51.100.1,203.0.113.7,192.0.2.10"}},
			want:    "203.0.113.7",
		},
		{
			name:    "multiple headers read as one list",
			hops:    2,
			headers: map[string][]string{"X-Forwarded-For": {"198.51.100.1, 203.0.113.7", "192.0.2.10"}},
			want:    "203.0.113.7",
		},
		{
			name:    "fewer elements than hops keeps RemoteAddr",
			hops:    2,
			headers: map[string][]string{"X-Forwarded-For": {"203.0.113.7"}},
			want:    remote,
		},
		{
			name:    "no X-Forwarded-For keeps RemoteAddr",
			hops:    1,
			headers: map[string][]string{"True-Client-IP": {"198.51.100.1"}},
			want:    remote,
		},
		{
			name:    "garbage element keeps RemoteAddr",
			hops:    1,
			headers: map[string][]string{"X-Forwarded-For": {"203.0.113.7, not-an-ip"}},
			want:    remote,
		},
		{
			name:    "empty element keeps RemoteAddr",
			hops:    1,
			headers: map[string][]string{"X-Forwarded-For": {"203.0.113.7,"}},
			want:    remote,
		},
		{
			name:    "IPv6",
			hops:    1,
			headers: map[string][]string{"X-Forwarded-For": {"2001:db8::1"}},
			want:    "2001:db8::1",
		},
		{
			name:    "IPv6 with port",
			hops:    1,
			headers: map[string][]string{"X-Forwarded-For": {"[2001:db8::1]:443"}},
			want:    "2001:db8::1",
		},
		{
			name:    "IPv4 with port",
			hops:    1,
			headers: map[string][]string{"X-Forwarded-For": {"203.0.113.7:5000"}},
			want:    "203.0.113.7",
		},
		{
			name:    "IPv4-mapped IPv6 becomes IPv4",
			hops:    1,
			headers: map[string][]string{"X-Forwarded-For": {"::ffff:203.0.113.7"}},
			want:    "203.0.113.7",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got string
			h := RealIP(tt.hops)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				got = r.RemoteAddr
			}))

			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = remote
			for k, vs := range tt.headers {
				for _, v := range vs {
					req.Header.Add(k, v)
				}
			}

			h.ServeHTTP(httptest.NewRecorder(), req)

			if got != tt.want {
				t.Errorf("RemoteAddr = %q, want %q", got, tt.want)
			}
		})
	}
}

package middlewares

import (
	"net/http"
	"net/netip"
	"strings"
)

var xForwardedFor = http.CanonicalHeaderKey("X-Forwarded-For")

// RealIP возвращает middleware, который выставляет r.RemoteAddr в адрес клиента
// за trustedProxyHops доверенными прокси.
//
// Адрес берётся из X-Forwarded-For: trustedProxyHops-й элемент справа. Каждый
// прокси дописывает в конец адрес того, кто к нему подключился, поэтому правые
// trustedProxyHops элементов записаны нашими прокси, а всё левее мог прислать
// сам клиент. Так адрес не подделать, даже если прокси не стирает входящий
// X-Forwarded-For, а дописывает к нему. Несколько заголовков X-Forwarded-For
// читаются как один список через запятую, по порядку.
//
// True-Client-IP и X-Real-IP не читаются: прокси обычно пропускает их от
// клиента как есть, и по ним адрес подделывается.
//
// При trustedProxyHops <= 0 r.RemoteAddr не меняется (сервис принимает
// соединения напрямую). Если элементов меньше trustedProxyHops или нужный
// элемент — не IP-адрес, r.RemoteAddr тоже не меняется.
func RealIP(trustedProxyHops int) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if trustedProxyHops <= 0 {
			return next
		}

		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if ip, ok := forwardedIP(r.Header.Values(xForwardedFor), trustedProxyHops); ok {
				r.RemoteAddr = ip
			}
			next.ServeHTTP(w, r)
		})
	}
}

// forwardedIP возвращает hops-й элемент справа из значений X-Forwarded-For,
// если это IP-адрес («адрес:порт» и «[адрес]:порт» тоже принимаются, порт
// отбрасывается). Идёт справа налево без лишних выделений памяти.
func forwardedIP(values []string, hops int) (string, bool) {
	n := 0
	for i := len(values) - 1; i >= 0; i-- {
		v := values[i]
		for {
			idx := strings.LastIndexByte(v, ',')
			n++
			if n == hops {
				return parseIP(v[idx+1:])
			}
			if idx < 0 {
				break
			}
			v = v[:idx]
		}
	}

	return "", false
}

// parseIP разбирает «адрес», «адрес:порт» или «[адрес]:порт» и возвращает
// адрес без порта; IPv4-in-IPv6 приводится к IPv4.
func parseIP(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if addr, err := netip.ParseAddr(s); err == nil {
		return addr.Unmap().String(), true
	}
	if ap, err := netip.ParseAddrPort(s); err == nil {
		return ap.Addr().Unmap().String(), true
	}

	return "", false
}

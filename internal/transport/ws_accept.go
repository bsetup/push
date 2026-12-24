package transport

import (
	"context"
	"net/http"
)

type subprotocolKey struct{}

// Подпротокол разбирается один раз: заголовок приходит до проверки подписи.
func withSubprotocol(r *http.Request, subprotocol string) *http.Request {
	if subprotocol == "" {
		return r
	}
	return r.WithContext(context.WithValue(r.Context(), subprotocolKey{}, subprotocol))
}

func subprotocolOf(r *http.Request) string {
	subprotocol, _ := r.Context().Value(subprotocolKey{}).(string)
	return subprotocol
}

func offered(r *http.Request) []string {
	if subprotocol := subprotocolOf(r); subprotocol != "" {
		return []string{subprotocol}
	}
	return nil
}

// Библиотека принимает только версию 13 и HTTP/1.1; ws допускает больше (ADR-0052).
// Ей передаётся только выбранный подпротокол, чтобы не разбирать весь заголовок снова.
func acceptable(r *http.Request) *http.Request {
	subprotocol := subprotocolOf(r)
	if joinedHeader(r, "Sec-WebSocket-Version") == "13" && r.ProtoAtLeast(1, 1) && onlyOffered(r, subprotocol) {
		return r
	}
	r = r.Clone(r.Context())
	r.Header.Set("Sec-WebSocket-Version", "13")
	r.Proto, r.ProtoMajor, r.ProtoMinor = "HTTP/1.1", 1, 1
	if subprotocol == "" {
		r.Header.Del(headerWSProtocol)
	} else {
		r.Header.Set(headerWSProtocol, subprotocol)
	}
	return r
}

func onlyOffered(r *http.Request, subprotocol string) bool {
	values := r.Header.Values(headerWSProtocol)
	if subprotocol == "" {
		return len(values) == 0
	}
	return len(values) == 1 && values[0] == subprotocol
}

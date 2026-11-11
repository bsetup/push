package transport

import (
	"context"
	"net/http"
)

// Запрос апгрейда глазами библиотеки WebSocket: что разобрал сторож
// рукопожатия и в каком виде запрос уходит в websocket.Accept.

// subprotocolKey — ключ контекста запроса апгрейда: подпротокол, который
// разобрал сторож рукопожатия.
type subprotocolKey struct{}

// withSubprotocol передаёт обработчику апгрейда первый предложенный
// подпротокол, разобранный сторожем рукопожатия (handshakeVerdict). Заголовок
// Sec-WebSocket-Protocol приходит до проверки подписи, и длину его держит
// только max_header_bytes, а разбор в карту повторов стоит памяти, кратной
// числу токенов: он делается один раз на апгрейд, а не сторожем, обработчиком
// и библиотекой по очереди (СК-204). Пустое значение — подпротокол не
// предложен.
func withSubprotocol(r *http.Request, subprotocol string) *http.Request {
	if subprotocol == "" {
		return r
	}
	return r.WithContext(context.WithValue(r.Context(), subprotocolKey{}, subprotocol))
}

// subprotocolOf — подпротокол, разобранный сторожем рукопожатия; пустая
// строка — не предложен.
func subprotocolOf(r *http.Request) string {
	subprotocol, _ := r.Context().Value(subprotocolKey{}).(string)
	return subprotocol
}

// offered — подпротокол, который ответ на апгрейд назовёт: первый
// предложенный клиентом, если он есть.
func offered(r *http.Request) []string {
	if subprotocol := subprotocolOf(r); subprotocol != "" {
		return []string{subprotocol}
	}
	return nil
}

// acceptable — запрос в том виде, в котором его примет библиотека. Версию,
// которую ws принимает иначе чем «13» (8, «13.0», «0xd» — сторож рукопожатия
// уже проверил, что Number() JS даёт 8 или 13), библиотека знает только как
// «13» и отвечала бы 400 (аудит П2-09): кадры у версий 8 и 13 одни, и ws их не
// различает. Апгрейд по HTTP/1.0 ws тоже принимает, а библиотека отвечала бы
// 426. Строку статуса 101 net/http при этом пишет версией исходного запроса —
// «HTTP/1.0 101», а ws пишет «HTTP/1.1 101»; клиент WebSocket смотрит на код и
// заголовки (ADR-0052).
//
// Подпротоколы библиотека разбирает сама, ещё одним проходом по заголовку
// целиком, а выбирает из них тот, что назовёт ответ (offered): ей достаётся
// заголовок из него одного — ответ тот же, прохода нет (СК-204).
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

// onlyOffered — заголовок подпротоколов уже состоит из того одного, что
// назовёт ответ, или его нет вовсе.
func onlyOffered(r *http.Request, subprotocol string) bool {
	values := r.Header.Values(headerWSProtocol)
	if subprotocol == "" {
		return len(values) == 0
	}
	return len(values) == 1 && values[0] == subprotocol
}

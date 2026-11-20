package transport

import (
	"context"
	"log/slog"
	"net/http"
	"strings"

	"bsetup-push/internal/config"
)

// Префикс арендатора /<id>/ в пути запроса (FR-65, ADR-0078). Роутер срезает
// его после проверки каноничности и до сопоставления: апгрейду, маршрутам,
// разбору query и сторожу рукопожатия запрос виден таким же, как без префикса,
// а id арендатора едет в контексте до определения арендатора (route).

// prefixKey — ключ контекста запроса со срезанным префиксом: id арендатора.
type prefixKey struct{}

// splitPrefix делит request-target на первый сегмент пути и остаток за ним —
// с «/», которым остаток начинается, и с query. Сегмент есть, только если за
// ним в пути до «?» стоит «/»: у /<id> и /<id>?… префикса нет. Request-target
// к этому моменту канонический (nonCanonical): путь начинается с «/», а у
// OPTIONS * косой черты нет.
func splitPrefix(target string) (segment, rest string, ok bool) {
	path, _, _ := strings.Cut(target, "?")
	segment, _, ok = strings.Cut(strings.TrimPrefix(path, "/"), "/")
	if !ok {
		return "", "", false
	}
	return segment, target[1+len(segment):], true
}

// strip срезает префикс арендатора — ровно один и только сегмент, который
// реестр знает как id арендатора действующего снимка, включённого или
// отключённого, с учётом регистра (tenant.KeyResolver.Known). Снимок
// спрашивается на каждом запросе: арендатор, добавленный перезагрузкой,
// доступен по префиксу без перезапуска. Остальные запросы проходят как есть.
func (rt *router) strip(r *http.Request) *http.Request {
	segment, rest, ok := splitPrefix(target(r))
	if !ok || !rt.known(segment) {
		return r
	}
	return withPrefix(r, segment, rest)
}

// withPrefix — запрос с остатком rest вместо request-target и сегментом в
// контексте: поверхностная копия, как у withSubprotocol. r.URL не трогается —
// target, rawPath, searchParams и сторож рукопожатия читают RequestURI, а
// исходный запрос остаётся у net/http нетронутым.
func withPrefix(r *http.Request, segment, rest string) *http.Request {
	r = r.WithContext(context.WithValue(r.Context(), prefixKey{}, segment))
	r.RequestURI = rest
	return r
}

// tenantPrefix — id арендатора, чей префикс роутер срезал с пути запроса;
// пустая строка — префикса не было.
func tenantPrefix(r *http.Request) string {
	segment, _ := r.Context().Value(prefixKey{}).(string)
	return segment
}

// loggedPath — путь запроса для записи об отказе: исходный, вместе со срезанным
// префиксом (по остатку эксплуатант не нашёл бы запрос в журнале прокси),
// без userinfo (withoutUserinfo) и не длиннее maxLoggedPath байт.
func loggedPath(r *http.Request) string {
	path := withoutUserinfo(rawPath(r))
	if segment := tenantPrefix(r); segment != "" {
		path = "/" + segment + path
	}
	if len(path) > maxLoggedPath {
		path = path[:maxLoggedPath]
	}
	return path
}

// missed разбирает запрос, не нашедший маршрута: первый сегмент пути похож на
// id арендатора, но в снимке его нет, а остаток нашёл бы маршрут (routed). Это
// опечатка в префиксе (в shared_server_address или path_to_* портала): ответ
// на неё обычный, как на запрос без маршрута, но о ней сообщает
// unknownPrefix. Срезанный известный префикс опечаткой не бывает: у него не
// нашёл маршрута сам остаток.
func (rt *router) missed(r *http.Request, routed func(*http.Request) bool) {
	if tenantPrefix(r) != "" {
		return
	}
	segment, rest, ok := splitPrefix(target(r))
	if ok && config.CheckTenantID(segment) == nil && routed(withPrefix(r, segment, rest)) {
		rt.unknownPrefix(r, segment)
	}
}

// reportUnknownPrefix — след неизвестного префикса (ADR-0078, п. 4): счётчик
// видит каждый запрос, журнал — одну запись на окно по постоянному ключу.
// Сегмент в ключ не входит: иначе сканер, перебирающий сегменты, получал бы
// по записи на каждый. Длину сегмента держит грамматика id
// (config.MaxTenantIDLength), пути — loggedPath.
func (s *Server) reportUnknownPrefix(r *http.Request, segment string) {
	s.metrics.TenantPrefixUnknown()
	ctx := withRequestID(r.Context(), s.log, newRequestID())
	s.repeats.Log(ctx, Logger(ctx), slog.LevelWarn, "prefix-unknown", "префикс пути не называет ни одного арендатора",
		slog.String("method", r.Method), slog.String("path", loggedPath(r)), slog.String("prefix", segment),
		slog.String("client", clientText(clientAddr(r, s.trusted))))
}

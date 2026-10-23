"""Мутанты транспорта (аудит П11, ручные точки — gremlins на пакете не
справился): роутер, цепочка обработки, маршруты pub и sub. Выживший мутант —
дыра в тестах (docs/plans/02-audit.md, П11-08)."""
MUTANTS = []
def add(id, edits, run=None):
    d = {'id': id, 'pkg': 'transport', 'edits': edits}
    if run:
        d['run'] = run
    MUTANTS.append(d)
X = 'internal/transport/'
add('X01-sub-no-signature', [[X+'handler_sub.go', 'ParseChannelID(query.Get(paramChannelID), true)', 'ParseChannelID(query.Get(paramChannelID), false)']])
add('X02-pub-requires-signature', [[X+'handler_pub.go', 'ParseChannelID(searchParams(rq.http).Get(paramChannelID), false)', 'ParseChannelID(searchParams(rq.http).Get(paramChannelID), true)']])
add('X03-payload-boundary', [[X+'chain.go', 'if r.ContentLength > limit {', 'if r.ContentLength >= limit {']])
# X04 до шага 24 менял ветку «max_payload <= 0 — без предела», мёртвую с шага
# 22 (валидатор требует max_payload > 0); ветка удалена, мутант перенацелен
# на дочитывание тела до 413 (П2-05).
add('X04-413-without-draining-body', [[X+'chain.go', '		s.drain(w, r, limit+1)\n', '']])
add('X05-no-maxbytesreader', [[X+'chain.go', '	r.Body = http.MaxBytesReader(w, r.Body, limit)\n', '']])
add('X06-jsonrpc-not-rejected', [[X+'chain.go', 'case q.Get(paramJSONRPC) == "true":', 'case false:']])
add('X07-token-not-rejected', [[X+'chain.go', 'case q.Get(paramToken) != "":', 'case false:']])
# X08 до шага 24 снимал признак preflight с проверки OPTIONS в обвязке —
# эквивалентный мутант: OPTIONS роутер отдаёт только маршруту sub. Признак
# удалён, мутант перенацелен на сам ключ роутера: OPTIONS на pub.
add('X08-preflight-on-pub', [[X+'transport.go', 'rt.add(s.paths.Pub, s.route(specPub, s.handleChannelStats), http.MethodGet)', 'rt.add(s.paths.Pub, s.route(specPub, s.handleChannelStats), http.MethodGet, http.MethodOptions)']])
add('X09-ratelimit-off', [[X+'chain.go', '		if sp.limited {', '		if false {']])
add('X10-tenant-payload-ignored', [[X+'chain.go', 'limit := int64(s.core.MaxPayload(tn))', 'limit := int64(s.core.MaxPayload(nil))']])
add('X11-v5-before-413', [[X+'chain.go', '		if !s.checkPayload(w, r, log, sp, tn) {\n			return\n		}\n		if s.rejectProtocolV5(w, r, log, sp, client) {\n			return\n		}', '		if s.rejectProtocolV5(w, r, log, sp, client) {\n			return\n		}\n		if !s.checkPayload(w, r, log, sp, tn) {\n			return\n		}']])
# X12 до шага 24 ставил ограничитель частоты раньше отказа арендатора —
# эквивалентный мутант: Resolve не возвращает арендатора вместе с отказом, а
# корзина ключуется арендатором. Перенацелен на соседний порядок: ограничитель
# раньше признака протокола v5.
# Шаг 27: X12 и X26 перенесены на текст после круга исправлений шага 26 (запись
# «публикация доверенного маршрута отвергнута» в ограничителе и в publish) — до
# переноса оба были «не применены», и transport давал 53 из 55.
add('X12-ratelimit-before-v5', [[X+'chain.go', '\t\tif s.rejectProtocolV5(w, r, log, sp, client) {', '\t\tif sp.limited && tn != nil {\n\t\t\tif err := s.core.Allow(tn, sp.class, clientKey(client)); err != nil {\n\t\t\t\tif sp.name == config.RoutePub && r.Method == http.MethodPost {\n\t\t\t\t\ts.publicationRefused(r, log, tn, client, err)\n\t\t\t\t}\n\t\t\t\ts.fail(w, log, err)\n\t\t\t\treturn\n\t\t\t}\n\t\t}\n\t\tif s.rejectProtocolV5(w, r, log, sp, client) {'], [X+'chain.go', '\t\tif sp.limited {\n\t\t\tif err := s.core.Allow(tn, sp.class, clientKey(client)); err != nil {\n\t\t\t\tif sp.name == config.RoutePub && r.Method == http.MethodPost {\n\t\t\t\t\ts.publicationRefused(r, log, tn, client, err)\n\t\t\t\t}\n\t\t\t\ts.fail(w, log, err)\n\t\t\t\treturn\n\t\t\t}\n\t\t}\n\n\t\tif err := h(', '\n\t\tif err := h(']])
add('X13-ws-prefix-match', [[X+'handshake.go', '	case rawPath(r) != path:', '	case !strings.HasPrefix(rawPath(r), path):']])
add('X14-route-by-decoded-path', [[X+'router.go', 'strings.HasPrefix(target(r), e.path)', 'strings.HasPrefix(r.URL.Path, e.path)']])
# X15 до шага 24 делал метод чувствительным к регистру — теперь это и есть
# поведение: строчный метод отвергает сторож разборщика Node (parser.go), и
# мутант перенацелен на него — сторож без учёта регистра.
add('X15-parser-method-casefold', [[X+'parser.go', '	if !nodeMethods[r.Method] {', '	if !nodeMethods[strings.ToUpper(r.Method)] {'], [X+'parser.go', 'import (\n	"log/slog"', 'import (\n	"strings"\n	"log/slog"']])
add('X16-connection-token-no-trim', [[X+'handshake.go', 'if strings.EqualFold(strings.TrimSpace(token), "upgrade") {', 'if strings.EqualFold(token, "upgrade") {']])
add('X17-binarymode-casefold', [[X+'chain.go', 'return searchParams(r).Get(paramBinaryMode) == "true"', 'return strings.EqualFold(searchParams(r).Get(paramBinaryMode), "true")'], [X+'chain.go', 'import (\n	"errors"', 'import (\n	"strings"\n	"errors"']])
add('X18-timeout-always-reads-store', [[X+'handler_sub_timeout.go', '	if cursor != nil {\n		// С курсором', '	if false {\n		// С курсором']])
add('X19-lastid-by-order', [[X+'handler_sub.go', '		if id.Compare(last) > 0 {\n			last = id\n		}\n	}\n	return last\n}', '		last = id\n	}\n	return last\n}']])
add('X20-legacy-last-by-order', [[X+'handler_sub.go', '		if id.Compare(last) > 0 {\n			last = id\n		}\n	}\n	return protocol.LegacyEncoder', '		last = id\n	}\n	return protocol.LegacyEncoder']])
add('X21-pub-private-as-public', [[X+'handler_pub.go', 'out = append(out, &pb.Receiver{Id: ref.Private.Bytes(), IsPrivate: true})', 'out = append(out, &pb.Receiver{Id: ref.Private.Bytes()})']])
add('X22-pub-drop-public', [[X+'handler_pub.go', '		if ref.HasPublic {\n			out = append(out, &pb.Receiver{Id: ref.Public.Bytes()})\n		}\n', '']])
add('X23-expiry-overflow-boundary', [[X+'handler_pub.go', 'if value > (math.MaxUint32-digit)/10 {', 'if value >= (math.MaxUint32-digit)/10 {']])
add('X24-sub-no-unsubscribe', [[X+'handler_sub.go', '	defer s.core.Unsubscribe(sub.Conn)\n', '	_ = sub.Conn\n']])
add('X25-cursor-garbage-is-zero-cursor', [[X+'handler_sub.go', '			slog.String("transport", transport), slog.String("cursor", cursor), slog.Int("length", len(raw)))\n		return nil', '			slog.String("transport", transport), slog.String("cursor", cursor), slog.Int("length", len(raw)))\n		return &protocol.MessageID{}']])
add('X26-pub-ack-after-publish', [[X+'handler_pub.go', '\tackReceipt(w, rq.log)\n\n', ''], [X+'handler_pub.go', '\tif err := s.publish(rq, nodeString(body), !protocol.ValidLegacyBody(body)); err != nil &&\n\t\t!s.publicationRefused(rq.http, rq.log, rq.tenant, rq.client, err) {\n\t\tpublishFailed(rq.log, err)\n\t}\n\treturn nil', '\tif err := s.publish(rq, nodeString(body), !protocol.ValidLegacyBody(body)); err != nil &&\n\t\t!s.publicationRefused(rq.http, rq.log, rq.tenant, rq.client, err) {\n\t\tpublishFailed(rq.log, err)\n\t}\n\tackReceipt(w, rq.log)\n\treturn nil']])
add('X27-pub-context-cancellable', [[X+'handler_pub.go', 'ctx := context.WithoutCancel(rq.http.Context())', 'ctx := context.Context(rq.http.Context())']])
# X28 до шага 24 был неприменимым по смыслу: подмена давала тот же код
# (закрывающая скобка исходного if закрывала вставленный if false). Отказ
# арендатора теперь глотается по-настоящему.
add('X28-tenant-err-swallowed', [[X+'chain.go', '		if tenantErr != nil {\n			// Отказ', '		if tenantErr != nil && false {\n			// Отказ']])
add('X29-expiry-sign-ignored', [[X+'handler_pub.go', 'if raw == "" || raw[0] == \'-\' {', 'if raw == "" {'], [X+'handler_pub.go', 'strings.TrimPrefix(raw, "+")', 'strings.TrimLeft(raw, "+-")']])
# Канонический request-target (шаг 17, ADR-0033, аудит П3-01).
add('X30-target-not-checked', [[X+'router.go', '	if reason := nonCanonical(r); reason != "" {', '	if reason := nonCanonical(r); reason != "" && false {']])
add('X31-query-checked-too', [[X+'target.go', '	if err := config.CheckPath(rawPath(r)); err != nil {', '	if err := config.CheckPath(target(r)); err != nil {']])
add('X32-options-star-refused', [[X+'target.go', '	if r.Method == http.MethodOptions && target(r) == "*" {', '	if false {']])
add('X33-upgrade-refused-as-text', [[X+'target.go', '	if isWebSocketUpgrade(r) {\n		writeHandshakeRefusal(w,', '	if false {\n		writeHandshakeRefusal(w,']])
# Шаг 24: паритет провода — разборщик, апгрейд, query, 413, курсор, порядок.
add('X34-parser-gate-off', [[X+'router.go', '	if reason, text := unparsable(r); reason != "" {', '	if reason, text := unparsable(r); reason != "" && false {']])
add('X35-target-high-bytes-allowed', [[X+'parser.go', 'if c := t[i]; c < 0x21 || c > 0x7e {', 'if c := t[i]; c < 0x21 {']])
add('X36-upgrade-gate-off', [[X+'router.go', '	if rt.upgradeHandler != nil && nodeUpgrade(r) {', '	if rt.upgradeHandler != nil && nodeUpgrade(r) && false {']])
add('X37-handshake-any-method', [[X+'handshake.go', '	case r.Method != http.MethodGet:', '	case false:']])
add('X38-handshake-any-protocol', [[X+'handshake.go', '	case !upgradesToWebSocket(r):', '	case false:']])
add('X39-query-go-semantics', [[X+'nodetext.go', '	parts := strings.SplitN(target(r), "?", 3)\n', '	if true {\n		return r.URL.Query()\n	}\n	parts := strings.SplitN(target(r), "?", 3)\n']])
add('X40-expiry-nbsp-not-space', [[X+'handler_pub.go', "	for raw != \"\" && (raw[0] == 0xa0 || raw[0] == ' ' || raw[0] == '\\t') {", "	for raw != \"\" && raw[0] == 0xa0 && false {"]])
add('X41-zero-cursor-is-absent', [[X+'handler_sub.go', '	return &id, nil\n}', '	if id.IsZero() {\n		return nil, nil\n	}\n	return &id, nil\n}']])
add('X42-ws-4012-after-decode', [[X+'ws_reader.go', '	if w.rq.trust == push.Untrusted && w.sender.IsZero() {', '	if false {']])
# Круг исправлений 1 шага 24: метрика и CONNECT сторожа разборщика, ключ и
# версия рукопожатия в порядке ws, «%» с одной hex-цифрой (мутант M04
# рецензии).
add('X43-handshake-any-key', [[X+'handshake.go', '	case !wsKeyRe.MatchString(joinedHeader(r, "Sec-WebSocket-Key")):', '	case false:']])
add('X44-handshake-any-version', [[X+'handshake.go', '	case !wsVersionAccepted(joinedHeader(r, "Sec-WebSocket-Version")):', '	case false:']])
add('X45-percent-one-hex-digit', [[X+'nodetext.go', ' && isHex(s[i+1]) && isHex(s[i+2]):', ' && isHex(s[i+1]):']])
add('X46-unparsable-not-counted', [[X+'parser.go', '	s.metrics.RequestUnparsable(reason)\n', '']])
add('X47-connect-answered', [[X+'parser.go', '	if reason == UnparsableConnect {', '	if false {']])
# Круг исправлений 2 шага 24: заголовок Sec-WebSocket-Version у отказа по
# версии, ключ раньше версии, повторы Upgrade склеиваются, регистр в Upgrade —
# только ASCII.
add('X48-version-refusal-without-header', [[X+'target.go', '		h.Set("Sec-WebSocket-Version", wsVersions)\n', '']])
add('X49-handshake-version-before-key', [[X+'handshake.go', '	case !wsKeyRe.MatchString(joinedHeader(r, "Sec-WebSocket-Key")):\n		return http.StatusBadRequest, "Missing or invalid Sec-WebSocket-Key header"\n	case !wsVersionAccepted(joinedHeader(r, "Sec-WebSocket-Version")):\n		return http.StatusBadRequest, wsVersionRefusal\n', '	case !wsVersionAccepted(joinedHeader(r, "Sec-WebSocket-Version")):\n		return http.StatusBadRequest, wsVersionRefusal\n	case !wsKeyRe.MatchString(joinedHeader(r, "Sec-WebSocket-Key")):\n		return http.StatusBadRequest, "Missing or invalid Sec-WebSocket-Key header"\n']])
add('X50-upgrade-first-value', [[X+'handshake.go', '	got := joinedHeader(r, "Upgrade")', '	got := r.Header.Get("Upgrade")']])
add('X51-upgrade-unicode-fold', [[X+'handshake.go', '	got := joinedHeader(r, "Upgrade")\n', '	got := joinedHeader(r, "Upgrade")\n	if strings.EqualFold(got, want) {\n		return true\n	}\n']])
# Шаг 26 (П2-09): остаток паритета рукопожатия — подпротоколы по грамматике ws,
# первый предложенный — в ответе, версия и HTTP/1.0, которые ws принимает.
add('X52-handshake-any-subprotocol', [[X+'handshake.go', '	if _, ok := firstSubprotocol(r); !ok {', '	if _, ok := firstSubprotocol(r); false && !ok {']])
add('X53-subprotocol-not-echoed', [[X+'handler_ws.go', '		Subprotocols: offered(rq.http),', '		Subprotocols: nil,']])
add('X54-version-not-normalized', [[X+'handler_ws.go', '	if joinedHeader(r, "Sec-WebSocket-Version") == "13" && r.ProtoAtLeast(1, 1) {', '	if true {']])
add('X55-subprotocol-duplicates-allowed', [[X+'handshake.go', '		if seen[p] {\n			return false\n		}\n', '']])
# Финальная проверка: прореживание недоверенных путей (Ф-В3) и отказ исполнения
# смешанного батча — без второй записи error (Ф-П1).
add('X56-not-executed-logged-twice', [[X+'chain.go', '	if errors.Is(err, push.ErrNotExecuted) {\n		// Отказ исполнения', '	if false {\n		// Отказ исполнения']])
add('X57-cursor-quoted-whole', [[X+'handler_sub.go', '		if len(cursor) > maxLoggedPath {', '		if false {']])
add('X58-text-frame-not-counted', [[X+'ws_reader.go', '			w.srv.metrics.ClientInputRejected(InputTextFrame)\n', '']])
# Остаток финального круга: ответ по таймауту отдаёт пришедшее за чтение курсора (Ф-В7).
add('X59-timeout-drops-arrived', [[X+'handler_sub_timeout.go', '		if done, err := s.answerArrived(w, rq, conn); done {\n			return err\n		}\n		last = id\n	}', '		last = id\n	}']])
add('X60-arrived-after-resync', [[X+'connection.go', '	if reason.Code() != 0 || reason == hub.ReasonResync {', '	if reason.Code() != 0 {']])

# Последний круг класса Ф-В7: исходы ожидания партии в ответе по таймауту — как у Next.
add('X61-arrived-overflow-dropped', [[X+'connection.go', '	if reason.Code() != 0 || reason == hub.ReasonResync {', '	if reason != hub.ReasonActive {']])
add('X62-arrived-eviction-gives-message', [[X+'connection.go', '	if reason.Code() != 0 || reason == hub.ReasonResync {', '	if reason == hub.ReasonResync {']])
add('X63-shutdown-drops-arrived', [[X+'handler_sub_timeout.go', '		if done, err := s.answerArrived(w, rq, conn); done {\n			return err\n		}\n		last = id\n	case rq', '		last = id\n	case rq']])

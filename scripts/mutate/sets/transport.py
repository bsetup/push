"""Мутанты транспорта (ручные точки — gremlins на пакете не справился): роутер,
цепочка обработки, маршруты pub и sub. Выживший мутант — дыра в тестах."""
MUTANTS = []
def add(id, edits, run=None):
    d = {'id': id, 'pkg': 'transport', 'edits': edits}
    if run:
        d['run'] = run
    MUTANTS.append(d)
X = 'internal/transport/'
add('X01-sub-no-signature', [[X+'handler_sub.go', 'ParseChannelID(channels, true)', 'ParseChannelID(channels, false)']])
add('X02-pub-requires-signature', [[X+'handler_pub.go', 'ParseChannelID(rq.query.Get(paramChannelID), false)', 'ParseChannelID(rq.query.Get(paramChannelID), true)']])
add('X03-payload-boundary', [[X+'chain.go', 'if r.ContentLength > limit {', 'if r.ContentLength >= limit {']])
# X04 раньше менял ветку «max_payload <= 0 — без предела», мёртвую (валидатор
# требует max_payload > 0); ветка удалена, мутант перенацелен на дочитывание
# тела до 413.
add('X04-413-without-draining-body', [[X+'chain.go', '		s.drain(w, r, limit+1)\n', '']])
add('X05-no-maxbytesreader', [[X+'chain.go', '	r.Body = http.MaxBytesReader(w, r.Body, limit)\n', '']])
add('X06-jsonrpc-not-rejected', [[X+'chain.go', 'case q.Get(paramJSONRPC) == "true":', 'case false:']])
add('X07-token-not-rejected', [[X+'chain.go', 'case q.Get(paramToken) != "":', 'case false:']])
# X08 раньше снимал признак preflight с проверки OPTIONS в обвязке —
# эквивалентный мутант: OPTIONS роутер отдаёт только маршруту sub. Признак
# удалён, мутант перенацелен на сам ключ роутера: OPTIONS на pub.
add('X08-preflight-on-pub', [[X+'transport.go', 'rt.add(s.paths.Pub, s.route(specPub, s.handleChannelStats), http.MethodGet)', 'rt.add(s.paths.Pub, s.route(specPub, s.handleChannelStats), http.MethodGet, http.MethodOptions)']])
add('X09-ratelimit-off', [[X+'chain.go', '		if sp.limited {', '		if false {']])
add('X10-tenant-payload-ignored', [[X+'chain.go', 'limit := int64(s.core.MaxPayload(rq.tenant))', 'limit := int64(s.core.MaxPayload(nil))']])
add('X11-v5-before-413', [[X+'chain.go', '		if !s.checkPayload(w, rq) {\n			return\n		}\n		if s.rejectProtocolV5(w, rq, sp) {\n			return\n		}', '		if s.rejectProtocolV5(w, rq, sp) {\n			return\n		}\n		if !s.checkPayload(w, rq) {\n			return\n		}']])
# X12 прежде ставил ограничитель частоты до отказа арендатора —
# эквивалентный мутант: Resolve не возвращает арендатора вместе с отказом, а
# корзина ключуется арендатором. Перенацелен на соседний порядок: ограничитель
# раньше признака протокола v5.
add('X12-ratelimit-before-v5', [[X+'chain.go', '\t\tif s.rejectProtocolV5(w, rq, sp) {', '\t\tif sp.limited && rq.tenant != nil {\n\t\t\tif err := s.core.Allow(rq.tenant, sp.class, clientKey(rq.client)); err != nil {\n\t\t\t\ts.rateLimited(rq, sp, err)\n\t\t\t\twriteCode(w, failCode(rq.log, err))\n\t\t\t\treturn\n\t\t\t}\n\t\t}\n\t\tif s.rejectProtocolV5(w, rq, sp) {'], [X+'chain.go', '\t\tif sp.limited {\n\t\t\tif err := s.core.Allow(rq.tenant, sp.class, clientKey(rq.client)); err != nil {\n\t\t\t\ts.rateLimited(rq, sp, err)\n\t\t\t\twriteCode(w, failCode(rq.log, err))\n\t\t\t\treturn\n\t\t\t}\n\t\t}\n\n\t\tif err := h(', '\n\t\tif err := h(']])
add('X13-ws-prefix-match', [[X+'handshake.go', '	case rawPath(r) != path:', '	case !strings.HasPrefix(rawPath(r), path):']])
add('X14-route-by-decoded-path', [[X+'router.go', 'strings.HasPrefix(target(r), e.path)', 'strings.HasPrefix(r.URL.Path, e.path)']])
# X15 раньше делал метод чувствительным к регистру — теперь это и есть
# поведение: строчный метод отвергает сторож разборщика Node (parser.go), и
# мутант перенацелен на него — сторож без учёта регистра.
add('X15-parser-method-casefold', [[X+'parser.go', '	if !nodeMethods[r.Method] {', '	if !nodeMethods[strings.ToUpper(r.Method)] {'], [X+'parser.go', 'import (\n	"log/slog"', 'import (\n	"strings"\n	"log/slog"']])
add('X16-connection-token-no-trim', [[X+'handshake.go', 'if strings.EqualFold(strings.TrimSpace(token), "upgrade") {', 'if strings.EqualFold(token, "upgrade") {']])
add('X17-binarymode-casefold', [[X+'chain.go', 'return q.Get(paramBinaryMode) == "true"', 'return strings.EqualFold(q.Get(paramBinaryMode), "true")'], [X+'chain.go', 'import (\n	"log/slog"', 'import (\n	"strings"\n	"log/slog"']])
add('X18-timeout-always-reads-store', [[X+'handler_sub_timeout.go', '	if cursor != nil {\n		// С курсором', '	if false {\n		// С курсором']])
add('X19-lastid-by-order', [[X+'handler_sub.go', '		if id.Compare(last) > 0 {\n			last = id\n		}\n	}\n	return last\n}', '		last = id\n	}\n	return last\n}']])
add('X20-legacy-last-by-order', [[X+'handler_sub.go', '		if id.Compare(last) > 0 {\n			last = id\n		}\n	}\n	return protocol.LegacyEncoder', '		last = id\n	}\n	return protocol.LegacyEncoder']])
add('X21-pub-private-as-public', [[X+'handler_pub.go', 'out = append(out, &pb.Receiver{Id: ref.Private.Bytes(), IsPrivate: true})', 'out = append(out, &pb.Receiver{Id: ref.Private.Bytes()})']])
add('X22-pub-drop-public', [[X+'handler_pub.go', '		if ref.HasPublic {\n			out = append(out, &pb.Receiver{Id: ref.Public.Bytes()})\n		}\n', '']])
add('X23-expiry-overflow-boundary', [[X+'handler_pub.go', 'if value > (math.MaxUint32-digit)/10 {', 'if value >= (math.MaxUint32-digit)/10 {']])
add('X24-sub-no-unsubscribe', [[X+'handler_sub.go', '	defer s.core.Unsubscribe(sub.Conn)\n', '	_ = sub.Conn\n']])
add('X25-cursor-garbage-is-zero-cursor', [[X+'handler_sub.go', '			slog.String("transport", transport), slog.String("cursor", cursor), slog.Int("length", len(raw)))\n		return nil', '			slog.String("transport", transport), slog.String("cursor", cursor), slog.Int("length", len(raw)))\n		return &protocol.MessageID{}']])
add('X26-pub-ack-after-publish', [[X+'handler_pub.go', '\tackReceipt(w, rq.log)\n\n', ''], [X+'handler_pub.go', '\tif err := s.publish(rq, nodeString(body)); err != nil &&\n\t\t!s.publicationRefused(rq, err) {\n\t\tpublishFailed(rq.log, err)\n\t}\n\treturn nil', '\tif err := s.publish(rq, nodeString(body)); err != nil &&\n\t\t!s.publicationRefused(rq, err) {\n\t\tpublishFailed(rq.log, err)\n\t}\n\tackReceipt(w, rq.log)\n\treturn nil']])
add('X27-pub-context-cancellable', [[X+'handler_pub.go', 'ctx := context.WithoutCancel(rq.http.Context())', 'ctx := context.Context(rq.http.Context())']])
# X28 раньше был неприменимым по смыслу: подмена давала тот же код
# (закрывающая скобка исходного if закрывала вставленный if false). Отказ
# арендатора теперь глотается по-настоящему.
add('X28-tenant-err-swallowed', [[X+'chain.go', '		if tenantErr != nil {\n			// Отказ', '		if tenantErr != nil && false {\n			// Отказ']])
add('X29-expiry-sign-ignored', [[X+'handler_pub.go', 'if raw == "" || raw[0] == \'-\' {', 'if raw == "" {'], [X+'handler_pub.go', 'strings.TrimPrefix(raw, "+")', 'strings.TrimLeft(raw, "+-")']])
# Канонический request-target (ADR-0033).
add('X30-target-not-checked', [[X+'router.go', '	if reason := nonCanonical(r); reason != "" {', '	if reason := nonCanonical(r); reason != "" && false {']])
add('X31-query-checked-too', [[X+'target.go', '	if err := config.CheckPath(rawPath(r)); err != nil {', '	if err := config.CheckPath(target(r)); err != nil {']])
add('X32-options-star-refused', [[X+'target.go', '	if r.Method == http.MethodOptions && target(r) == "*" {', '	if false {']])
add('X33-upgrade-refused-as-text', [[X+'target.go', '	if isWebSocketUpgrade(r) {\n		writeHandshakeRefusal(w,', '	if false {\n		writeHandshakeRefusal(w,']])
# Паритет провода — разборщик, апгрейд, query, 413, курсор, порядок.
add('X34-parser-gate-off', [[X+'router.go', '	if reason, text := unparsable(r); reason != "" {', '	if reason, text := unparsable(r); reason != "" && false {']])
add('X35-target-high-bytes-allowed', [[X+'parser.go', 'if c := t[i]; c < 0x21 || c > 0x7e {', 'if c := t[i]; c < 0x21 {']])
add('X36-upgrade-gate-off', [[X+'router.go', '	if rt.upgradeHandler != nil && nodeUpgrade(r) {', '	if rt.upgradeHandler != nil && nodeUpgrade(r) && false {']])
add('X37-handshake-any-method', [[X+'handshake.go', '	case r.Method != http.MethodGet:', '	case false:']])
add('X38-handshake-any-protocol', [[X+'handshake.go', '	case !upgradesToWebSocket(r):', '	case false:']])
add('X39-query-go-semantics', [[X+'nodetext.go', '	parts := strings.SplitN(target(r), "?", 3)\n', '	if true {\n		return r.URL.Query()\n	}\n	parts := strings.SplitN(target(r), "?", 3)\n']])
add('X40-expiry-nbsp-not-space', [[X+'handler_pub.go', "	for raw != \"\" && (raw[0] == 0xa0 || raw[0] == ' ' || raw[0] == '\\t') {", "	for raw != \"\" && raw[0] == 0xa0 && false {"]])
add('X41-zero-cursor-is-absent', [[X+'handler_sub.go', '	return &id, nil\n}', '	if id.IsZero() {\n		return nil, nil\n	}\n	return &id, nil\n}']])
add('X42-ws-4012-after-decode', [[X+'ws_reader.go', '	if w.rq.trust == push.Untrusted && w.sender.IsZero() {', '	if false {']])
# Метрика и CONNECT сторожа разборщика, ключ и версия рукопожатия в порядке ws,
# «%» с одной hex-цифрой.
add('X43-handshake-any-key', [[X+'handshake.go', '	case !wsKeyRe.MatchString(joinedHeader(r, "Sec-WebSocket-Key")):', '	case false:']])
add('X44-handshake-any-version', [[X+'handshake.go', '	case !wsVersionAccepted(joinedHeader(r, "Sec-WebSocket-Version")):', '	case false:']])
add('X45-percent-one-hex-digit', [[X+'nodetext.go', ' && isHex(s[i+1]) && isHex(s[i+2]):', ' && isHex(s[i+1]):']])
add('X46-unparsable-not-counted', [[X+'parser.go', '	s.metrics.RequestUnparsable(reason)\n', '']])
add('X47-connect-answered', [[X+'parser.go', '	if reason == UnparsableConnect {', '	if false {']])
# Заголовок Sec-WebSocket-Version у отказа по
# версии, ключ раньше версии, повторы Upgrade склеиваются, регистр в Upgrade —
# только ASCII.
add('X48-version-refusal-without-header', [[X+'target.go', '		h.Set("Sec-WebSocket-Version", wsVersions)\n', '']])
add('X49-handshake-version-before-key', [[X+'handshake.go', '	case !wsKeyRe.MatchString(joinedHeader(r, "Sec-WebSocket-Key")):\n		return http.StatusBadRequest, "Missing or invalid Sec-WebSocket-Key header", ""\n	case !wsVersionAccepted(joinedHeader(r, "Sec-WebSocket-Version")):\n		return http.StatusBadRequest, wsVersionRefusal, ""\n', '	case !wsVersionAccepted(joinedHeader(r, "Sec-WebSocket-Version")):\n		return http.StatusBadRequest, wsVersionRefusal, ""\n	case !wsKeyRe.MatchString(joinedHeader(r, "Sec-WebSocket-Key")):\n		return http.StatusBadRequest, "Missing or invalid Sec-WebSocket-Key header", ""\n']])
add('X50-upgrade-first-value', [[X+'handshake.go', '	got := joinedHeader(r, "Upgrade")', '	got := r.Header.Get("Upgrade")']])
add('X51-upgrade-unicode-fold', [[X+'handshake.go', '	got := joinedHeader(r, "Upgrade")\n', '	got := joinedHeader(r, "Upgrade")\n	if strings.EqualFold(got, want) {\n		return true\n	}\n']])
# Остаток паритета рукопожатия — подпротоколы по грамматике ws,
# первый предложенный — в ответе, версия и HTTP/1.0, которые ws принимает.
add('X52-handshake-any-subprotocol', [[X+'handshake.go', '	first, ok := firstSubprotocol(r)\n	if !ok {', '	first, ok := firstSubprotocol(r)\n	if false && !ok {']])
add('X53-subprotocol-not-echoed', [[X+'handler_ws.go', '		Subprotocols: offered(rq.http),', '		Subprotocols: nil,']])
add('X54-version-not-normalized', [[X+'ws_accept.go', '	if joinedHeader(r, "Sec-WebSocket-Version") == "13" && r.ProtoAtLeast(1, 1) && onlyOffered(r, subprotocol) {', '	if onlyOffered(r, subprotocol) {']])
add('X55-subprotocol-duplicates-allowed', [[X+'handshake.go', '		if seen[p] {\n			return false\n		}\n', '']])
# Прореживание недоверенных путей и отказ исполнения смешанного батча — без
# второй записи error.
add('X56-not-executed-logged-twice', [[X+'fail.go', '	if errors.Is(err, push.ErrNotExecuted) {\n		// Отказ исполнения', '	if false && errors.Is(err, push.ErrNotExecuted) {\n		// Отказ исполнения']])
add('X57-cursor-quoted-whole', [[X+'handler_sub.go', '		if len(cursor) > maxLoggedPath {', '		if false {']])
add('X58-text-frame-not-counted', [[X+'ws_reader.go', '			w.srv.metrics.ClientInputRejected(InputTextFrame)\n', '']])
# Ответ по таймауту отдаёт пришедшее за чтение курсора.
add('X59-timeout-drops-arrived', [[X+'handler_sub_timeout.go', '		if done, err := s.answerArrived(w, rq, conn); done {\n			return err\n		}\n		last = id\n	}', '		last = id\n	}']])
add('X60-arrived-after-resync', [[X+'connection.go', '	if reason.Code() != 0 || reason == hub.ReasonResync {', '	if reason.Code() != 0 {']])

# Исходы ожидания партии в ответе по таймауту — как у Next.
add('X61-arrived-overflow-dropped', [[X+'connection.go', '	if reason.Code() != 0 || reason == hub.ReasonResync {', '	if reason != hub.ReasonActive {']])
add('X62-arrived-eviction-gives-message', [[X+'connection.go', '	if reason.Code() != 0 || reason == hub.ReasonResync {', '	if reason == hub.ReasonResync {']])
add('X63-shutdown-drops-arrived', [[X+'handler_sub_timeout.go', '		if done, err := s.answerArrived(w, rq, conn); done {\n			return err\n		}\n		last = id\n	case rq', '		last = id\n	case rq']])

# Префикс арендатора /<id>/ (FR-65, ADR-0078): срез после каноничности, только
# сегмента с «/» за ним и только известного id с учётом регистра; учёт
# неизвестного префикса — постоянным ключом, только id-подобного сегмента при
# остатке-маршруте; запись отказа — с исходным путём.
add('X64-strip-before-canonical', [[X+'router.go', '\tboundBody(w, r, rt.bodyTimeout)\n', '\tboundBody(w, r, rt.bodyTimeout)\n\tr = rt.strip(r)\n'], [X+'router.go', '\tr = rt.strip(r)\n\tif rt.upgradeHandler', '\tif rt.upgradeHandler']])
add('X65-strip-without-trailing-slash', [[X+'prefix.go', '\tif !ok {\n\t\treturn "", "", false\n\t}\n\treturn segment, target[1+len(segment):], true', '\treturn segment, target[1+len(segment):], true']])
# Срез любого сегмента ломает все маршруты, и полный прогон пакета ждёт
# тайм-аута; отбор — тесты и фазз префикса, которые его убивают сразу.
add('X66-strip-without-known', [[X+'prefix.go', '\tif !ok || !rt.known(segment) {', '\tif !ok {']], run='Prefix|Canonical')
add('X67-strip-case-insensitive', [[X+'prefix.go', '\tif !ok || !rt.known(segment) {', '\tif !ok || !rt.known(segment) && !rt.known(strings.ToLower(segment)) {']])
add('X68-unknown-prefix-key-with-segment', [[X+'prefix.go', '"prefix-unknown",', '"prefix-unknown/"+segment,']])
add('X69-prefix-not-in-selector', [[X+'chain.go', '\t\t\tPrefix:   tenantPrefix(r),\n', '']])
add('X70-unknown-prefix-not-counted', [[X+'prefix.go', '\ts.metrics.TenantPrefixUnknown()\n', '']])
add('X71-unknown-prefix-any-segment', [[X+'prefix.go', 'ok && config.CheckTenantID(segment) == nil && routed(', 'ok && (config.CheckTenantID(segment) == nil || segment != "") && routed(']])
add('X72-unknown-prefix-after-known-strip', [[X+'prefix.go', '\tif tenantPrefix(r) != "" {\n\t\treturn\n\t}\n', '']])
add('X73-refusal-path-without-prefix', [[X+'prefix.go', '\tif segment := tenantPrefix(r); segment != "" {\n\t\tpath = "/" + segment + path\n\t}\n', '']])
add('X74-unknown-upgrade-by-prefix', [[X+'router.go', '{ return rawPath(r) == rt.upgradePath }', '{ return strings.HasPrefix(rawPath(r), rt.upgradePath) }']])
add('X75-refusal-path-not-clipped', [[X+'prefix.go', '\tif len(path) > maxLoggedPath {', '\tif false {']])

# Защита публикации обычного режима (FR-59, FR-60, ADR-0075): проверка права —
# до ограничителя частоты, на каждой форме маршрута pub, GET тоже; Basic —
# только на доверенном маршруте, логин — селектор; отказ 4026 записывается и
# считается одним следом, отказ арендатора доверенного маршрута — записью по маршруту.
add('X76-publish-auth-after-ratelimit', [[X+'chain.go', '\t\tif s.refusePublisher(w, rq, sp, creds) {\n\t\t\treturn\n\t\t}\n\t\tif sp.limited {', '\t\tif sp.limited {'], [X+'chain.go', '\t\tif err := h(w, rq); err != nil {', '\t\tif s.refusePublisher(w, rq, sp, creds) {\n\t\t\treturn\n\t\t}\n\t\tif err := h(w, rq); err != nil {']])
add('X77-publish-auth-skips-get', [[X+'publish_auth.go', '\tif sp.trust != push.Trusted {\n\t\treturn false\n\t}', '\tif sp.trust != push.Trusted || rq.http.Method == http.MethodGet {\n\t\treturn false\n\t}']])
add('X78-basic-read-on-untrusted', [[X+'publish_auth.go', '\tif rq.trust != push.Trusted {\n\t\treturn tenant.Credentials{}\n\t}\n', '']])
add('X79-login-not-in-selector', [[X+'chain.go', '\t\t\tUser:     creds.User,\n', '']])
add('X80-auth-refusal-counted-as-publication', [[X+'refused.go', '\tif errors.Is(err, tenant.ErrPublishUnauthorized) {', '\tif false && errors.Is(err, tenant.ErrPublishUnauthorized) {']])
add('X81-login-refusal-not-warned', [[X+'chain.go', '\t\t\t\ts.tenantRefused(rq, code, tenantErr)\n', '']])
add('X82-publish-auth-key-without-reason', [[X+'publish_auth.go', '"publish-auth/"+id+"/"+reason', '"publish-auth/"+id']])
add('X83-login-refusal-without-cause', [[X+'publish_auth.go', '\t\treturn causeCloudClientID\n\t}\n\treturn ""\n}', '\t\treturn causeCloudClientID\n\t}\n\treturn causeLogin\n}']])
add('X84-auth-refusal-not-counted', [[X+'publish_auth.go', '\ts.metrics.PublishAuthRefused(id, reason)\n', '']])

# Подпись публикации облачного режима (FR-61, ADR-0076): подпись тела — после
# чтения тела и до подтверждения приёма или разбора кадра; у GET подписан
# CHANNEL_ID; причина 4036 облачного clientId названа, запись — только на
# доверенном маршруте; 4026 без причины не теряется.
add('X85-body-signature-after-ack', [[X+'handler_pub.go', '\tif err := tenant.VerifyPublication(rq.tenant, rq.signature, body); err != nil {\n\t\ts.publicationRefused(rq, err)\n\t\treturn err\n\t}\n', ''], [X+'handler_pub.go', '\tackReceipt(w, rq.log)\n', '\tackReceipt(w, rq.log)\n\tif err := tenant.VerifyPublication(rq.tenant, rq.signature, body); err != nil {\n\t\ts.publicationRefused(rq, err)\n\t\treturn err\n\t}\n']])
add('X86-frame-signature-skipped', [[X+'handler_rest.go', '\tif rq.trust == push.Trusted {\n\t\tif err = tenant.VerifyPublication(', '\tif false {\n\t\tif err = tenant.VerifyPublication(']])
add('X87-frame-signature-after-decode', [[X+'handler_rest.go', '\tif rq.trust == push.Trusted {\n\t\tif err = tenant.VerifyPublication(rq.tenant, rq.signature, body); err != nil {\n\t\t\treturn err\n\t\t}\n\t}\n', ''], [X+'handler_rest.go', '\t\treturn fmt.Errorf("%w: %v", push.ErrWrongRequestData, err)\n\t}\n', '\t\treturn fmt.Errorf("%w: %v", push.ErrWrongRequestData, err)\n\t}\n\tif rq.trust == push.Trusted {\n\t\tif err = tenant.VerifyPublication(rq.tenant, rq.signature, body); err != nil {\n\t\t\treturn err\n\t\t}\n\t}\n']])
add('X88-get-signs-body', [[X+'publish_auth.go', '\t\tc.SignsChannelID, c.ChannelID = true, rq.query.Get(paramChannelID)', '\t\tc.ChannelID = rq.query.Get(paramChannelID)']])
add('X89-cloud-clientid-cause-unnamed', [[X+'publish_auth.go', '\tcase errors.Is(err, tenant.ErrRefusedByCloudClientID):', '\tcase false:']])
add('X90-selector-refusal-warned-on-untrusted', [[X+'publish_auth.go', '\tif rq.trust != push.Trusted || !tenantRefusal(err) {', '\tif !tenantRefusal(err) {']])
add('X91-unnamed-auth-refusal-silent', [[X+'publish_auth.go', '\t\tif errors.Is(err, tenant.ErrPublishUnauthorized) {\n\t\t\trq.log.Error(', '\t\tif false {\n\t\t\trq.log.Error(']])
add('X92-body-refusal-traced-twice', [[X+'refused.go', '\t\ts.publishAuthRefused(rq, err)\n\t\treturn true\n', '\t\ts.publishAuthRefused(rq, err)\n\t\ts.publishAuthRefused(rq, err)\n\t\treturn true\n']])
# Любой отказ арендатора доверенного маршрута, 4036 и 4025, — запись,
# прореженная по маршруту, с причиной 4036 по пометке реестра; подписка записи
# не даёт.
add('X93-tenant-refusal-only-when-marked', [[X+'publish_auth.go', '\tif rq.trust != push.Trusted || !tenantRefusal(err) {', '\tif rq.trust != push.Trusted || refusalCause(err) == "" {']])
add('X94-tenant-refusal-key-per-error', [[X+'publish_auth.go', '"publish-tenant/"+rq.route', '"publish-tenant/"+err.Error()']])
add('X95-login-cause-unnamed', [[X+'publish_auth.go', '\tcase errors.Is(err, tenant.ErrRefusedByLogin):', '\tcase false:']])
add('X96-tenant-refusal-skips-4025', [[X+'publish_auth.go', 'errors.Is(err, tenant.ErrUnknownTenant) || errors.Is(err, tenant.ErrTenantRequired)', 'errors.Is(err, tenant.ErrUnknownTenant)']])
# Путь записи об отказе — без userinfo: absolute-form и authority-form несут в
# нём Basic-секрет (NFR-22).
add('X97-refusal-path-with-userinfo', [[X+'prefix.go', '\tpath := withoutUserinfo(rawPath(r))', '\tpath := rawPath(r)']])
# Userinfo ищется только в авторитете: «@» в пути после него — часть пути, и
# запись сохраняет хост и путь.
add('X98-userinfo-searched-past-authority', [[X+'target.go', '\t\tauthority, tail = rest[:slash], rest[slash:]\n', '']])

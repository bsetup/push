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
add('X02-pub-requires-signature', [[X+'handler_pub.go', 'ParseChannelID(rq.http.URL.Query().Get(paramChannelID), false)', 'ParseChannelID(rq.http.URL.Query().Get(paramChannelID), true)']])
add('X03-payload-boundary', [[X+'chain.go', 'if r.ContentLength > limit {', 'if r.ContentLength >= limit {']])
add('X04-payload-zero-limit', [[X+'chain.go', '	if limit <= 0 {\n		return true\n	}', '	if limit < 0 {\n		return true\n	}']])
add('X05-no-maxbytesreader', [[X+'chain.go', '	r.Body = http.MaxBytesReader(w, r.Body, limit)\n', '']])
add('X06-jsonrpc-not-rejected', [[X+'chain.go', 'case q.Get(paramJSONRPC) == "true":', 'case false:']])
add('X07-token-not-rejected', [[X+'chain.go', 'case q.Get(paramToken) != "":', 'case false:']])
add('X08-preflight-all-routes', [[X+'chain.go', 'if sp.preflight && r.Method == http.MethodOptions {', 'if r.Method == http.MethodOptions {']])
add('X09-ratelimit-off', [[X+'chain.go', '		if sp.limited {', '		if false {']])
add('X10-tenant-payload-ignored', [[X+'chain.go', 'limit := int64(s.core.MaxPayload(tn))', 'limit := int64(s.core.MaxPayload(nil))']])
add('X11-v5-before-413', [[X+'chain.go', '		if !s.checkPayload(w, r, log, sp, tn) {\n			return\n		}\n		if s.rejectProtocolV5(w, r, log, sp, client) {\n			return\n		}', '		if s.rejectProtocolV5(w, r, log, sp, client) {\n			return\n		}\n		if !s.checkPayload(w, r, log, sp, tn) {\n			return\n		}']])
add('X12-ratelimit-before-tenant', [[X+'chain.go', '		if tenantErr != nil {\n			// Отказ', '		if sp.limited && tn != nil {\n			if err := s.core.Allow(tn, sp.class, clientKey(client)); err != nil {\n				s.fail(w, log, err)\n				return\n			}\n		}\n		if tenantErr != nil {\n			// Отказ'], [X+'chain.go', '		if sp.limited {\n			if err := s.core.Allow(tn, sp.class, clientKey(client)); err != nil {\n				s.fail(w, log, err)\n				return\n			}\n		}\n\n		if err := h(', '\n		if err := h(']])
add('X13-ws-prefix-match', [[X+'router.go', 'return isWebSocketUpgrade(r) && rawPath(r) == e.path', 'return isWebSocketUpgrade(r) && strings.HasPrefix(rawPath(r), e.path)']])
add('X14-route-by-decoded-path', [[X+'router.go', 'return strings.HasPrefix(target(r), e.path)', 'return strings.HasPrefix(r.URL.Path, e.path)']])
add('X15-method-case-sensitive', [[X+'router.go', 'if strings.EqualFold(m, method) {', 'if m == method {']])
add('X16-connection-token-no-trim', [[X+'router.go', 'if strings.EqualFold(strings.TrimSpace(token), "upgrade") {', 'if strings.EqualFold(token, "upgrade") {']])
add('X17-binarymode-casefold', [[X+'chain.go', 'return r.URL.Query().Get(paramBinaryMode) == "true"', 'return strings.EqualFold(r.URL.Query().Get(paramBinaryMode), "true")'], [X+'chain.go', 'import (\n	"errors"', 'import (\n	"strings"\n	"errors"']])
add('X18-timeout-always-reads-store', [[X+'handler_sub.go', '	case !cursor.IsZero():\n', '	case false:\n']])
add('X19-lastid-by-order', [[X+'handler_sub.go', '		if id.Compare(last) > 0 {\n			last = id\n		}\n	}\n	return last\n}', '		last = id\n	}\n	return last\n}']])
add('X20-legacy-last-by-order', [[X+'handler_sub.go', '		if id.Compare(last) > 0 {\n			last = id\n		}\n	}\n	return protocol.LegacyEncoder', '		last = id\n	}\n	return protocol.LegacyEncoder']])
add('X21-pub-private-as-public', [[X+'handler_pub.go', 'out = append(out, &pb.Receiver{Id: ref.Private.Bytes(), IsPrivate: true})', 'out = append(out, &pb.Receiver{Id: ref.Private.Bytes()})']])
add('X22-pub-drop-public', [[X+'handler_pub.go', '		if ref.HasPublic {\n			out = append(out, &pb.Receiver{Id: ref.Public.Bytes()})\n		}\n', '']])
add('X23-expiry-overflow-boundary', [[X+'handler_pub.go', 'if value > (math.MaxUint32-digit)/10 {', 'if value >= (math.MaxUint32-digit)/10 {']])
add('X24-sub-no-unsubscribe', [[X+'handler_sub.go', '	defer s.core.Unsubscribe(sub.Conn)\n', '	_ = sub.Conn\n']])
add('X25-cursor-garbage-is-error', [[X+'handler_sub.go', '		log.Warn("курсор докачки не разобран, запрос обслуживается как подписка без курсора",\n			slog.Any("error", err))\n		return protocol.MessageID{}', '		log.Warn("курсор докачки не разобран, запрос обслуживается как подписка без курсора",\n			slog.Any("error", err))\n		var z protocol.MessageID\n		z[12] = 1\n		return z']])
add('X26-pub-ack-after-publish', [[X+'handler_pub.go', '	ackReceipt(w, rq.log)\n\n', ''], [X+'handler_pub.go', '	if err := s.publish(rq, string(body)); err != nil {\n		rq.log.Error("публикация не состоялась", slog.Any("error", err))\n	}\n	return nil', '	if err := s.publish(rq, string(body)); err != nil {\n		rq.log.Error("публикация не состоялась", slog.Any("error", err))\n	}\n	ackReceipt(w, rq.log)\n	return nil']])
add('X27-pub-context-cancellable', [[X+'handler_pub.go', 'ctx := context.WithoutCancel(rq.http.Context())', 'ctx := context.Context(rq.http.Context())']])
add('X28-tenant-err-swallowed', [[X+'chain.go', '			if code, ok := protocol.CodeOf(tenantErr); ok {\n				s.metrics.TenantRejected(int(code))\n			}\n			s.fail(w, log, tenantErr)\n			return', '			if code, ok := protocol.CodeOf(tenantErr); ok {\n				s.metrics.TenantRejected(int(code))\n			}\n			s.fail(w, log, tenantErr)\n			return\n		}\n		if false {']])
add('X29-expiry-sign-ignored', [[X+'handler_pub.go', 'if raw == "" || raw[0] == \'-\' {', 'if raw == "" {'], [X+'handler_pub.go', 'strings.TrimPrefix(raw, "+")', 'strings.TrimLeft(raw, "+-")']])
# Канонический request-target (шаг 17, ADR-0033, аудит П3-01).
add('X30-target-not-checked', [[X+'router.go', '	if reason := nonCanonical(r); reason != "" {', '	if reason := nonCanonical(r); reason != "" && false {']])
add('X31-query-checked-too', [[X+'target.go', '	if err := config.CheckPath(rawPath(r)); err != nil {', '	if err := config.CheckPath(target(r)); err != nil {']])
add('X32-options-star-refused', [[X+'target.go', '	if r.Method == http.MethodOptions && target(r) == "*" {', '	if false {']])
add('X33-upgrade-refused-as-text', [[X+'target.go', '	if isWebSocketUpgrade(r) {\n		writeHandshakeRefusal(w)', '	if false {\n		writeHandshakeRefusal(w)']])

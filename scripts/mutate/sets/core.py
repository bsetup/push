"""Мутанты ядра: channel, push, protocol, hub, tenant (аудит П11, gremlins и
ручные точки). Каждый — подмена в рабочем коде, которую обязан поймать хотя бы
один тест пакета pkg; выживший мутант — дыра в тестах (docs/plans/02-audit.md,
П11-01…П11-12)."""
MUTANTS = []
def add(id, pkg, edits, run=None):
    d = {'id': id, 'pkg': pkg, 'edits': edits}
    if run:
        d['run'] = run
    MUTANTS.append(d)
C = 'internal/channel/'
add('C01-sub-no-private-sig', 'channel', [[C+'parse.go', 'case verifySignature:', 'case verifySignature && false:']])
add('C02-pair-sig-not-verified', 'channel', [[C+'parse.go', 'if sigHex == "" || !v.validHex([]byte(privHex+":"+pubHex), sigHex) {', 'if sigHex == "" {']])
add('C03-pair-signs-private-only', 'channel', [[C+'parse.go', 'v.validHex([]byte(privHex+":"+pubHex), sigHex)', 'v.validHex([]byte(privHex), sigHex)']])
add('C04-only-first-element', 'channel', [[C+'parse.go', '\t\trefs = append(refs, ref)\n\t\ti++\n', '\t\trefs = append(refs, ref)\n\t\tbreak\n']])
add('C05-skip-bad-element', 'channel', [[C+'parse.go', 'return nil, fmt.Errorf("%w: элемент %d не соответствует грамматике", ErrWrongChannelID, i+1)', 'continue']])
add('C06-testkey-accepts-anything', 'channel', [[C+'verify.go', '	return v.testValid(data, want)\n}', '	return len(v.test) > 0\n}']])
add('C07-empty-testkey-is-a-key', 'channel', [[C+'verify.go', '	if len(v.test) == 0 {\n		return false\n	}\n	mac := hmac.New(v.algo, v.test)', '	mac := hmac.New(v.algo, v.test)']])
add('C08-public-receiver-unprefixed', 'channel', [[C+'schemes.go', '[]byte("public:"+hex.EncodeToString(id))', '[]byte(hex.EncodeToString(id))']])
add('C09-diagnostic-nil-match-panics', 'channel', [[C+'parse.go', 'if m == nil || m[3] == "" {', 'if m == nil && m[3] == "" {']])
add('C10-sig-from-testkey-only-when-main-fails-removed', 'channel', [[C+'verify.go', '	if hmac.Equal(v.digest(data), want) {\n		return true\n	}', '']])
P = 'internal/push/'
add('P01-untrusted-private-allowed', 'push', [[P+'validate.go', '			if item.GetIsPrivate() {\n				return nil, fmt.Errorf("%w: элемент %d списка каналов", ErrPrivateChannelNotAllowed, i+1)\n			}\n', '']])
add('P02-stats-channels-not-counted', 'push', [[P+'validate.go', '			channels += len(refs)\n', '']])
add('P03-tenant-channels-limit-ignored', 'push', [[P+'core.go', 'if l.MaxChannelsPerRequest <= 0 {', 'if true {']])
add('P04-tenant-ttl-ignored', 'push', [[P+'core.go', 'if l.MessageTTL <= 0 {', 'if true {']])
add('P05-tenant-connlimit-ignored', 'push', [[P+'core.go', 'if l.MaxConnPerChannel <= 0 {', 'if true {']])
add('P06-zero-limit-not-inherited', 'push', [[P+'core.go', 'if l.MaxMessagesPerRequest <= 0 {', 'if l.MaxMessagesPerRequest < 0 {']])
add('P07-ttl0-makes-ephemeral', 'push', [[P+'publish.go', 'if ceiling > 0 && expiry > ceiling {', 'if expiry > ceiling {']])
add('P08-presence-short-answer-panics', 'push', [[P+'publish.go', 'if err != nil || len(online) != len(ids) {', 'if err != nil {']])
add('P09-untrusted-sender-id-dropped', 'push', [[P+'publish.go', 'return &pb.Sender{Type: pb.SenderType_CLIENT, Id: req.Sender.Bytes()}', 'return &pb.Sender{Type: pb.SenderType_CLIENT}']])
add('P10-channel-total-checked-only-at-end', 'push', [[P+'validate.go', '		if channels > total {\n			return nil, fmt.Errorf("%w: больше %d по всему батчу", ErrTooManyChannels, total)\n		}\n		cmds = append(cmds, cmd)\n	}\n	return cmds, nil', '		cmds = append(cmds, cmd)\n	}\n	if channels > total+1 {\n		return nil, fmt.Errorf("%w: больше %d по всему батчу", ErrTooManyChannels, total)\n	}\n	return cmds, nil']])
add('P13-channel-limit-per-list-ignored', 'push', [[P+'validate.go', '	if len(list) > limit {', '	if len(list) > limit*2 {']])
add('P11-ttlSeconds-negative-wraps', 'push', [[P+'core.go', '	case seconds <= 0:\n		return 0\n', '']])
add('P12-subscribe-touch-skipped', 'push', [[P+'subscribe.go', '	c.touchOrLog(ctx, req.Tenant.ID, refs)\n	subscribed = true\n	return sub, nil', '	subscribed = true\n	return sub, nil']])
add('P14-subscription-limit-ignored', 'push', [[P+'subscribe.go', 'if len(req.Refs) > limits.MaxChannelsPerRequest {', 'if len(req.Refs) > limits.MaxChannelsPerRequest*2 {']])
add('P15-subscription-repeats-kept', 'push', [[P+'subscribe.go', '	refs := uniqueRefs(req.Refs)', '	refs := req.Refs']])
# Шаг 24: порядок проверок батча как у оригинала (П2-04) и нулевой курсор (П2-07).
add('P16-message-count-after-receivers', 'push', [[P+'validate.go', '			if messages > limits.MaxMessagesPerRequest {\n				return nil, fmt.Errorf("%w: больше %d за один запрос", ErrTooManyMessages, limits.MaxMessagesPerRequest)\n			}\n			for _, m := range msgs {', '			for _, m := range msgs {'], [P+'validate.go', '				cmd.messages = append(cmd.messages, outgoing{src: m, rcpt: rcpt})\n			}', '				cmd.messages = append(cmd.messages, outgoing{src: m, rcpt: rcpt})\n			}\n			if messages > limits.MaxMessagesPerRequest {\n				return nil, fmt.Errorf("%w: больше %d за один запрос", ErrTooManyMessages, limits.MaxMessagesPerRequest)\n			}']])
add('P17-empty-command-is-4015-like', 'push', [[P+'validate.go', 'return nil, fmt.Errorf("%w: oneof command не заполнен", ErrWrongRequestData)', 'return nil, fmt.Errorf("%w: oneof command не заполнен", ErrCommandNotAllowed)']])
add('P18-untrusted-length-first', 'push', [[P+'validate.go', '	for i, item := range list {\n		if req.Trust == Untrusted {', '	for i, item := range list {\n		if _, err := channel.IDFromBytes(item.GetId()); err != nil {\n			return nil, fmt.Errorf("%w: %v", ErrInvalidChannelID, err)\n		}\n		if req.Trust == Untrusted {']])
add('P19-zero-cursor-reads-nothing', 'push', [[P+'subscribe.go', '	if req.Cursor != nil {\n		if err := c.catchUp(', '	if req.Cursor != nil && !req.Cursor.IsZero() {\n		if err := c.catchUp(']])
# Финальная проверка: подписка дожидается партии, видимой в выборке (Ф-К1).
add('P20-catchup-stops-before-partition', 'push', [[P+'catchup.go', '	if err == nil {\n		if werr := c.settle(ctx, tenantID); werr != nil {', '	if err == nil && false {\n		if werr := c.settle(ctx, tenantID); werr != nil {']])
# Финальная проверка: отправитель в шину шлёт готовые конверты пачкой (Ф-В2).
add('P21-bus-batch-of-one', 'push', [[P+'courier.go', 'n < len(k.queue) && n < busBatchMessages', 'n < len(k.queue) && n < 1']])
add('P22-bus-batch-failure-counted-once', 'push', [[P+'courier.go', '		for range batch {\n			c.metrics.DriverFailed(DriverBus, busOpPublish)\n		}\n		c.repeats.Log', '		c.metrics.DriverFailed(DriverBus, busOpPublish)\n		c.repeats.Log']])
# Остаток финального круга: последний mid каналов ждёт партию, видимую в чтении (Ф-В7).
add('P23-lastid-does-not-settle', 'push', [[P+'subscribe.go', '	if werr := c.settle(ctx, tn.ID); werr != nil {\n		return id,', '	if werr := error(nil); werr != nil {\n		return id,']])
add('P24-lastid-drops-read-on-wait-failure', 'push', [[P+'subscribe.go', '		return id, fmt.Errorf("%w: арендатор %q, каналов %d: чтение не дождалось партии', '		return protocol.MessageID{}, fmt.Errorf("%w: арендатор %q, каналов %d: чтение не дождалось партии']])
# Доработки СК: отказ квоты недоверенных считает свой счётчик, и только его (СК-191).
add('P25-untrusted-overflow-not-counted', 'push', [[P+'issue.go', '		if trust == Untrusted {\n			c.metrics.UntrustedOverflow(tenantID)\n		}\n', '']])
add('P26-untrusted-overflow-counts-portal', 'push', [[P+'issue.go', '		if trust == Untrusted {\n			c.metrics.UntrustedOverflow(tenantID)', '		if true {\n			c.metrics.UntrustedOverflow(tenantID)']])
R = 'internal/protocol/'
add('R01-mid-high-nibble-9', 'protocol', [[R+'messageid.go', 'if c>>4 > 9 || c&0x0f > 9 {', 'if c>>4 >= 9 || c&0x0f > 9 {']])
add('R02-mid-nibble-and', 'protocol', [[R+'messageid.go', 'if c>>4 > 9 || c&0x0f > 9 {', 'if c>>4 > 9 && c&0x0f > 9 {']])
add('R03-mid-hex-letters', 'protocol', [[R+'messageid.go', '	if !isDecimal(s) {', '	if false {']])
add('R04-infos-break', 'protocol', [[R+'infos.go', '		if !ch.GetIsOnline() || !ch.GetIsPrivate() {\n			continue', '		if !ch.GetIsOnline() || !ch.GetIsPrivate() {\n			break']])
add('R05-legacy-id-is-created', 'protocol', [[R+'legacy.go', 'strconv.AppendUint(dst, m.ID.Counter(), 10)', 'strconv.AppendInt(dst, m.ID.Created().Unix(), 10)']])
add('R06-4029-is-400', 'protocol', [[R+'codes.go', '	case CodeTooManyConnections:\n		return http.StatusTooManyRequests\n', '']])
# Доработки СК, шаг 1: тело легаси-кадра экранируется (СК-205, СК-602, ADR-0062).
add('R07-legacy-escapes-off', 'protocol', [[R+'legacy_escape.go', '	if !escapes && !hasLineBreak(body) {', '	if true {']])
H = 'internal/hub/'
add('H01-broadcast-break', 'hub', [[H+'broadcast.go', '		if !ok {\n			continue\n		}', '		if !ok {\n			break\n		}']])
add('H02-evict-private-only-too', 'hub', [[H+'membership.go', 'if len(b.publics) > 0 && maxPerChannel > 0 && len(list) > maxPerChannel {', 'if maxPerChannel > 0 && len(list) > maxPerChannel {']])
add('H03-no-tenant-in-keys', 'hub', [[H+'membership.go', 'k := key{tenant: c.tenant, id: b.private}\n	list := sh.conns[k]\n	list = append(list, c)', 'k := key{id: b.private}\n	list := sh.conns[k]\n	list = append(list, c)'], [H+'broadcast.go', 'sh.conns[key{tenant: tenant, id: id}]', 'sh.conns[key{id: id}]']])
add('H04-alias-no-tenant', 'hub', [[H+'alias.go', 'sh.alias[key{tenant: tenant, id: public}] = private', 'sh.alias[key{id: public}] = private'], [H+'broadcast.go', 'sh.alias[key{tenant: tenant, id: ref.Public}]', 'sh.alias[key{id: ref.Public}]']])
add('H05-allbreak-dup', 'hub', [[H+'broadcast.go', '			if _, dup := seen[c]; dup {\n				continue', '			if _, dup := seen[c]; dup {\n				break']])
add('H06-tenant-filter-break', 'hub', [[H+'broadcast.go', '			if k.tenant != tenant {\n				continue', '			if k.tenant != tenant {\n				break']])
add('H07-alias-counter-ignored', 'hub', [[H+'alias.go', '	if n := sh.declared[r]; n > 1 {', '	if n := sh.declared[r]; n > 1 && false {']])
add('H08-undeclare-without-membership', 'hub', [[H+'membership.go', '	if i < 0 || len(b.publics) == 0 {', '	if len(b.publics) == 0 {']])
add('H09-membership-per-element', 'hub', [[H+'alias.go', '		i, seen := at[ref.Private]\n', '		i, seen := at[ref.Private]\n		seen = false\n']])
# Финальная проверка: очередь соединения — срез с сигналом, только в байтах (Ф-В1).
add('H10-take-does-not-resignal', 'hub', [[H+'conn.go', '\t\tc.compact()\n\t}\n\tc.signal()\n\treturn o', '\t\tc.compact()\n\t}\n\treturn o']])
# H11 до остатка финального круга снимал отпускание массива у опустевшей
# очереди; с compact эта ветка мертва — массив сжимается по ходу вычитывания и к
# последнему сообщению не больше retainedQueue, — и ветка удалена. Мутант
# перенацелен на соседнее решение: опустевшая очередь сбрасывает позицию чтения.
add('H11-empty-queue-keeps-head', 'hub', [[H+'conn.go', '		c.queue = c.queue[:0]\n		c.head = 0\n		return o', '		c.queue = c.queue[:0]\n		return o']])
# Остаток финального круга: массив очереди ограничен длиной очереди (Ф-М13).
add('H12-queue-not-compacted', 'hub', [[H+'conn.go', '	case c.head >= len(c.queue)-c.head:', '	case false:']])
add('H13-burst-array-not-shrunk', 'hub', [[H+'conn.go', 'if cap(c.queue) > retainedQueue && 4*len(rest) < cap(c.queue) {', 'if false {']])
T = 'internal/tenant/'
add('T01-host-case-sensitive', 'tenant', [[T+'registry.go', 'if t := snap.byHost[strings.ToLower(host)]; t != nil {', 'if t := snap.byHost[host]; t != nil {']])
add('T02-testkey-not-propagated', 'tenant', [[T+'registry.go', 't.verifier = v.WithTestKey(r.def.TestKey.Bytes())', 't.verifier = v']])
add('T03-disabled-clientid-resolves', 'tenant', [[T+'registry.go', 'if t := snap.byClientID[clientID]; t != nil && t.Enabled {', 'if t := snap.byClientID[clientID]; t != nil {']])
add('T04-unknown-clientid-falls-to-host', 'tenant', [[T+'registry.go', '			return t, nil\n		}\n		return nil, fmt.Errorf(\n			"%w: clientId %q не принадлежит ни одному включённому арендатору",\n			ErrUnknownTenant,\n			clipClientID(clientID),\n		)\n	}', '			return t, nil\n		}\n	}']])

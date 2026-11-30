"""Мутанты ядра: channel, push, protocol, hub, tenant, config, app (gremlins и ручные точки).
Каждый — подмена в рабочем коде, которую обязан поймать хотя бы один тест
пакета pkg; выживший мутант — дыра в тестах."""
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
# Подпись публикации облачного режима (ADR-0076, п. 6): строчные hex-цифры
# длины дайджеста; ключ security.test_key она не принимает.
add('C11-publication-sig-upper-case-accepted', 'channel', [[C+'schemes.go', "(c < '0' || c > '9') && (c < 'a' || c > 'f')", "(c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F')"]])
add('C12-publication-sig-length-unchecked', 'channel', [[C+'schemes.go', '	if len(sigHex) != 2*v.size {', '	if len(sigHex)%2 != 0 {']])
add('C13-publication-sig-accepts-test-key', 'channel', [[C+'schemes.go', '	return hmac.Equal(v.digest(data), want)\n}', '	return hmac.Equal(v.digest(data), want) || v.testValid(data, want)\n}']])
add('C14-publication-sig-rejects-f', 'channel', [[C+'schemes.go', "(c < 'a' || c > 'f')", "(c < 'a' || c >= 'f')"]])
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
# Порядок проверок батча как у оригинала и нулевой курсор.
add('P16-message-count-after-receivers', 'push', [[P+'validate.go', '			if messages > limits.MaxMessagesPerRequest {\n				return nil, fmt.Errorf("%w: больше %d за один запрос", ErrTooManyMessages, limits.MaxMessagesPerRequest)\n			}\n			for _, m := range msgs {', '			for _, m := range msgs {'], [P+'validate.go', '				cmd.messages = append(cmd.messages, outgoing{src: m, rcpt: rcpt})\n			}', '				cmd.messages = append(cmd.messages, outgoing{src: m, rcpt: rcpt})\n			}\n			if messages > limits.MaxMessagesPerRequest {\n				return nil, fmt.Errorf("%w: больше %d за один запрос", ErrTooManyMessages, limits.MaxMessagesPerRequest)\n			}']])
add('P17-empty-command-is-4015-like', 'push', [[P+'validate.go', 'return nil, fmt.Errorf("%w: oneof command не заполнен", ErrWrongRequestData)', 'return nil, fmt.Errorf("%w: oneof command не заполнен", ErrCommandNotAllowed)']])
add('P18-untrusted-length-first', 'push', [[P+'validate.go', '	for i, item := range list {\n		if req.Trust == Untrusted {', '	for i, item := range list {\n		if _, err := channel.IDFromBytes(item.GetId()); err != nil {\n			return nil, fmt.Errorf("%w: %v", ErrInvalidChannelID, err)\n		}\n		if req.Trust == Untrusted {']])
add('P19-zero-cursor-reads-nothing', 'push', [[P+'subscribe.go', '	if req.Cursor != nil {\n		if err := c.catchUp(', '	if req.Cursor != nil && !req.Cursor.IsZero() {\n		if err := c.catchUp(']])
# Подписка дожидается партии, видимой в выборке.
add('P20-catchup-stops-before-partition', 'push', [[P+'catchup.go', '	if err == nil {\n		if werr := c.settle(ctx, tenantID); werr != nil {', '	if err == nil && false {\n		if werr := c.settle(ctx, tenantID); werr != nil {']])
# Отправитель в шину шлёт готовые конверты пачкой; отказ пачки — один отказ
# драйвера, а не на каждую попытку повтора (ADR-0080).
add('P21-bus-batch-of-one', 'push', [[P+'courier.go', 'n < len(k.queue) && n < busBatchMessages', 'n < len(k.queue) && n < 1']])
add('P22-bus-failure-counted-per-attempt', 'push', [[P+'courier_retry.go', '\t\tif attempt == 1 && !c.stopping() {\n\t\t\tc.metrics.DriverFailed(DriverBus, busOpPublish)', '\t\tif !c.stopping() {\n\t\t\tc.metrics.DriverFailed(DriverBus, busOpPublish)']])
# Последний mid каналов ждёт партию, видимую в чтении.
add('P23-lastid-does-not-settle', 'push', [[P+'subscribe.go', '	if werr := c.settle(ctx, tn.ID); werr != nil {\n		return id,', '	if werr := error(nil); werr != nil {\n		return id,']])
add('P24-lastid-drops-read-on-wait-failure', 'push', [[P+'subscribe.go', '		return id, fmt.Errorf("%w: арендатор %q, каналов %d: чтение не дождалось партии', '		return protocol.MessageID{}, fmt.Errorf("%w: арендатор %q, каналов %d: чтение не дождалось партии']])
# Отказ квоты недоверенных считает свой счётчик, и только его.
add('P25-untrusted-overflow-not-counted', 'push', [[P+'issue.go', '		if trust == Untrusted {\n			c.metrics.UntrustedOverflow(tenantID)\n		}\n', '']])
add('P26-untrusted-overflow-counts-portal', 'push', [[P+'issue.go', '		if trust == Untrusted {\n			c.metrics.UntrustedOverflow(tenantID)', '		if true {\n			c.metrics.UntrustedOverflow(tenantID)']])
# Подписка, снятая восстановлением шины за чтение истории, докачки не отдаёт.
add('P27-catchup-resync-hands-out-collected', 'push', [[P+'catchup.go', '	case hub.ReasonResync:\n		return CatchUpResync\n', '']])
add('P28-catchup-resync-hands-out-history', 'push', [[P+'catchup.go', '		sub.Backlog, sub.seen = merge(nil, nil, cursor)', '		sub.Backlog, sub.seen = merge(msgs, nil, cursor)']])
# Восстановление подписки шины с дочитанным пропущенным (ADR-0080): соединения
# не снимаются, пачка расходится по возрастанию mid без собственных конвертов.
# Сортировка пустого среза оставляет импорты сравнения в ходу.
add('P29-resumed-handled-as-resync', 'push', [[P+'consume.go', '				c.replay(ctx, seqs, env.Missed)', '				c.resync(ctx)']])
add('P30-replay-not-sorted', 'push', [[P+'replay.go', '	slices.SortStableFunc(batch, func(a, b Envelope) int {', '	slices.SortStableFunc(batch[:0], func(a, b Envelope) int {']])
add('P31-replay-keeps-own-envelopes', 'push', [[P+'replay.go', '		if env.Origin == c.origin {\n			// Собственная публикация локальным', '		if false {\n			// Собственная публикация локальным']])
# Resumed размораживает знание о других инстансах; неразборчивый mid пачки
# расходится последним, а не первым.
add('P32-replay-keeps-knowledge-frozen', 'push', [[P+'replay.go', '	c.peers.thaw()\n', '']])
add('P33-replay-unreadable-mid-first', 'push', [[P+'replay.go', '	case erra == nil:\n		return -1\n	case errb == nil:\n		return 1\n', '	case erra == nil:\n		return 1\n	case errb == nil:\n		return -1\n']])
# Номера конвертов шины (ADR-0080): повтор отбрасывается, разрыв снимает
# соединения арендатора, номер выдаётся до проверки переполнения очереди шины,
# Resync сбрасывает учёт, простоявшие пары забываются, пачка Resumed
# сверяется в порядке потока, а не после сортировки по mid.
add('P34-duplicate-envelope-relayed', 'push', [[P+'sequence.go', '\t\tc.metrics.BusDuplicate()\n\t\treturn false, 0', '\t\tc.metrics.BusDuplicate()\n\t\treturn true, 0']])
add('P35-sequence-gap-keeps-connections', 'push', [[P+'sequence.go', '\t\tdropped = c.hub.ResyncTenant(env.Tenant)', '\t\tdropped = 0']])
add('P36-seq-after-overflow-check', 'push', [[P+'issue.go', '\tenv.Seq = c.nextSeq(tenantID)\n', ''], [P+'courier.go', '\tk.queue = append(k.queue, env)\n', '\tk.seq++\n\tenv.Seq = k.seq\n\tk.queue = append(k.queue, env)\n']])
add('P37-resync-keeps-sequences', 'push', [[P+'consume.go', '\t\t\t\tseqs.reset()\n', '']])
add('P38-idle-pairs-kept', 'push', [[P+'sequence.go', '\t\tif now.Sub(m.seen) >= sequenceIdle {', '\t\tif now.Sub(m.seen) >= sequenceIdle && false {']])
add('P39-replay-checks-after-sort', 'push', [[P+'replay.go', '\t\trelay, n := c.admit(ctx, seqs, env)\n\t\tdropped += n\n\t\tif !relay {\n\t\t\tcontinue\n\t\t}\n\t\tbatch = append(batch, env)', '\t\tbatch = append(batch, env)'], [P+'replay.go', '\tfor _, env := range batch {\n\t\tc.relay(env)\n\t}', '\tfor _, env := range batch {\n\t\trelay, n := c.admit(ctx, seqs, env)\n\t\tdropped += n\n\t\tif relay {\n\t\t\tc.relay(env)\n\t\t}\n\t}']])
# Номер разрыва принимается, конверт разрыва не рассылается, номер выдаётся
# в начале рассылки (паника до очереди шины тоже оставляет дырку), запись о
# восстановлении считает соединения, снятые разрывом в пачке.
add('P40-gap-number-not-accepted', 'push', [[P+'sequence.go', '\ts.pairs[p] = seqMark{last: env.Seq, seen: now}\n\treturn seqGap', '\ts.pairs[p] = seqMark{last: m.last, seen: now}\n\treturn seqGap']])
add('P41-seq-issued-in-ship', 'push', [[P+'issue.go', '\tenv.Seq = c.nextSeq(tenantID)\n', ''], [P+'courier.go', '\tk.mu.Lock()\n\tif k.msgs > 0', '\tk.mu.Lock()\n\tk.seq++\n\tenv.Seq = k.seq\n\tif k.msgs > 0']])
add('P42-gap-envelope-relayed', 'push', [[P+'sequence.go', '\t\treturn false, dropped', '\t\treturn true, dropped']])
add('P43-replay-gap-drops-not-counted', 'push', [[P+'replay.go', '\t\tdropped += n\n', '\t\t_ = n\n']])
# Отказавшая пачка повторяется по порядку, пока шина её не примет, и занимает
# очередь, пока в повторе; пачка с паникой и неотправляемая не повторяются;
# срок остановки прерывает повтор; пауза растёт до потолка (ADR-0080).
add('P44-bus-failure-drops-batch', 'push', [[P+'courier_retry.go', '\t\tcase c.stopping():\n\t\t\treturn sendAbandoned, err\n\t\t}', '\t\tdefault:\n\t\t\treturn sendOK, nil\n\t\t}']])
add('P45-drain-keeps-retrying', 'push', [[P+'drain.go', '\t\t\tc.abandonCouriers()\n', '']])
add('P46-retried-batch-leaves-queue-count', 'push', [[P+'courier.go', '\t\tbatch, size := k.take()\n\t\tgen := k.gen\n', '\t\tbatch, size := k.take()\n\t\tk.msgs -= len(batch)\n\t\tk.bytes -= size\n\t\tgen := k.gen\n'], [P+'courier.go', '\t\tdefault:\n\t\t\tk.msgs -= len(batch)\n\t\t\tk.bytes -= size\n', '\t\tdefault:\n']])
add('P47-panicked-batch-retried', 'push', [[P+'courier_retry.go', '\t\tcase errors.As(err, &panicked):', '\t\tcase false && errors.As(err, &panicked):']])
add('P48-unsendable-batch-retried', 'push', [[P+'courier_retry.go', '\t\tcase errors.Is(err, ErrUnsendable):', '\t\tcase false && errors.Is(err, ErrUnsendable):']])
add('P49-retry-pause-uncapped', 'push', [[P+'courier_retry.go', 'return min(2*prev, ceiling)', 'return 2 * prev']])
# Пауза повтора растёт от умолчания 100 мс до потолка 5 с, и потолок без
# ключа — умолчание; сброс считает каждый конверт пачки; запись о сбросе — только
# о сброшенном (ADR-0080).
add('P50-retry-pause-not-growing', 'push', [[P+'courier_retry.go', '\t\tdelay = nextBusRetryPause(delay, c.busRetryMaxDelay)\n', '']])
add('P51-retry-default-delay-1s', 'push', [[P+'courier_retry.go', 'defaultBusRetryDelay    = 100 * time.Millisecond', 'defaultBusRetryDelay    = 1 * time.Second']])
add('P52-retry-default-ceiling-60s', 'push', [[P+'courier_retry.go', 'defaultBusRetryMaxDelay = 5 * time.Second', 'defaultBusRetryMaxDelay = 60 * time.Second']])
add('P53-retry-ceiling-default-ignored', 'push', [[P+'core.go', 'c.busRetryMaxDelay = max(defaultBusRetryMaxDelay, c.busRetryDelay)', 'c.busRetryMaxDelay = c.busRetryDelay']])
add('P54-abandon-logged-always', 'push', [[P+'drain.go', '\tif total == 0 {\n\t\treturn\n\t}\n', '']])
add('P55-panic-unsent-counts-one', 'push', [[P+'courier_retry.go', 'c.metrics.BusUnsent(BusUnsentPanic, envelopes)', 'c.metrics.BusUnsent(BusUnsentPanic, 1)']])
add('P56-refused-unsent-counts-one', 'push', [[P+'courier_retry.go', 'c.metrics.BusUnsent(BusUnsentRefused, envelopes)', 'c.metrics.BusUnsent(BusUnsentRefused, 1)']])
# Срок остановки: Drain сам сбрасывает и считает пачку в отправке и очередь до
# возврата, отменяет попытку, а отправитель второй раз пачку не считает
# (поколение очереди).
add('P57-drop-forgets-batch-in-flight', 'push', [[P+'courier.go', '\tlost := k.msgs\n', '\tlost := len(k.queue)\n']])
add('P58-drop-keeps-queue', 'push', [[P+'courier.go', '\tk.queue = k.queue[:0]\n\tk.msgs, k.bytes = 0, 0\n', '\tk.msgs, k.bytes = 0, 0\n']])
add('P59-drop-keeps-counts', 'push', [[P+'courier.go', '\tk.msgs, k.bytes = 0, 0\n\tk.gen++\n', '\tk.gen++\n']])
add('P60-drain-leaves-accounting-to-courier', 'push', [[P+'drain.go', '\t\tn := k.dropQueue()\n', '\t\tn := 0\n']])
add('P61-attempt-ignores-shutdown', 'push', [[P+'courier_retry.go', 'return context.WithCancel(c.halt)', 'return context.WithCancel(context.Background())']])
add('P62-courier-ignores-queue-generation', 'push', [[P+'courier.go', '\t\town := k.gen == gen\n', '\t\town := k.gen == gen || true\n']])
# Срок у попытки в бою есть (bus.op_timeout) — отмена остановкой обязана идти
# и через него; поздний исход пачки, уже сброшенной остановкой, не считается
# и не пишется; отменённая попытка — не отказ драйвера; Drain считает каждого
# арендатора и конверт-одиночку (ADR-0080).
add('P63-timed-attempt-ignores-shutdown', 'push', [[P+'courier_retry.go', 'return context.WithTimeout(c.halt, c.busTimeout)', 'return context.WithTimeout(context.Background(), c.busTimeout)']])
add('P64-late-outcome-counted-again', 'push', [[P+'courier.go', '\t\tif own && outcome != sendOK {', '\t\tif outcome != sendOK {']])
add('P65-cancelled-attempt-is-driver-failure', 'push', [[P+'courier_retry.go', '\t\tif attempt == 1 && !c.stopping() {', '\t\tif attempt == 1 {']])
add('P66-drain-misses-single-envelope', 'push', [[P+'drain.go', '\t\tif n > 0 {\n\t\t\ttotal += n', '\t\tif n > 1 {\n\t\t\ttotal += n']])
add('P67-drain-stops-at-first-tenant', 'push', [[P+'drain.go', '\t\t\ttenants = append(tenants, k.tenant)\n\t\t}\n', '\t\t\ttenants = append(tenants, k.tenant)\n\t\t}\n\t\tbreak\n']])
# Поздний исход пачки, уже посчитанной на остановке, не считается, но и не
# молчит: паника — со стеком, отказ драйвера — с текстом (ADR-0080).
add('P68-late-panic-silent', 'push', [[P+'courier_retry.go', 'c.log.Error("публикация на шину упала с паникой после срока остановки', 'c.log.Debug("публикация на шину упала с паникой после срока остановки']])
add('P69-late-refusal-silent', 'push', [[P+'courier_retry.go', 'c.log.Error("пачка отвергнута драйвером после срока остановки', 'c.log.Debug("пачка отвергнута драйвером после срока остановки']])
R = 'internal/protocol/'
add('R01-mid-high-nibble-9', 'protocol', [[R+'messageid.go', 'if c>>4 > 9 || c&0x0f > 9 {', 'if c>>4 >= 9 || c&0x0f > 9 {']])
add('R02-mid-nibble-and', 'protocol', [[R+'messageid.go', 'if c>>4 > 9 || c&0x0f > 9 {', 'if c>>4 > 9 && c&0x0f > 9 {']])
add('R03-mid-hex-letters', 'protocol', [[R+'messageid.go', '	if !isDecimal(s) {', '	if false {']])
add('R04-infos-break', 'protocol', [[R+'infos.go', '		if !ch.GetIsOnline() || !ch.GetIsPrivate() {\n			continue', '		if !ch.GetIsOnline() || !ch.GetIsPrivate() {\n			break']])
add('R05-legacy-id-is-created', 'protocol', [[R+'legacy.go', 'strconv.AppendUint(dst, m.ID.Counter(), 10)', 'strconv.AppendInt(dst, m.ID.Created().Unix(), 10)']])
add('R06-4029-is-400', 'protocol', [[R+'codes.go', '	case CodeTooManyConnections:\n		return http.StatusTooManyRequests\n', '']])
# Тело легаси-кадра экранируется (ADR-0062).
add('R07-legacy-escapes-off', 'protocol', [[R+'legacy_escape.go', '	if !escapes && !hasLineBreak(body) {', '	if true {']])
add('R08-publish-unauthorized-without-code', 'protocol', [[R+'codes.go', '\t{tenant.ErrPublishUnauthorized, CodeWrongRequestSignature},\n', '']])
H = 'internal/hub/'
add('H01-broadcast-break', 'hub', [[H+'broadcast.go', '		if !ok {\n			continue\n		}', '		if !ok {\n			break\n		}']])
add('H02-evict-private-only-too', 'hub', [[H+'membership.go', 'if len(b.publics) > 0 && maxPerChannel > 0 && len(list) > maxPerChannel {', 'if maxPerChannel > 0 && len(list) > maxPerChannel {']])
add('H03-no-tenant-in-keys', 'hub', [[H+'membership.go', 'k := key{tenant: c.tenant, id: b.private}\n	list := sh.conns[k]\n	list = append(list, c)', 'k := key{id: b.private}\n	list := sh.conns[k]\n	list = append(list, c)'], [H+'broadcast.go', 'sh.conns[key{tenant: tenant, id: id}]', 'sh.conns[key{id: id}]']])
add('H04-alias-no-tenant', 'hub', [[H+'alias.go', 'sh.alias[key{tenant: tenant, id: public}] = private', 'sh.alias[key{id: public}] = private'], [H+'broadcast.go', 'sh.alias[key{tenant: tenant, id: ref.Public}]', 'sh.alias[key{id: ref.Public}]'], [H+'alias.go', '\tk := key{tenant: tenant, id: public}', '\tk := key{id: public}']])
add('H05-allbreak-dup', 'hub', [[H+'broadcast.go', '			if _, dup := seen[c]; dup {\n				continue', '			if _, dup := seen[c]; dup {\n				break']])
add('H06-tenant-filter-break', 'hub', [[H+'broadcast.go', '			if k.tenant != tenant {\n				continue', '			if k.tenant != tenant {\n				break']])
add('H07-alias-counter-ignored', 'hub', [[H+'alias.go', '	if n := sh.declared[r]; n > 1 {', '	if n := sh.declared[r]; n > 1 && false {']])
add('H08-undeclare-without-membership', 'hub', [[H+'membership.go', '	if i < 0 || len(b.publics) == 0 {', '	if len(b.publics) == 0 {']])
add('H09-membership-per-element', 'hub', [[H+'alias.go', '		i, seen := at[ref.Private]\n', '		i, seen := at[ref.Private]\n		seen = false\n']])
# Очередь соединения — срез с сигналом, только в байтах.
add('H10-take-does-not-resignal', 'hub', [[H+'conn.go', '\t\tc.compact()\n\t}\n\tc.signal()\n\treturn o', '\t\tc.compact()\n\t}\n\treturn o']])
# H11: опустевшая очередь сбрасывает позицию чтения.
add('H11-empty-queue-keeps-head', 'hub', [[H+'conn.go', '		c.queue = c.queue[:0]\n		c.head = 0\n		return o', '		c.queue = c.queue[:0]\n		return o']])
# Массив очереди ограничен длиной очереди.
add('H12-queue-not-compacted', 'hub', [[H+'conn.go', '	case c.head >= len(c.queue)-c.head:', '	case false:']])
add('H13-burst-array-not-shrunk', 'hub', [[H+'conn.go', 'if cap(c.queue) > retainedQueue && 4*len(rest) < cap(c.queue) {', 'if false {']])
add('H14-alias-counter-no-tenant', 'hub', [[H+'alias.go', 'sh.declared[aliasRef{tenant: tenant, public: public, private: private}]++', 'sh.declared[aliasRef{public: public, private: private}]++'], [H+'alias.go', 'r := aliasRef{tenant: tenant, public: public, private: private}', 'r := aliasRef{public: public, private: private}']])
# Разрыв номеров снимает соединения одного арендатора (ADR-0080).
add('H15-resync-tenant-drops-all', 'hub', [[H+'membership.go', '\treturn h.resyncWhere(func(t string) bool { return t == tenant })', '\treturn h.resyncWhere(func(t string) bool { return true })']])
T = 'internal/tenant/'
# strings.Clone — тот же Host без приведения регистра; импорт strings остаётся в ходу.
add('T01-host-case-sensitive', 'tenant', [[T+'resolve.go', 'if t := snap.byHost[strings.ToLower(sel.Host)]; t != nil {', 'if t := snap.byHost[strings.Clone(sel.Host)]; t != nil {']])
add('T02-testkey-not-propagated', 'tenant', [[T+'registry.go', 't.verifier = v.WithTestKey(r.def.TestKey.Bytes())', 't.verifier = v']])
add('T03-disabled-clientid-resolves', 'tenant', [[T+'resolve.go', 'if t := snap.byClientID[sel.ClientID]; t != nil && t.Enabled {', 'if t := snap.byClientID[sel.ClientID]; t != nil {']])
add('T04-unknown-clientid-falls-to-host', 'tenant', [[T+'resolve.go', '			return t, nil\n		}\n		return nil, fmt.Errorf(\n			"%w: clientId %q не принадлежит ни одному включённому арендатору",\n			snap.clientIDRefusal(),\n			clipClientID(sel.ClientID),\n		)\n	}', '			return t, nil\n		}\n	}']])
# Правила защиты публикации — по союзу источников, с отключёнными, с границей
# «два и более» (FR-62); проверку выбирает способ найденного (ADR-0075).
add('T05-publish-rules-on-last-source-only', 'tenant', [[T+'publish_rules.go', 'string(r.def.TestKey), publishRules(loaded))', 'string(r.def.TestKey), publishRules(loaded[len(loaded)-1:]))']])
add('T06-publish-rules-skip-disabled', 'tenant', [[T+'publish_rules.go', '	for _, t := range loaded {\n		out = append(out, config.Tenant{', '	for _, t := range loaded {\n		if !t.Enabled {\n			continue\n		}\n		out = append(out, config.Tenant{']])
add('T07-declaration-from-three-tenants', 'tenant', [['internal/config/validate_publish.go', 'case t.PublishAuth == "" && len(tenants) > 1:', 'case t.PublishAuth == "" && len(tenants) > 2:']])
add('T08-publisher-checked-by-presented-login', 'tenant', [[T+'publish.go', '	switch t.PublishAuth {\n	case config.PublishAuthNetwork:', '	if c.User == "" {\n		return nil\n	}\n	switch t.PublishAuth {\n	case config.PublishAuthNetwork:']])
# Порядок селекторов: логин раньше единственного и без отката (4036 раньше
# 4026), облачный clientId и при одном арендаторе, префикс без отката и со
# сверкой clientId (ADR-0075, ADR-0076, ADR-0078).
add('T09-unknown-login-falls-through', 'tenant', [[T+'resolve.go', '	case login != "":\n		return snap.byLogin(login, sel.ClientID)', '	case login != "" && snap.byID[login] != nil:\n		return snap.byLogin(login, sel.ClientID)']])
add('T10-cloud-single-ignores-clientid', 'tenant', [[T+'resolve.go', 'if t := snap.single; t != nil && (sel.ClientID == "" || !snap.cloud) {', 'if t := snap.single; t != nil {']])
add('T11-prefix-falls-back', 'tenant', [[T+'resolve.go', '	case sel.Prefix != "":\n		return snap.byPrefix(', '	case sel.Prefix != "" && snap.byID[sel.Prefix] != nil:\n		return snap.byPrefix(']])
add('T12-prefix-ignores-clientid', 'tenant', [[T+'resolve.go', '	case clientID != "" && clientID != t.ClientID:\n		return nil, fmt.Errorf("%w: clientId %q не принадлежит арендатору префикса %q",', '	case false:\n		return nil, fmt.Errorf("%w: clientId %q не принадлежит арендатору префикса %q",']])
add('T13-no-prefix-check-in-build', 'tenant', [[T+'registry.go', '		if err := config.CheckPrefixID(t.ID, r.def.Paths); err != nil {', '		if err := error(nil); err != nil {']])
add('T14-known-skips-disabled', 'tenant', [[T+'registry.go', '		snap.byID[t.ID] = t\n', '		if t.Enabled {\n			snap.byID[t.ID] = t\n		}\n']])
# Логин при префиксе — только если в союзе есть basic; признак logins
# считает и отключённого basic-арендатора (ADR-0075, п. 5; ADR-0078).
add('T15-prefix-checks-login-without-basic', 'tenant', [[T+'resolve.go', 'return snap.byPrefix(sel.Prefix, sel.ClientID, login)', 'return snap.byPrefix(sel.Prefix, sel.ClientID, sel.User)']])
add('T16-logins-skip-disabled', 'tenant', [[T+'publish_rules.go', '		if t.PublishAuth == config.PublishAuthBasic {', '		if t.PublishAuth == config.PublishAuthBasic && t.Enabled {']])
# Облачный арендатор (ADR-0076, п. 6): подпись обязательна, у GET сверяется
# схема №5 до тела, тело — VerifyPublication; отказы 4036 помечены причиной.
add('T17-cloud-signature-absence-not-named', 'tenant', [[T+'publish.go', '	case c.Signature == "":\n		return PublishRefusal{Reason: ReasonNoSignature}\n', '']])
add('T18-get-query-signature-not-verified', 'tenant', [[T+'publish.go', '	case c.SignsChannelID && !t.publisher.VerifyQuery(c.ChannelID, c.Signature):', '	case false:']])
add('T19-cloud-tenant-without-publisher', 'tenant', [[T+'registry.go', '		if r.def.CloudMode {\n			t.publisher = v\n		}\n', '']])
add('T20-body-signature-skipped', 'tenant', [[T+'publish.go', '	if !t.publisher.VerifyBody(body, signature) {', '	if false {']])
add('T21-login-refusal-unmarked', 'tenant', [[T+'resolve.go', '"%w: логин Basic не называет ни одного включённого арендатора", ErrRefusedByLogin)', '"%w: логин Basic не называет ни одного включённого арендатора", ErrUnknownTenant)']])
add('T22-cloud-clientid-refusal-unmarked', 'tenant', [[T+'resolve.go', '	if s.cloud {\n		return ErrRefusedByCloudClientID\n	}', '	if false {\n		return ErrRefusedByCloudClientID\n	}']])
# Предупреждения о достижимости арендатора (FR-64): реестр помнит запись по
# арендатору и причине, правила — те же, что у валидатора, по союзу снимка.
add('T23-reach-memory-by-tenant-only', 'tenant', [[T+'unreachable.go', '		key := t.ID + "/" + string(w.Issue)', '		key := t.ID']])
add('T24-reach-memory-not-kept', 'tenant', [[T+'unreachable.go', '	r.warned = now\n', '']])
add('T25-reach-cloud-mode-lost', 'tenant', [[T+'unreachable.go', 'config.ReachWarnings(snap.cloud, reachRules(snap.list))', 'config.ReachWarnings(false, reachRules(snap.list))']])
add('T26-reach-rules-without-hosts', 'tenant', [[T+'unreachable.go', 'config.Tenant{ID: t.ID, Hosts: t.Hosts, Enabled: t.Enabled, PublishAuth: t.PublishAuth}', 'config.Tenant{ID: t.ID, Enabled: t.Enabled, PublishAuth: t.PublishAuth}']])
add('T27-reach-rules-without-publish-auth', 'tenant', [[T+'unreachable.go', 'config.Tenant{ID: t.ID, Hosts: t.Hosts, Enabled: t.Enabled, PublishAuth: t.PublishAuth}', 'config.Tenant{ID: t.ID, Hosts: t.Hosts, Enabled: t.Enabled}']])
# Облачного арендатора проверяет подпись раньше выбора по способу (защита в
# глубину, ADR-0076, п. 6).
add('T28-cloud-signature-after-mode', 'tenant', [[T+'publish.go', '	if t.publisher != nil {\n		return checkSignature(t, c)\n	}\n	switch t.PublishAuth {', '	switch t.PublishAuth {'], [T+'publish.go', '	}\n	return fmt.Errorf("арендатор %q: способ защиты публикации', '	}\n	if t.publisher != nil {\n		return checkSignature(t, c)\n	}\n	return fmt.Errorf("арендатор %q: способ защиты публикации']])
W = 'internal/config/'
# Достижимость арендатора среди нескольких обычных (FR-64): без hosts — только
# префикс, client_id браузеру не помогает; не-латинский id без hosts —
# недостижим; network рядом с basic; облачных и единственного не касается;
# отключённые не предупреждают.
add('W01-reach-without-hosts-silent', 'config', [[W+'reach.go', '		if len(t.Hosts) == 0 {', '		if false {']])
add('W02-reach-client-id-suffices', 'config', [[W+'reach.go', '		if len(t.Hosts) == 0 {', '		if len(t.Hosts) == 0 && t.ClientID == "" {']])
add('W03-reach-non-latin-as-prefix', 'config', [[W+'reach.go', '			if !prefixIDGrammar.MatchString(t.ID) {', '			if false {']])
add('W04-reach-mix-ignored', 'config', [[W+'reach.go', '		if basic && t.PublishAuth == PublishAuthNetwork {', '		if false && basic {']])
add('W05-reach-mix-without-basic', 'config', [[W+'reach.go', '	basic := slices.ContainsFunc(tenants, func(t Tenant) bool { return t.PublishAuth == PublishAuthBasic })', '	basic := slices.ContainsFunc(tenants, func(Tenant) bool { return true })']])
add('W06-reach-warns-disabled', 'config', [[W+'reach.go', '		if !t.Enabled {\n			continue\n		}\n', '']])
add('W07-reach-in-cloud-mode', 'config', [[W+'reach.go', '	if cloudMode || len(tenants) < 2 {', '	if len(tenants) < 2 {']])
add('W08-reach-single-tenant', 'config', [[W+'reach.go', '	if cloudMode || len(tenants) < 2 {', '	if cloudMode || len(tenants) < 1 {']])
# Предупреждения открытости (NFR-35).
add('W09-tls-sub-addr-limit-ignored', 'config', [[W+'warnings_exposure.go', '	if c.Limits.MaxConnectionsPerAddr == 0 {', '	if false {']])
add('W10-tls-sub-rate-threshold-ignored', 'config', [[W+'warnings_exposure.go', '	if !c.Limits.RateLimitEnabled || c.Limits.RateLimitSubRPS <= 0 {', '	if !c.Limits.RateLimitEnabled {']])
add('W11-tls-sub-without-tls', 'config', [[W+'warnings_exposure.go', '		if !slices.Contains(l.Routes, RouteSub) || l.TLS.CertFile == "" || l.TLS.KeyFile == "" {\n			continue\n		}\n		add("listener[%d]: sub на', '		if !slices.Contains(l.Routes, RouteSub) {\n			continue\n		}\n		add("listener[%d]: sub на']])
add('W12-pub-rate-threshold-ignored', 'config', [[W+'warnings_exposure.go', '	if c.Limits.RateLimitEnabled && c.Limits.RateLimitPubRPS > 0 {', '	if c.Limits.RateLimitEnabled {']])
add('W13-pub-off-loopback-only-wildcard', 'config', [[W+'warnings_exposure.go', '		if ep, err := parseEndpoint(l.Address); err != nil || ep.loopback() {', '		if ep, err := parseEndpoint(l.Address); err != nil || !ep.wildcard {']])
add('W14-loopback-only-127-0-0-1', 'config', [[W+'address.go', '		if ip, err := netip.ParseAddr(h); err != nil || !ip.IsLoopback() {', '		if ip, err := netip.ParseAddr(h); err != nil || ip != netip.MustParseAddr("127.0.0.1") {']])
add('W15-wildcard-pub-in-cloud-mode', 'config', [[W+'warnings_exposure.go', '	if c.Server.CloudMode {\n		return ""\n	}\n', '']])
add('W16-wildcard-pub-disabled-network', 'config', [[W+'warnings_exposure.go', '			if t.Enabled && network {', '			if network {']])
add('W17-wildcard-pub-basic-as-network', 'config', [[W+'warnings_exposure.go', '			network := t.PublishAuth == PublishAuthNetwork || t.PublishAuth == "" && len(c.TenantList) == 1', '			network := true']])
add('W18-wildcard-pub-table-ignored', 'config', [[W+'warnings_exposure.go', '	if c.Tenants.Source != TenantSourceConfig {', '	if false {']])
add('W19-loopback-port-one-basic', 'config', [[W+'warnings_exposure.go', '	if c.basicTenants() < 2 {\n		return\n	}\n	for i, l := range c.Listeners {', '	if c.basicTenants() < 1 {\n		return\n	}\n	for i, l := range c.Listeners {']])
add('W20-loopback-port-boundary', 'config', [[W+'warnings_exposure.go', '		if err != nil || !ep.loopback() || ep.port < 1024 {', '		if err != nil || !ep.loopback() || ep.port <= 1024 {']])
add('W21-basic-count-skips-disabled', 'config', [[W+'warnings_exposure.go', '		if t.PublishAuth == PublishAuthBasic {\n			n++', '		if t.PublishAuth == PublishAuthBasic && t.Enabled {\n			n++']])
add('W22-pprof-v6-loopback-ignored', 'config', [[W+'warnings_exposure.go', 'p.Overlaps(loopback4) || p.Contains(netip.IPv6Loopback())', 'p.Overlaps(loopback4)']])
add('W23-pprof-allow-ignored', 'config', [[W+'warnings_exposure.go', 'if p = p.Masked(); p.Overlaps(loopback4) || p.Contains(netip.IPv6Loopback()) {', 'if p = p.Masked(); p.IsValid() || p.Overlaps(loopback4) {']])
add('W24-cert-host-port-not-stripped', 'config', [[W+'warnings_exposure.go', 'leaf.VerifyHostname(hostOnly(h)) != nil', 'leaf.VerifyHostname(h) != nil']])
add('W25-cert-hosts-in-normal-mode', 'config', [[W+'warnings_exposure.go', '	if !c.Server.CloudMode || c.Tenants.Source == TenantSourceSQL {\n		return\n	}\n	for i, l := range c.Listeners {', '	if c.Tenants.Source == TenantSourceSQL {\n		return\n	}\n	for i, l := range c.Listeners {']])
add('W26-cloud-paths-in-normal-mode', 'config', [[W+'warnings_exposure.go', '	if !c.Server.CloudMode {\n		return\n	}\n	for _, p := range', '	for _, p := range']])
# Файл секрета публикации, которому режим не даёт поля, не читается: отказ
# один — правила режима (ADR-0075).
add('W27-forbidden-secret-file-read-in-cloud', 'config', [[W+'key_file.go', '			return cloudMode || t.PublishAuth != PublishAuthBasic', '			return t.PublishAuth != PublishAuthBasic']])
add('W28-forbidden-secret-file-read', 'config', [[W+'key_file.go', '			return cloudMode || t.PublishAuth != PublishAuthBasic', '			return cloudMode']])
# Нижняя граница limits.online_ttl — ожидание long-polling, а не секунда
# (ADR-0079).
add('W29-online-ttl-floor-one-second', 'config', [[W+'validate_limits.go', '\tif l.OnlineTTL < Duration(MinOnlineTTL) {', '\tif l.OnlineTTL < Duration(time.Second) {']])
# Нижняя граница bus.retention — потолок паузы переподключения шины, а не
# любой положительный срок (ADR-0080).
add('W30-bus-retention-floor-positive', 'config', [[W+'validate.go', '\tif c.Bus.Retention < Duration(MinBusRetention) {', '\tif c.Bus.Retention <= 0 {']])
# Адрес драйвера redis (ADR-0081, dsn_redis_test.go): узлы через запятую —
# отказ; у адреса Sentinel обязателен master_name, учётные данные Redis — до
# «@», параметры реплик не принимаются, граница пароля проверяется, как у
# redis://; адрес Redis у драйвера СУБД — отказ.
add('W31-redis-comma-accepted', 'config', [[W+'dsn_redis.go', '\tcase strings.Contains(u.Host, ","):', '\tcase strings.Contains(u.Host, ",") && false:']])
add('W32-sentinel-without-master', 'config', [[W+'dsn_redis.go', '\tcase q.Get("master_name") == "":', '\tcase false:']])
add('W33-sentinel-password-in-query', 'config', [[W+'dsn_redis.go', '\tcase q.Has("username") || q.Has("password"):', '\tcase q.Has("username"):']])
add('W34-sentinel-replica-params-accepted', 'config', [[W+'dsn_redis.go', '\t\tif q.Has(p) {\n\t\t\treturn "параметр " + p + " не поддерживается: драйвер работает только с мастером"', '\t\tif false {\n\t\t\treturn "параметр " + p + " не поддерживается: драйвер работает только с мастером"']])
add('W35-sentinel-boundary-unchecked', 'config', [[W+'dsn.go', 'case "mysql", "redis", "rediss", schemeSentinel, schemeSentinelTLS, schemeCluster, schemeClusterTLS:', 'case "mysql", "redis", "rediss":']])
add('W36-redis-address-at-sql-driver', 'config', [[W+'dsn_redis.go', '\t\t\tif s := DSNScheme(p.d.DSN); redisSchemes[s] && s != "unix" {', '\t\t\tif s := DSNScheme(p.d.DSN); false && s != "unix" {']])
# Разбор адреса redis — один у проверки и драйвера (dsn_redis_parse.go,
# ADR-0081): учётные данные до «@» — Redis с данными, Sentinel — параметрами;
# порт Sentinel по умолчанию 26379; сертификат мастера сверяется с его
# адресом. «#», параметр вне списка, skip_verify без TLS, addr без порта —
# отказ с причиной; отказ go-redis — постоянным текстом; параметр из списка
# реплик — отказ с его именем. RedactDSN скрывает фрагмент, параметр без «=»
# и параметр адреса redis вне списка.
add('W37-sentinel-userinfo-to-sentinel', 'config', [[W+'dsn_redis_parse.go', '\topt.Password, _ = u.User.Password()', '\topt.SentinelPassword, _ = u.User.Password()']])
add('W38-sentinel-default-port-of-redis', 'config', [[W+'dsn_redis_parse.go', '\t\tport = defaultSentinelPort', '\t\tport = "6379"']])
add('W39-sentinel-tls-name-of-first-sentinel', 'config', [[W+'dsn_redis_parse.go', '\t\topt.TLSConfig.ServerName = ""\n', '']])
add('W40-redis-fragment-accepted', 'config', [[W+'dsn_redis.go', '\tcase strings.Contains(dsn, "#"):', '\tcase strings.Contains(dsn, "#") && false:']])
add('W41-redis-unknown-param-to-go-redis', 'config', [[W+'dsn_redis.go', '\t\tif !redisParamKnown(scheme, key) {', '\t\tif !redisParamKnown(scheme, key) && false {']])
add('W42-skip-verify-without-tls', 'config', [[W+'dsn_redis.go', '\tif q.Has("skip_verify") && scheme != "rediss" && scheme != schemeSentinelTLS {', '\tif false {']])
add('W43-sentinel-addr-without-port', 'config', [[W+'dsn_redis.go', 'err != nil || host == "" || !validPort(port)', 'false && (err != nil || host == "" || !validPort(port))']])
add('W44-node-go-redis-error-quoted', 'config', [[W+'dsn_redis_parse.go', '\t\topt, perr := goredis.ParseURL(dsn)\n\t\tif perr != nil {\n\t\t\treturn RedisAddress{}, errRedisValue', '\t\topt, perr := goredis.ParseURL(dsn)\n\t\tif perr != nil {\n\t\t\treturn RedisAddress{}, perr']])
add('W45-sentinel-go-redis-error-quoted', 'config', [[W+'dsn_redis_parse.go', '\topt, err := goredis.ParseFailoverURL(plain.String())\n\tif err != nil {\n\t\treturn RedisAddress{}, errRedisValue', '\topt, err := goredis.ParseFailoverURL(plain.String())\n\tif err != nil {\n\t\treturn RedisAddress{}, err']])
add('W46-redact-keeps-fragment', 'config', [[W+'redact.go', '\t\tfragment = "#" + Redacted', '\t\tfragment = "#" + u.Fragment']])
add('W47-redact-keeps-unknown-redis-param', 'config', [[W+'redact.go', '\t\tcase !found || known != nil && (err != nil || !known(decoded)):', '\t\tcase !found:']])
add('W48-redact-keeps-param-without-value', 'config', [[W+'redact.go', '\t\tcase !found || known != nil && (err != nil || !known(decoded)):', '\t\tcase found && false || known != nil && (err != nil || !known(decoded)):']])
add('W49-disconnected-replicas-accepted', 'config', [[W+'dsn_redis.go', '"route_randomly", "use_disconnected_replicas"}', '"route_randomly"}']])
# Повторённый параметр адреса redis (кроме addr) — отказ: проверка читала бы
# первое значение, go-redis — последнее; порт addr — числом; «@» вне учётных
# данных отвергает сам разбор; белый список сверен с go-redis
# (dsn_redis_test.go, dsn_redis_parse_test.go, ADR-0081).
add('W50-redis-repeated-param-accepted', 'config', [[W+'dsn_redis.go', '\tif fault := repeatedParam(scheme, q); fault != "" {', '\tif fault := repeatedParam(scheme, q); false && fault != "" {']])
add('W51-addr-port-not-a-number', 'config', [[W+'dsn_redis.go', 'return err == nil && n > 0', 'return err == nil && n >= 0']])
add('W52-at-outside-userinfo-parsed', 'config', [[W+'dsn_redis_parse.go', '\tif err != nil || AtOutsideUserinfo(u) {', '\tif err != nil {']], run='AtOutsideUserinfo')
add('W53-param-list-beyond-go-redis', 'config', [[W+'dsn_redis.go', '"unstable_resp3", "sentinel_username", "sentinel_password")', '"unstable_resp3", "sentinel_username", "sentinel_password", "no_such_option")']], run='ParamLists')
# Адрес Redis Cluster (ADR-0082, dsn_redis_test.go, dsn_redis_parse_test.go):
# номер базы — только 0, чтение с реплик — отказ, учётные данные до «@» — у
# узлов, сертификат каждого узла сверяется с его адресом.
add('W54-cluster-other-db-accepted', 'config', [[W+'dsn_redis_cluster.go', 'err != nil || db != 0 {', 'err != nil && db != 0 {']])
add('W55-cluster-replica-reads-accepted', 'config', [[W+'dsn_redis_cluster.go', '\t\tif q.Has(p) {', '\t\tif false {']])
add('W56-cluster-tls-name-of-first-node', 'config', [[W+'dsn_redis_cluster.go', '\t\topt.TLSConfig.ServerName = ""\n', '']])
add('W57-cluster-password-dropped', 'config', [[W+'dsn_redis_cluster.go', '\topt.Password, _ = u.User.Password()\n', '']])
# Адрес без узла (go-redis подставил бы localhost) и порт узла вне 1–65535 —
# отказ проверки; id арендатора без фигурных скобок — опора раскладки ключей
# Redis (ADR-0082).
add('W58-tenant-id-braces-allowed', 'config', [[W+'validate_tenants.go', "`^[\\p{L}\\p{N}][\\p{L}\\p{N}._-]*$`", "`^[\\p{L}\\p{N}][\\p{L}\\p{N}._{}-]*$`"]])
add('W59-redis-address-without-host', 'config', [[W+'dsn_redis.go', '\tcase scheme != "unix" && u.Hostname() == "":', '\tcase false:']])
add('W60-redis-node-port-unchecked', 'config', [[W+'dsn_redis.go', '\tcase u.Port() != "" && !validPort(u.Port()):', '\tcase false:']])
add('W61-cluster-negative-db-accepted', 'config', [[W+'dsn_redis_cluster.go', 'err != nil || db != 0 {', 'err != nil || db > 0 {']])
# Форма ключ=значение libpq — адрес PostgreSQL у presence.driver = "sql" и
# tenants.dsn, и проверяется она раньше @tcp( и @unix( (ADR-0083): без ветви
# строка снова становится путём к файлу SQLite, и в рабочем каталоге появятся
# каталоги с паролем в имени.
add('W62-postgres-keyvalue-as-file', 'config', [[W+'dsn.go', '\tif keyValueForm.MatchString(trimmed) {', '\tif false && keyValueForm.MatchString(trimmed) {']], run='TestSQLDialectRecognizesPostgresKeyValue')
# Перечитывание пары TLS слушателя по SIGHUP (FR-63, ADR-0077): пара
# перечитывается при любом итоге арендаторов и раньше записи о нём; отказ
# пары арендаторов не отвергает («отказ — целиком» только для арендаторов).
# Загрузчик перечитывания пару не проверяет, загрузчик config и reload —
# проверяет. Держатель отдаёт пару и клиенту без SNI; ALPN — только
# http/1.1. Отбор — тесты TLS_TESTS: полный прогон internal/app долог.
A = 'internal/app/'
TLS_TESTS = 'TLS|Pair'
add('L01-pair-refusal-refuses-tenants', 'app', [[A+'reload_apply.go', '\tout.pairsRefused = !r.certs.reload(listeners)\n\tif err != nil {', '\tout.pairsRefused = !r.certs.reload(listeners)\n\tif err == nil && out.pairsRefused {\n\t\terr = context.Canceled\n\t}\n\tif err != nil {']], run=TLS_TESTS)
add('L02-pair-after-tenants', 'app', [[A+'reload_apply.go', '\tout.pairsRefused = !r.certs.reload(listeners)\n\tif err != nil {\n\t\tr.refuse(err)\n\t\treturn\n\t}\n\tout.tenantsApplied = r.applyTenants(ctx, fresh, env, handed)\n', '\tif err != nil {\n\t\tr.refuse(err)\n\t\treturn\n\t}\n\tout.tenantsApplied = r.applyTenants(ctx, fresh, env, handed)\n\tout.pairsRefused = !r.certs.reload(listeners)\n']], run=TLS_TESTS)
add('L03-moved-never', 'app', [[A+'tlscert.go', '\treturn i >= len(fresh) || fresh[i].Address != h.address || fresh[i].TLS != h.paths', '\treturn false']], run=TLS_TESTS)
add('L04-moved-by-address-only', 'app', [[A+'tlscert.go', '\treturn i >= len(fresh) || fresh[i].Address != h.address || fresh[i].TLS != h.paths', '\treturn i >= len(fresh) || fresh[i].Address != h.address']], run=TLS_TESTS)
add('L05-moved-without-fresh-set', 'app', [[A+'tlscert.go', '\tif fresh == nil {\n\t\treturn false\n\t}\n\treturn i >= len(fresh)', '\treturn i >= len(fresh)']], run=TLS_TESTS)
add('L06-unchanged-pair-reported-changed', 'app', [[A+'tlscert.go', '\tchanged := !slices.EqualFunc(h.current.Load().Certificate, pair.Certificate, bytes.Equal)', '\tchanged := !slices.EqualFunc(h.current.Load().Certificate, pair.Certificate, bytes.Equal) || true']], run=TLS_TESTS)
add('L07-pair-not-swapped', 'app', [[A+'tlscert.go', '\tif changed {\n\t\th.current.Store(pair)\n\t}\n', '']], run=TLS_TESTS)
add('L08-certificates-list-for-clients-without-sni', 'app', [[A+'tlscert.go', '\t\tGetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return h.current.Load(), nil },', '\t\tCertificates:   []tls.Certificate{*h.current.Load()},\n\t\tGetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return h.current.Load(), nil },']], run=TLS_TESTS)
add('L09-h2-negotiated', 'app', [[A+'tlscert.go', '\t\tNextProtos: []string{"http/1.1"},', '\t\tNextProtos: []string{"h2", "http/1.1"},']], run=TLS_TESTS)
add('L10-not-after-kept-after-swap', 'app', [[A+'tlscert.go', '\tc.metrics.TLSCertNotAfter(h.address, pair.Leaf.NotAfter)\n\tc.log.Info(', '\tc.log.Info(']], run=TLS_TESTS)
add('L11-refused-pair-not-counted', 'app', [[A+'tlscert.go', '\t\tc.metrics.TLSReloaded(stats.ReloadRefused)\n', '']], run=TLS_TESTS)
add('L12-not-after-missing-at-start', 'app', [[A+'tlscert.go', '\t\tmetrics.TLSCertNotAfter(lc.Address, pair.Leaf.NotAfter)\n', '']], run=TLS_TESTS)
add('L13-status-omits-pair', 'app', [[A+'notify.go', '\tif o.pairsRefused {\n\t\trefused = append(refused, statusPairsRefused)\n\t}\n', '']], run=TLS_TESTS)
add('L14-reload-loader-checks-pairs', 'config', [[W+'parse.go', '\tif pairs == checkPairs {', '\tif true {']])
add('L15-load-skips-pairs', 'config', [[W+'layer.go', '\treturn loadDisk(file, getenv, environ, checkPairs)', '\treturn loadDisk(file, getenv, environ, leavePairs)']])
add('L16-pair-from-fifo-read', 'config', [[W+'tls_pair.go', 'err == nil && !info.Mode().IsRegular()', 'err == nil && info.IsDir()']], run='NonRegular')
add('L17-hint-on-any-port', 'app', [[A+'listen_hint.go', 'n <= 0 || n >= 1024', 'n <= 0']], run='PrivilegedPort')
add('L18-hint-on-any-refusal', 'app', [[A+'listen_hint.go', '\tif !errors.Is(err, syscall.EACCES) {', '\tif errors.Is(err, syscall.Errno(0)) {']], run='PrivilegedPort')
# Отказ пары, не называющий файлов (разбор, сертификат не от ключа), получает
# оба пути: его видит хук certbot по коду reload.
add('L19-pair-refusal-names-no-files', 'config', [[W+'tls_pair.go', '\t\treturn nil, fmt.Errorf("сертификат %s, ключ %s: %w", t.CertFile, t.KeyFile, err)', '\t\treturn nil, err']], run='TLSPairIsLoaded')
# limits.online_ttl доходит до транспорта: период ping следует ему (ADR-0079).
add('L20-ping-ignores-online-ttl', 'app', [[A+'run.go', '\t\tOnlineTTL:             cfg.Limits.OnlineTTL.Duration(),\n', '']], run='PingsWebSocket')
# bus.retention доходит до драйвера шины redis: buildDrivers кладёт срок в
# зависимости драйверов, фабрика шины — в её параметры (ADR-0080).
add('L21-bus-ignores-retention', 'app', [[A+'factories.go', '\t\t\tRetention:    deps.BusRetention,\n', '']], run='Retention')
add('L22-deps-drop-bus-retention', 'app', [[A+'factories.go', '\tdeps.BusRetention = cfg.Bus.Retention.Duration()\n', '']], run='Retention')
D = 'internal/backend/redis/'
# Конверт, который не кодируется, отказывает пачке как неотправляемой: ядро её
# не повторяет (ADR-0080). Тест — без тега backends: до сети пачка не доходит.
add('D01-unencodable-batch-retryable', 'backend/redis', [[D+'bus.go', 'return fmt.Errorf("%w: %w", push.ErrUnsendable, err)', 'return fmt.Errorf("кодирование пачки: %w", err)']])
# Поток шины (ADR-0080): решения читателя — чистые функции bus_stream.go, их
# тесты без тега backends. Непрерывность доказывает только сама позиция в
# начале страницы; пачка Resumed — чужие конверты в порядке потока, без якорей
# и своих, под потолком по числу и по байтам; порог обрезки — часы Redis минус
# срок хранения.
add('D02-continuity-ignores-position', 'backend/redis', [[D+'bus_stream.go', 'if len(page) == 0 || page[0].ID != pos.id || digest(page[0].Values) != pos.sum {', 'if len(page) == 0 || digest(page[0].Values) != pos.sum {']], run='TestStream')
add('D03-own-envelope-replayed', 'backend/redis', [[D+'bus_stream.go', '\tif env.Origin == bl.origin {\n\t\treturn true\n\t}\n', '']], run='TestStream')
add('D04-replay-count-unbounded', 'backend/redis', [[D+'bus_stream.go', 'return len(bl.envs) <= bl.limit.envelopes && bl.bytes <= bl.limit.bytes', 'return bl.bytes <= bl.limit.bytes']], run='TestStream')
add('D05-replay-bytes-unbounded', 'backend/redis', [[D+'bus_stream.go', 'return len(bl.envs) <= bl.limit.envelopes && bl.bytes <= bl.limit.bytes', 'return len(bl.envs) <= bl.limit.envelopes']], run='TestStream')
add('D06-anchor-not-recognised', 'backend/redis', [[D+'bus_stream.go', 'if _, ok := m.Values[fieldAnchor]; ok {', 'if false {']], run='TestStream')
add('D07-short-page-not-end', 'backend/redis', [[D+'bus_stream.go', 'if len(after) < readCount {', 'if len(after) < 0 {']], run='TestStream')
add('D08-page-position-stuck', 'backend/redis', [[D+'bus_stream.go', '\t\tpos = positionOf(after[len(after)-1])\n', '']], run='TestStream')
add('D09-trim-ignores-retention', 'backend/redis', [[D+'bus_stream.go', 'threshold := last - retention.Milliseconds()', 'threshold := last']], run='TestStream')
# Цикл чтения на подставном источнике (bus_read_test.go): позиция, пропавшая
# при живой связи, — разрыв, а не чтение дальше; дочитывание идёт со страницы
# на страницу; порог обрезки — по последнему ответу Redis, а не по наибольшему;
# непрерывность — по ID и полям записи на позиции.
add('D10-lost-position-read-on', 'backend/redis', [[D+'bus_read.go', '\t\tif !ok {\n\t\t\treturn pos, fmt.Errorf("%w: позиция %s", errLost, pos.id)\n\t\t}', '\t\tif !ok {\n\t\t\tafter = page\n\t\t\t_ = fmt.Errorf("%w: позиция %s", errLost, pos.id)\n\t\t}']], run='TestStream')
add('D11-resume-stuck-on-first-page', 'backend/redis', [[D+'bus_resume.go', 'case pageMore:\n\t\t\tpos = next', 'case pageMore:\n\t\t\t_ = next']], run='TestStream')
add('D12-trim-clock-keeps-maximum', 'backend/redis', [[D+'bus_tail.go', 'b.last.Store(ms)', 'b.last.Store(max(ms, b.last.Load()))']], run='TestStream')
add('D13-continuity-ignores-content', 'backend/redis', [[D+'bus_stream.go', 'if len(page) == 0 || page[0].ID != pos.id || digest(page[0].Values) != pos.sum {', 'if len(page) == 0 || page[0].ID != pos.id {']], run='TestStream')
# Правила чтения без сервера (bus_follow_test.go): позиция в follow идёт за
# прочитанным, а не за якорем тишины; «сервер не ответил» — только по
# истечении срока ожидания и не на подключении; подписка без позиции — Resync
# без чтения от пустого начала; отпечаток — по именам полей; якоря одного
# процесса различимы.
add('D14-follow-position-stuck', 'backend/redis', [[D+'bus_read.go', '\t\t\tpos = positionOf(after[len(after)-1])\n', '']], run='TestStream')
add('D15-silence-anchor-assigned', 'backend/redis', [[D+'bus_read.go', 'if _, aerr := src.anchor(ctx); aerr != nil {', 'var aerr error\n\t\t\tif pos, aerr = src.anchor(ctx); aerr != nil {']], run='TestStream')
add('D16-any-wait-failure-is-silence', 'backend/redis', [[D+'bus_tail.go', 'if expired && !dial && waited >= idle {', 'if !dial || expired || waited >= idle {']], run='TestStream')
add('D17-dial-timeout-is-silence', 'backend/redis', [[D+'bus_tail.go', 'if expired && !dial && waited >= idle {', 'if expired && (dial || !dial) && waited >= idle {']], run='TestStream')
add('D18-silence-before-idle', 'backend/redis', [[D+'bus_tail.go', 'if expired && !dial && waited >= idle {', 'if expired && !dial && waited >= 0 {']], run='TestStream')
add('D19-no-position-read-from-empty', 'backend/redis', [[D+'bus_resume.go', 'if pos.id == "" {', 'if false {']], run='TestStream')
add('D20-digest-unsorted', 'backend/redis', [[D+'bus_stream.go', 'for _, k := range slices.Sorted(maps.Keys(values)) {', 'for _, k := range slices.Collect(maps.Keys(values)) {']], run='TestStream')
add('D21-anchors-not-numbered', 'backend/redis', [[D+'bus_tail.go', 'strconv.FormatUint(b.anchors.Add(1), 10)', 'strconv.FormatUint(b.anchors.Load(), 10)']], run='TestStream')
# Политика вытеснения Redis шины (ADR-0080, решение (г)), тесты без тега
# backends (bus_policy_test.go): allkeys-* — запись warn, непрочитанная
# политика — info, отказ связи отвергает соединение; любые ключи вытесняет всё
# семейство allkeys-*, а не одна allkeys-lru.
add('D22-bus-evicting-policy-silent', 'backend/redis', [[D+'bus_policy.go', 'case evictsAny(policy):', 'case false:']], run='Policy')
add('D23-evicting-policy-only-lru', 'backend/redis', [[D+'policy.go', 'strings.HasPrefix(policy, "allkeys-")', 'strings.HasPrefix(policy, "allkeys-lru")']], run='Policy')
add('D24-bus-hidden-policy-silent', 'backend/redis', [[D+'bus_policy.go', 'case errors.Is(err, errPolicyHidden):', 'case errors.Is(err, errPolicyHidden) && false:']], run='Policy')
add('D25-bus-policy-unanswered-accepted', 'backend/redis', [[D+'bus_policy.go', '\tcase err != nil && !errors.Is(err, errPolicyHidden):\n\t\treturn err', '\tcase err != nil && !errors.Is(err, errPolicyHidden):\n\t\treturn nil']], run='Policy')
# Политика вытеснения на каждом новом соединении (ADR-0081, policy_test.go):
# новым считается только ответ, отличный от прошлого, отказ связи ответом не
# считается; Sentinel не спрашивается. Хранилище отвергает allkeys-* до
# перезапуска, и отказ партии на новом соединении — определённый: скрипт не
# уходил.
add('D26-policy-every-answer-new', 'backend/redis', [[D+'policy.go', '\tif c.known[i] && c.seen[i] == policy {', '\tif false {']], run='Policy')
add('D27-policy-asked-of-sentinel', 'backend/redis', [[D+'policy.go', '\tcase sentinel:\n\t\treturn nil', '\tcase sentinel && false:\n\t\treturn nil']], run='Policy')
add('D28-policy-break-is-answer', 'backend/redis', [[D+'policy.go', '\tcase err != nil:\n\t\treturn false\n', '']], run='Policy')
add('D29-store-evicting-policy-accepted', 'backend/redis', [[D+'store_check.go', '\tcase evictsAny(policy):\n\t\tvar refusal', '\tcase false:\n\t\tvar refusal']], run='Policy')
add('D30-store-refusal-forgotten', 'backend/redis', [[D+'store_check.go', '\t\ts.refused.CompareAndSwap(nil, &refusal)\n', '']], run='Policy')
add('D31-policy-refusal-uncertain', 'backend/redis', [[D+'store_commit.go', 'errors.Is(err, goredis.ErrClosed), errors.Is(err, errEvictingPolicy),', 'errors.Is(err, goredis.ErrClosed),']], run='Policy')
# Проверка политики висит на каждом новом соединении хранилища и обоих
# клиентов шины, у одного узла и за Sentinel (connect_test.go); отказ
# политики при первой связи — отказ сборки хранилища. Отказ соединения —
# только на преходящем ответе CONFIG GET (BUSY, LOADING, MASTERDOWN,
# TRYAGAIN), любой другой ответ скрывает политику; обрыв на подготовке
# соединения — определённый исход партии и у живого клиента go-redis, а
# причина обрыва видна errors.As сквозь обёртку (policy_test.go,
# prepare_resp_test.go, ADR-0081).
add('D35-failover-without-policy-check', 'backend/redis', [[D+'redis.go', '\t\tif check != nil {\n\t\t\topt.OnConnect = check.onConnect\n\t\t}\n\t\treturn goredis.NewFailoverClient(opt), nil', '\t\treturn goredis.NewFailoverClient(opt), nil']], run='Policy')
add('D36-node-without-policy-check', 'backend/redis', [[D+'redis.go', '\tif check != nil {\n\t\topt.OnConnect = check.onConnect\n\t}\n\treturn goredis.NewClient(opt), nil', '\treturn goredis.NewClient(opt), nil']], run='Policy')
add('D37-store-without-policy-check', 'backend/redis', [[D+'store.go', 'client, err := newClient(o.DSN, p, &s.policy)', 'client, err := newClient(o.DSN, p, nil)']], run='Policy')
add('D38-bus-publish-without-policy-check', 'backend/redis', [[D+'bus.go', 'client, err := newClient(o.DSN, pl, &b.policy)', 'client, err := newClient(o.DSN, pl, nil)']], run='Policy')
add('D39-bus-reader-without-policy-check', 'backend/redis', [[D+'bus.go', 'return newClient(b.dsn, newPool(b.pool.opTimeout, 1), &b.policy)', 'return newClient(b.dsn, newPool(b.pool.opTimeout, 1), nil)']], run='Policy')
add('D40-start-forgives-evicting-policy', 'backend/redis', [[D+'store_check.go', '\tif err == nil || errors.Is(err, errEvictingPolicy) {\n\t\treturn err\n\t}', '\tif err == nil {\n\t\treturn err\n\t}']], run='Policy')
add('D41-any-reply-hides-policy', 'backend/redis', [[D+'policy.go', '!slices.ContainsFunc(transientReplies,', '!slices.ContainsFunc([]string{},']], run='Policy|Transient')
add('D42-prepare-failure-uncertain', 'backend/redis', [[D+'store_commit.go', '\t\terrors.As(err, &prepare):', '\t\terrors.As(err, &prepare) && false:']], run='Policy|Preparing')
add('D43-hello-failure-bare', 'backend/redis', [[D+'policy.go', '\tcase err != nil:\n\t\treturn prepareError{err}\n\tcase sentinel:', '\tcase err != nil:\n\t\treturn err\n\tcase sentinel:']], run='Policy|Preparing')
add('D46-any-reply-refuses-connection', 'backend/redis', [[D+'policy.go', 'case errors.As(err, &answer) && !slices.ContainsFunc(', 'case errors.As(err, &answer) && false && !slices.ContainsFunc(']], run='Transient')
add('D47-transient-replies-cut', 'backend/redis', [[D+'policy.go', '"BUSY", "LOADING", "MASTERDOWN", "TRYAGAIN"', '"BUSY", "LOADING"']], run='Transient')
add('D48-prepare-error-hides-cause-from-as', 'backend/redis', [[D+'policy.go', 'func (e prepareError) As(target any) bool { return errors.As(e.cause, target) }', 'func (e prepareError) As(target any) bool { return false }']], run='PrepareError')
add('D49-prepare-error-unwrapped', 'backend/redis', [[D+'policy.go', 'func (e prepareError) Is(target error) bool { return errors.Is(e.cause, target) }', 'func (e prepareError) Is(target error) bool { return errors.Is(e.cause, target) }\n\nfunc (e prepareError) Unwrap() error { return e.cause }']], run='Preparing')
# Redis Cluster (ADR-0082): проверка политики — у клиента каждого узла;
# скрипт партии — одной попыткой и на клиенте Cluster: переадресация
# MOVED/ASK безопасна, повтора после обрыва нет (rediscluster_resp_test.go);
# реплика с allkeys-* отвергает своё соединение, а не хранилище, и её ответы
# новыми считаются отдельно от мастеров (policy_test.go).
add('D50-script-retried-after-break', 'backend/redis', [[D+'store_commit_once.go', 'func (onceCmd) NoRetry() bool { return true }', 'func (onceCmd) NoRetry() bool { return false }']], run='RedisCluster|Preparing')
add('D51-cluster-without-policy-check', 'backend/redis', [[D+'redis.go', '\t\tif check != nil {\n\t\t\topt.OnConnect = check.onConnect\n\t\t}\n\t\treturn goredis.NewClusterClient(opt), nil', '\t\treturn goredis.NewClusterClient(opt), nil']], run='Policy')
add('D52-store-replica-hook-missing', 'backend/redis', [[D+'store.go', 's.policy.react, s.policy.replica = s.notePolicy, s.noteReplicaPolicy', 's.policy.react = s.notePolicy']], run='Replica')
add('D53-replica-answers-share-freshness', 'backend/redis', [[D+'policy.go', '\tif replica {\n\t\ti = 1\n\t}\n', '']], run='Replica')
add('D54-evicting-replica-refuses-store', 'backend/redis', [[D+'store_check.go', '\tif err != nil || !evictsAny(policy) {\n\t\treturn s.notePolicy(policy, err, fresh)', '\tif true {\n\t\treturn s.notePolicy(policy, err, fresh)']], run='Replica')
add('D55-replica-role-ignored', 'backend/redis', [[D+'policy.go', 'hello.Val()["role"] == "replica"', 'false']], run='Replica')
# Раскладка ключей под Redis Cluster (keys_test.go, ADR-0082): ключи
# арендатора — с его хеш-тегом, реестры сборщика мусора — у каждого
# арендатора свои, в его слоте: иначе скрипт партии в Cluster — CROSSSLOT.
add('D44-tenant-key-without-hash-tag', 'backend/redis', [[D+'keys.go', 'return prefix + ":{" + tenant + "}:" }', 'return prefix + ":" + tenant + ":" }']], run='ShareTenantSlot|ShareTheirSlots')
add('D45-global-gc-registry', 'backend/redis', [[D+'store_keys.go', '{ return tenantSlot(s.prefix, tenant) + "gc:msg" }', '{ return s.prefix + ":gc:msg" }'], [D+'store_keys.go', 'return tenantSlot(s.prefix, tenant) + "gc:idx"', 'return s.prefix + ":gc:idx"']], run='ShareTenantSlot')
# Сборщик мусора обходит арендаторов, которым процесс писал, пока записанное
# может быть живо, — срок реестров, — и последний раз после него; отказ
# одного арендатора обход не прерывает; партия не ходит в Redis ни за чем,
# кроме скрипта; ключ арендатора с именем служебного тега не совпадает со
# служебным (store_gc_resp_test.go, keys_test.go, ADR-0082).
add('D56-gc-stops-at-broken-tenant', 'backend/redis', [[D+'store_gc.go', '\t\t\terrs = append(errs, fmt.Errorf("сборка мусора арендатора %q: %w", tenant, err))\n', '\t\t\terrs = append(errs, fmt.Errorf("сборка мусора арендатора %q: %w", tenant, err))\n\t\t\tbreak\n']], run='GarbageGoesOn')
add('D57-forget-before-visit', 'backend/redis', [[D+'store_gc.go', '\tremoved := 0\n\tvar errs []error\n\tfor _, tenant := range s.writtenTenants() {', '\ts.forget(now)\n\tremoved := 0\n\tvar errs []error\n\tfor _, tenant := range s.writtenTenants() {'], [D+'store_gc.go', '\t// успевает обойти последний раз.\n\ts.forget(now)\n', '\t// успевает обойти последний раз.\n']], run='HistoryExpires')
add('D58-forget-before-registries-expire', 'backend/redis', [[D+'store_tenants.go', '\thorizon := s.registryTTL()', '\thorizon := s.registryTTL() - registrySlack']], run='HistoryExpires')
add('D59-tenants-never-forgotten', 'backend/redis', [[D+'store_tenants.go', '\t\t\tdelete(s.written, tenant)', '\t\t\t_ = tenant']], run='HistoryExpires')
add('D60-registry-without-slack', 'backend/redis', [[D+'store_keys.go', 'const registrySlack = time.Hour', 'const registrySlack = 0']], run='Outlive|HistoryExpires')
add('D61-process-key-without-uid-mark', 'backend/redis', [[D+'presence_processes.go', 'return p.prefix + ":{proc}:uid:" + uid', 'return p.prefix + ":{proc}:" + uid']], run='NeverMatchServiceKeys')
add('D62-commit-asks-redis-for-gc', 'backend/redis', [[D+'store_commit.go', '\ts.note(tenant)\n', '\ts.note(tenant)\n\t_ = s.client.ZAdd(ctx, s.prefix+":{gc}:tenants", goredis.Z{Score: 1, Member: tenant}).Err()\n']], run='NothingButTheScript')
add('D63-commit-pings', 'backend/redis', [[D+'store_commit.go', '\ts.note(tenant)\n', '\ts.note(tenant)\n\t_ = s.client.Ping(ctx).Err()\n']], run='NothingButTheScript')
add('D64-horizon-not-extended', 'backend/redis', [[D+'store_tenants.go', 'if last, ok := s.written[tenant]; !ok || now.After(last) {', 'if _, ok := s.written[tenant]; !ok {']], run='HistoryExpires')
add('D65-call-token-not-new', 'backend/redis', [[D+'store_commit.go', 'if _, err := rand.Read(b); err != nil {', 'if _, err := rand.Read(b[:0]); err != nil {']], run='CallKeyIsAlwaysNew')
add('D66-gc-order-unsorted', 'backend/redis', [[D+'store_tenants.go', '\tslices.Sort(out)\n', '\tslices.Reverse(out)\n']], run='Sorted')
# Вычистка мёртвых записей процессов (FR-40): безусловные SREM+DEL сносили бы
# запись, переизданную между выборкой и уборкой; скрипт сверяет значение.
add('D67-process-cleanup-unconditional', 'backend/redis', [[D+'presence_processes.go', '\tkeys := make([]string, 0, len(dead)+1)\n\tkeys = append(keys, index)\n\targs := make([]any, 0, 2*len(dead))\n\tfor _, uid := range dead {\n\t\tkeys = append(keys, p.processKey(uid))\n\t\targs = append(args, uid)\n\t}\n\tfor _, v := range observed {\n\t\targs = append(args, v)\n\t}\n\tif _, err := forgetScript.Run(ctx, p.client, keys, args...).Int(); err != nil {', '\tkeys := make([]string, len(dead))\n\tfor i, uid := range dead {\n\t\tkeys[i] = p.processKey(uid)\n\t}\n\tpipe := p.client.Pipeline()\n\tpipe.SRem(ctx, index, dead)\n\tpipe.Del(ctx, keys...)\n\tif _, err := pipe.Exec(ctx); err != nil {']], run='TestProcessCleanupIsOneConditionalScript')

# Партия SQL (ADR-0084). Q01, Q02, Q03, Q05 и Q08 требуют GOFLAGS=-tags=backends
# и живых СУБД (Q08 — только TEST_POSTGRES_DSN); Q04, Q06 и Q07 — без сервисов.
Q = 'internal/backend/sqldb/'
add('Q01-commit-conflict-as-uncertain', 'backend/sqldb', [[Q+'commit.go', 'if transactionConflict(s.d.name, err) {', 'if false {']], run='TestCommitRetriesDefiniteRollbackAtCommit')
add('Q02-transaction-not-retried', 'backend/sqldb', [[Q+'commit.go', 'const maxAttempts = 3', 'const maxAttempts = 1']], run='TestCommitRetriesDefiniteRollbackAtCommit')
add('Q03-unknown-commit-retried', 'backend/sqldb', [[Q+'commit.go', '|| !transactionConflict(s.d.name, err)', '|| (!transactionConflict(s.d.name, err) && !errors.Is(err, push.ErrUncertain))']], run='TestCommitLostReplyRemainsUncertain')
add('Q04-3101-not-conflict', 'backend/sqldb', [[Q+'commit_retry.go', 'my.Number == 1213 || my.Number == 3101', 'my.Number == 1213']], run='TestTransactionConflictRecognizesOnlyDefiniteRollbacks')
begin_op = 'ctx, cancel, err := s.begin(ctx)\n\tif err != nil {\n\t\treturn nil, err\n\t}\n\tdefer cancel()'
add('Q05-op-deadline-per-attempt', 'backend/sqldb', [[Q+'commit.go', '\t'+begin_op+'\n', ''], [Q+'commit.go', 'for attempt := 1; ; {', 'for attempt := 1; ; {\n\t\t'+begin_op]], run='TestCommitRetryUsesSingleOperationDeadline')
add('Q06-keyvalue-url-as-dsn-url', 'backend/sqldb', [[Q+'dsn.go', 'if scheme == "" {', 'if !strings.Contains(dsn, "://") {']], run='TestPostgresKeyValueWithURLValueReachesDriver')
# Вычистка мёртвых записей (FR-40): удаление только по uid сносило бы запись,
# переизданную между выборкой и уборкой; условие at <= ? её бережёт.
add('Q07-process-cleanup-unconditional', 'backend/sqldb', [[Q+'processes.go', '\tdeadline := p.now().Add(-p.ttl).UnixNano()\n\targs := make([]any, len(dead)+1)\n\targs[0] = deadline\n\tfor i, uid := range dead {\n\t\targs[i+1] = uid\n\t}\n\tstmt := `DELETE FROM presence_processes WHERE at <= ? AND uid IN (?` + // склеиваются только placeholders\n\t\tstrings.Repeat(", ?", len(dead)-1) + `)`', '\targs := make([]any, len(dead))\n\tfor i, uid := range dead {\n\t\targs[i] = uid\n\t}\n\tstmt := `DELETE FROM presence_processes WHERE uid IN (?` + // склеиваются только placeholders\n\t\tstrings.Repeat(", ?", len(dead)-1) + `)`']], run='TestProcessCleanupKeepsRecordRepublishedAfterScan')

# Сверка версии схемы на чтение — операция порта со сроком op_timeout: без
# срока PostgreSQL, замолчавший на запросе версии после удачного Ping, держал
# бы inspect (context.Background) вечно.
add('Q08-checkversion-no-deadline', 'backend/sqldb', [[Q+'migrate.go', '\tctx, cancel := db.op(ctx)\n\tdefer cancel()\n\twant := len(steps)', '\twant := len(steps)']], run='TestReadOnlySchemaCheckBoundedByOpTimeout')
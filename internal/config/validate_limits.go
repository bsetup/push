package config

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Знаки и диапазоны чисел и длительностей конфигурации. Ноль и отрицательное
// значение — не «без предела», а ошибка: max_payload = 0 молча выключил бы
// предел размера тела, нулевой message_ttl сделал бы каждое сообщение
// эфемерным, а нулевой срок драйвер подменил бы умолчанием. Исключения —
// max_connections, max_connections_per_addr и пороги частоты rate_limit_*:
// ноль у них — умолчание, у пределов соединений оно значит «без предела»
// (limitProblems, ADR-0056).

// maxPayloadCeiling — потолок limits.max_payload. Тело запроса
// становится телом сообщения, а сообщение — строкой хранилища, и у каждого
// драйвера свой предел: у MySQL это колонка тела и max_allowed_packet. 16 МиБ —
// наибольший размер, который все драйверы принимают при настройках СУБД по
// умолчанию вместе со служебными полями сообщения (site/content/docs/configuration/params.md).
const maxPayloadCeiling = 16 << 20

// MaxChannelsPerListCeiling — потолок limits.max_channels_per_request
// (ADR-0037). Предел длины списка действует и на CHANNEL_ID подписки, а список
// подписки целиком уходит одним запросом отметки присутствия: у SQL-драйверов —
// четыре плейсхолдера на метку и до двух меток на канал. Самый тесный предел
// числа плейсхолдеров в одном запросе — 32 766 у SQLite (у MySQL и PostgreSQL
// 65 535); тысяча каналов — 8 001, вчетверо ниже. Экспортирован ради
// контрактного набора Presence: драйвер обязан принимать список такой длины.
const MaxChannelsPerListCeiling = 1000

// MinOnlineTTL — нижняя граница limits.online_ttl: ожидание long-polling
// (FR-13). Метку присутствия опроса продлевает только подписка, и срок короче
// ожидания гасил бы метку посреди опроса. Граница держит и частоту ping:
// период следует online_ttl и короче границы не бывает (ADR-0079).
// Экспортирована ради теста транспорта, который сверяет её с ожиданием опроса:
// config не может импортировать transport.
const MinOnlineTTL = 40 * time.Second

// maxBufferCeiling — потолок server.max_buffer_bytes: гигабайт на одно
// соединение. Предел ловит опечатку лишним нулём — тысяча медленных клиентов с
// таким буфером уже съедает терабайт.
const maxBufferCeiling = 1 << 30

// instanceSuffixGrammar — допустимый server.instance_suffix: суффикс входит в
// uid процесса, а uid — в вывод inspect -processes, в ключи Redis и в строку
// таблицы процессов (ADR-0019), и пробел, «/» или перевод строки там неуместны.
var instanceSuffixGrammar = regexp.MustCompile(`^[A-Za-z0-9._-]{0,32}$`)

// checkServer проверяет секцию [server].
func (c Config) checkServer(add reporter) {
	s := c.Server
	if !instanceSuffixGrammar.MatchString(s.InstanceSuffix) {
		add("server.instance_suffix = %q: допустимы латинские буквы, цифры, «.», «_» и «-», не длиннее 32 символов — "+
			"суффикс входит в uid процесса (ADR-0019)", s.InstanceSuffix)
	}
	positive(add, "server.read_header_timeout", s.ReadHeaderTimeout)
	positive(add, "server.idle_timeout", s.IdleTimeout)
	positive(add, "server.shutdown_timeout", s.ShutdownTimeout)
	if s.ShutdownDelay < 0 {
		add("server.shutdown_delay = %s: пауза не бывает отрицательной", s.ShutdownDelay)
	}
	if s.MaxHeaderBytes <= 0 {
		add("server.max_header_bytes = %d: предел заголовков обязан быть больше нуля", s.MaxHeaderBytes)
	}
	positive(add, "server.read_body_timeout", s.ReadBodyTimeout)
	c.checkWriterBuffer(add)
	// Интервал читает только цикл перечитывания таблицы арендаторов, а
	// time.NewTicker с неположительным периодом паникует.
	if c.Tenants.Source != TenantSourceConfig && c.Tenants.ReloadInterval <= 0 {
		add("tenants.reload_interval = %s при tenants.source = %q: период опроса таблицы арендаторов обязан быть больше нуля",
			c.Tenants.ReloadInterval, c.Tenants.Source)
	}
}

// checkWriterBuffer проверяет предел буфера писателя (ADR-0043). Пустой
// буфер принимает сообщение любого размера, поэтому доставку одиночного
// сообщения предел не запрещает никогда. Но цена сообщения в буфере — тело
// плюс накладные расходы (protocol.Outgoing.Size), и сообщение предельного
// размера рядом с другими помещается только в буфер от двух таких цен. При
// пределе, равном max_payload (так в умолчаниях), оно проходит лишь в пустой
// буфер; при пределе меньше max_payload сообщения крупнее предела тоже
// проходят только поодиночке, и клиенту, отставшему хоть на одно, достаётся
// переполнение. Поэтому проверка «не меньше предела тела, общего и каждого
// арендатора» ловит явную ошибку настройки (перепутанные единицы или забытый
// буфер при поднятом max_payload), а не гарантию. Ужесточать её до двух цен
// значило бы удвоить умолчание и с ним бюджет памяти на медленных клиентах
// (N × max_buffer_bytes, site/content/docs/deployment/capacity.md) ради сообщений, которых
// у портала почти не бывает. Арендатор, унаследовавший общий предел, не
// повторяет отказ общего.
func (c Config) checkWriterBuffer(add reporter) {
	size := c.Server.MaxBufferBytes
	switch {
	case size <= 0:
		add(
			"server.max_buffer_bytes = %d: предел буфера писателя обязан быть больше нуля — ноль не означает «без предела»",
			size,
		)
		return
	case size > maxBufferCeiling:
		add("server.max_buffer_bytes = %d больше потолка %d (1 ГиБ на соединение)", size, maxBufferCeiling)
		return
	}
	if c.Limits.MaxPayload > size {
		add("server.max_buffer_bytes = %d меньше limits.max_payload = %d: сообщения крупнее буфера "+
			"проходили бы только в пустой буфер, по одному", size, c.Limits.MaxPayload)
	}
	for _, t := range c.TenantList {
		if t.Limits.MaxPayload > size && t.Limits.MaxPayload != c.Limits.MaxPayload {
			add("%s: limits.max_payload = %d больше server.max_buffer_bytes = %d: сообщения крупнее "+
				"буфера проходили бы только в пустой буфер, по одному", tenantRef(t), t.Limits.MaxPayload, size)
		}
	}
}

// checkLimits проверяет общие [limits] и лимиты каждого арендатора — уже
// унаследованные, то есть те, с которыми арендатор будет работать. Нарушение,
// унаследованное от общей секции, у арендатора не повторяется: чинить его
// надо в [limits], и тот же текст N раз ничего не добавил бы. Собственное
// нарушение арендатора — ключ, заданный им самим, — называется всегда, даже
// совпав с общим слово в слово: иначе эксплуатант узнал бы о нём, только
// исправив [limits] и запустив процесс ещё раз.
func (c Config) checkLimits(add reporter) {
	global := limitProblems("limits", c.Limits)
	inherited := map[string]bool{}
	for _, p := range global {
		add("%s", p)
		inherited[strings.TrimPrefix(p, "limits")] = true
	}
	for _, t := range c.TenantList {
		section := tenantRef(t) + ": limits"
		for _, p := range limitProblems(section, t.Limits) {
			rest := strings.TrimPrefix(p, section)
			if inherited[rest] && !t.ownLimits[problemKey(rest)] {
				continue
			}
			add("%s", p)
		}
	}
}

// problemKey — ключ лимита из текста нарушения «.ключ = значение: …».
func problemKey(rest string) string {
	key, _, _ := strings.Cut(strings.TrimPrefix(rest, "."), " ")
	return key
}

// limitProblems проверяет один набор лимитов. Сроки, считаемые в протоколе
// целыми секундами, — не меньше секунды: срок в полсекунды превратился бы в
// ноль секунд, а потолок expiry в ноль секунд не ограничивал бы ничего.
// online_ttl — не меньше MinOnlineTTL.
func limitProblems(section string, l Limits) []string {
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	key := func(name string) string { return section + "." + name }

	switch {
	case l.MaxPayload <= 0:
		add("%s = %d: предел тела обязан быть больше нуля — ноль не означает «без предела»", key("max_payload"), l.MaxPayload)
	case l.MaxPayload > maxPayloadCeiling:
		add("%s = %d больше потолка %d (16 МиБ): сообщение такого размера не примет хранилище",
			key("max_payload"), l.MaxPayload, maxPayloadCeiling)
	}
	if l.MaxMessagesPerRequest <= 0 {
		add("%s = %d: предел обязан быть больше нуля — иначе отвергалась бы любая публикация",
			key("max_messages_per_request"), l.MaxMessagesPerRequest)
	}
	switch {
	case l.MaxChannelsPerRequest <= 0:
		add("%s = %d: предел обязан быть больше нуля — иначе отвергались бы любая публикация и подписка",
			key("max_channels_per_request"), l.MaxChannelsPerRequest)
	case l.MaxChannelsPerRequest > MaxChannelsPerListCeiling:
		add("%s = %d больше потолка %d: подписку такой длины не отметит в присутствии SQL-драйвер",
			key("max_channels_per_request"), l.MaxChannelsPerRequest, MaxChannelsPerListCeiling)
	}
	if l.MaxConnPerChannel <= 0 {
		add("%s = %d: предел обязан быть больше нуля — иначе каждое новое соединение вытесняло бы предыдущее",
			key("max_conn_per_channel"), l.MaxConnPerChannel)
	}
	// У пределов соединений ноль — «без предела» и умолчание (ADR-0056), как
	// у порогов частоты; отрицательное значение — опечатка.
	if l.MaxConnections < 0 {
		add("%s = %d: предел соединений не бывает отрицательным — без предела означает 0",
			key("max_connections"), l.MaxConnections)
	}
	if l.MaxConnectionsPerAddr < 0 {
		add("%s = %d: предел соединений не бывает отрицательным — без предела означает 0",
			key("max_connections_per_addr"), l.MaxConnectionsPerAddr)
	}
	atLeastSecond(add, key("message_ttl"), l.MessageTTL)
	atLeastSecond(add, key("channel_ttl"), l.ChannelTTL)
	if l.OnlineTTL < Duration(MinOnlineTTL) {
		add("%s = %s: срок не меньше %s, ожидания long-polling — иначе метка присутствия истекала бы "+
			"посреди опроса (ADR-0079)", key("online_ttl"), l.OnlineTTL, MinOnlineTTL)
	}
	// Ноль онлайн-добавки драйверы присутствия подменяли бы своим
	// defaultOnlineDelta.
	positive(add, key("online_delta"), l.OnlineDelta)
	for _, r := range []struct {
		name  string
		value int
	}{
		{"rate_limit_pub_rps", l.RateLimitPubRPS},
		{"rate_limit_pub_burst", l.RateLimitPubBurst},
		{"rate_limit_sub_rps", l.RateLimitSubRPS},
		{"rate_limit_sub_burst", l.RateLimitSubBurst},
	} {
		// Ноль порога — умолчание ограничителя (FR-36), отрицательное
		// значение — опечатка.
		if r.value < 0 {
			add("%s = %d: порог частоты не бывает отрицательным", key(r.name), r.value)
		}
	}
	return problems
}

func positive(add reporter, key string, d Duration) {
	if d <= 0 {
		add("%s = %s: длительность обязана быть больше нуля", key, d)
	}
}

func atLeastSecond(add reporter, key string, d Duration) {
	if d < Duration(time.Second) {
		add("%s = %s: срок не меньше секунды — в протоколе он считается целыми секундами", key, d)
	}
}

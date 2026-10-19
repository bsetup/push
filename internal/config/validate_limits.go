package config

// Проверки [limits] и поарендных лимитов. Диапазоны и знаки лимитов — шаг 22
// (П8-02); здесь пока только потолки: размера тела и длины списка каналов.

// maxPayloadCeiling — потолок limits.max_payload (П5-13). Тело запроса
// становится телом сообщения, а сообщение — строкой хранилища, и у каждого
// драйвера свой предел: у MySQL это колонка тела и max_allowed_packet. 16 МиБ —
// наибольший размер, который все драйверы принимают при настройках СУБД по
// умолчанию вместе со служебными полями сообщения (docs/configuration.md §5).
const maxPayloadCeiling = 16 << 20

// MaxChannelsPerListCeiling — потолок limits.max_channels_per_request (П3-12,
// ADR-0037). Предел длины списка действует и на CHANNEL_ID подписки, а список
// подписки целиком уходит одним запросом отметки присутствия: у SQL-драйверов —
// четыре плейсхолдера на метку и до двух меток на канал. Самый тесный предел
// числа плейсхолдеров в одном запросе — 32 766 у SQLite (у MySQL и PostgreSQL
// 65 535); тысяча каналов — 8 001, вчетверо ниже. Экспортирован ради
// контрактного набора Presence: драйвер обязан принимать список такой длины.
const MaxChannelsPerListCeiling = 1000

// checkPayloadCeiling проверяет потолок размера тела — и общий, и поарендный:
// арендатор с собственным max_payload пишет в то же хранилище.
func (c Config) checkPayloadCeiling(add reporter) {
	if c.Limits.MaxPayload > maxPayloadCeiling {
		add("limits.max_payload = %d больше потолка %d (16 МиБ): сообщение такого размера не примет хранилище (П5-13)",
			c.Limits.MaxPayload, maxPayloadCeiling)
	}
	for i, t := range c.TenantList {
		if t.Limits.MaxPayload > maxPayloadCeiling {
			add("tenant[%d].limits.max_payload = %d больше потолка %d (16 МиБ): сообщение такого размера не примет хранилище (П5-13)",
				i, t.Limits.MaxPayload, maxPayloadCeiling)
		}
	}
}

// checkChannelsCeiling проверяет потолок длины списка каналов — и общий, и
// поарендный: подписка арендатора отмечает присутствие тем же драйвером.
func (c Config) checkChannelsCeiling(add reporter) {
	if c.Limits.MaxChannelsPerRequest > MaxChannelsPerListCeiling {
		add("limits.max_channels_per_request = %d больше потолка %d: подписку такой длины не отметит в присутствии SQL-драйвер (П3-12)",
			c.Limits.MaxChannelsPerRequest, MaxChannelsPerListCeiling)
	}
	for i, t := range c.TenantList {
		if t.Limits.MaxChannelsPerRequest > MaxChannelsPerListCeiling {
			add("tenant[%d].limits.max_channels_per_request = %d больше потолка %d: подписку такой длины не отметит в присутствии SQL-драйвер (П3-12)",
				i, t.Limits.MaxChannelsPerRequest, MaxChannelsPerListCeiling)
		}
	}
}

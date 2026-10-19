package config

// Проверки [limits] и поарендных лимитов. Диапазоны и знаки лимитов — шаг 22
// (П8-02); здесь пока только потолок размера тела.

// maxPayloadCeiling — потолок limits.max_payload (П5-13). Тело запроса
// становится телом сообщения, а сообщение — строкой хранилища, и у каждого
// драйвера свой предел: у MySQL это колонка тела и max_allowed_packet. 16 МиБ —
// наибольший размер, который все драйверы принимают при настройках СУБД по
// умолчанию вместе со служебными полями сообщения (docs/configuration.md §5).
const maxPayloadCeiling = 16 << 20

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

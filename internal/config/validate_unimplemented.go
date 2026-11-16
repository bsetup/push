package config

// checkUnimplemented — временный заслон до шагов 5–6 плана доработки: схема
// уже знает publish_auth = "basic" и server.cloud_mode, а транспорт их ещё
// не исполняет. Без заслона сервер поднялся бы с basic-арендатором, чью
// публикацию никто не проверяет, — ровно тот молчаливый отказ, против
// которого всё остальное в валидаторе. Снимается целиком — функция, её
// вызовы в validate и validateTenants и её тест — шагами, которые эти режимы
// реализуют.
func (c Config) checkUnimplemented(add reporter) {
	if c.Server.CloudMode {
		add("server.cloud_mode = true: облачный режим ещё не реализован — сервер не проверял бы подпись " +
			"публикации (ADR-0076)")
	}
	for _, t := range c.TenantList {
		if t.PublishAuth == PublishAuthBasic {
			add("%s: publish_auth = \"basic\" ещё не реализован — сервер не проверял бы пароль публикации "+
				"(ADR-0075)", tenantRef(t))
		}
	}
}

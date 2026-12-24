package config

// ResolvedSource — один источник состояния процесса в том виде, в каком его
// печатает подкоманда config: порт (или источник арендаторов), выбранный
// драйвер и адрес, к которому процесс подключится.
//
// Тип живёт здесь, а не в cmd: знание «пользуется ли драйвер строкой
// подключения» лежит в таблице driversRequiringDSN, и вторая его копия
// разъехалась бы с первой при добавлении драйвера.
type ResolvedSource struct {
	// Label — подпись строки вывода: три порта плюс источник арендаторов.
	Label string
	// Name — имя драйвера или значение tenants.source.
	Name string
	// DSN — строка подключения без пароля (NFR-22). Пуста, когда источник ею
	// не пользуется: адрес, оставшийся в файле от прошлой конфигурации, иначе
	// читался бы как действующий.
	DSN string
	// Retention — срок хранения потока шины redis (bus.retention, ADR-0080);
	// ноль — у источника его нет: другие порты и шина local.
	Retention Duration
}

// ResolvedSources — итоговый набор источников после всех слоёв приоритета
// (site/content/docs/configuration/README.md, «Приоритет источников конфигурации»): умолчаний схемы,
// пресета режима, основного файла, фрагментов include и переменных окружения.
// Порядок фиксирован — вывод config сравнивают глазами между узлами.
func (c Config) ResolvedSources() []ResolvedSource {
	bus := driverSource("bus", c.Bus.Driver)
	if c.Bus.Name == DriverRedis {
		bus.Retention = c.Bus.Retention
	}
	return []ResolvedSource{
		driverSource("store", c.Store),
		bus,
		driverSource("presence", c.Presence),
		{Label: "арендаторы", Name: c.Tenants.Source, DSN: tenantsDSN(c.Tenants)},
	}
}

func driverSource(port string, d Driver) ResolvedSource {
	s := ResolvedSource{Label: port, Name: d.Name}
	if driversRequiringDSN[port][d.Name] {
		s.DSN = RedactDSN(d.DSN)
	}
	return s
}

// tenantsDSN отдаёт адрес базы арендаторов, только когда база открывается:
// при source = "config" список приходит из [[tenant]] целиком.
func tenantsDSN(t Tenants) string {
	if t.Source == TenantSourceConfig {
		return ""
	}
	return RedactDSN(t.DSN)
}

// ResolvedTenant — арендатор конфигурации в том виде, в каком его печатает
// подкоманда config: id, файл, объявивший его, файл ключа и способ защиты
// публикации с файлом секрета. Ни ключа, ни секрета публикации в типе нет:
// напечатать их через ResolvedTenant нельзя (NFR-22), а пути — не секрет.
type ResolvedTenant struct {
	ID string
	// Origin — файл, объявивший арендатора (Tenant.Origin): по нему находят,
	// какой из файлов править.
	Origin string
	// KeyFile — путь key_file, из которого пришёл ключ (FR-58); пуст, если
	// ключ задан key или переменной BSPUSH_TENANT_<ID>_KEY.
	KeyFile string
	// PublishAuth — итоговый способ защиты публикации обычного режима:
	// network или basic, у единственного арендатора без поля — network
	// (ADR-0075). В облачном режиме пуст: публикацию проверяет подпись
	// (ADR-0076).
	PublishAuth string
	// PublishSecretFile — путь publish_secret_file, из которого пришёл секрет
	// публикации; пуст, если секрет задан значением или его нет.
	PublishSecretFile string
	Enabled           bool
}

// ResolvedTenants — арендаторы, которых процесс возьмёт из конфигурации, в
// порядке объявления: основного файла, затем файлов tenants.include;
// выключенные — тоже, с Enabled = false. При tenants.source = "sql" список
// пуст: [[tenant]] основного файла тогда не действуют (о них предупреждает
// валидатор), а файлы арендаторов не читаются. Арендаторов таблицы БД здесь
// нет никогда: config базу не открывает, их показывает inspect -tenants.
func (c Config) ResolvedTenants() []ResolvedTenant {
	if c.Tenants.Source == TenantSourceSQL {
		return nil
	}
	list := make([]ResolvedTenant, 0, len(c.TenantList))
	for _, t := range c.TenantList {
		list = append(list, ResolvedTenant{
			ID: t.ID, Origin: t.Origin(), KeyFile: t.KeyFile, Enabled: t.Enabled,
			PublishAuth: c.publishAuthOf(t), PublishSecretFile: t.PublishSecretFile,
		})
	}
	return list
}

// publishAuthOf — итоговый способ защиты публикации арендатора t: в облачном
// режиме способа нет, необъявленный у единственного арендатора — network.
// Конфигурация прошла валидатор, и необъявленный при соседях сюда не доходит.
func (c Config) publishAuthOf(t Tenant) string {
	switch {
	case c.Server.CloudMode:
		return ""
	case t.PublishAuth == "":
		return PublishAuthNetwork
	}
	return t.PublishAuth
}

package config

// ResolvedSource — один источник состояния процесса в том виде, в каком его
// печатает подкоманда config: порт (или источник арендаторов), выбранный
// драйвер и адрес, к которому процесс подключится.
//
// Тип живёт здесь, а не в cmd, потому что знание «пользуется ли этот драйвер
// строкой подключения» уже здесь — в таблице driversRequiringDSN, — и второе
// его место разъехалось бы с первым при добавлении драйвера.
type ResolvedSource struct {
	// Label — подпись строки вывода: три порта плюс источник арендаторов.
	Label string
	// Name — имя драйвера или значение tenants.source.
	Name string
	// DSN — строка подключения без пароля (NFR-22). Пуста, когда источник ею
	// не пользуется: адрес, оставшийся в файле от прошлой конфигурации, иначе
	// читался бы как действующий.
	DSN string
}

// ResolvedSources — итоговый набор источников после всех слоёв приоритета
// (docs/configuration.md §6): умолчаний схемы, пресета режима, основного
// файла, фрагментов include и переменных окружения. Порядок фиксирован —
// вывод config сравнивают глазами между узлами.
func (c Config) ResolvedSources() []ResolvedSource {
	return []ResolvedSource{
		driverSource("store", c.Store),
		driverSource("bus", c.Bus),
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

// tenantsDSN отдаёт адрес базы арендаторов, только когда она действительно
// открывается: при source = "config" список приходит из [[tenant]] целиком.
func tenantsDSN(t Tenants) string {
	if t.Source == TenantSourceConfig {
		return ""
	}
	return RedactDSN(t.DSN)
}

// ResolvedTenant — арендатор конфигурации в том виде, в каком его печатает
// подкоманда config: id, файл, объявивший его, и файл ключа. Самого ключа в
// типе нет: напечатать его через ResolvedTenant нельзя (NFR-22), а путь
// key_file — не секрет.
type ResolvedTenant struct {
	ID string
	// Origin — файл, объявивший арендатора (Tenant.Origin): по нему находят,
	// какой из файлов править.
	Origin string
	// KeyFile — путь key_file, из которого пришёл ключ (FR-58); пуст, если
	// ключ задан key или переменной BSPUSH_TENANT_<ID>_KEY.
	KeyFile string
	Enabled bool
}

// ResolvedTenants — арендаторы, которых процесс возьмёт из конфигурации, в
// порядке объявления: основного файла, затем файлов tenants.include;
// выключенные — тоже, с Enabled = false. При tenants.source = "sql" список
// пуст: [[tenant]] основного файла тогда не действуют — о них предупреждает
// валидатор, — а файлы арендаторов не читаются. Арендаторов таблицы БД здесь
// нет никогда: config базу не открывает, их показывает inspect -tenants.
func (c Config) ResolvedTenants() []ResolvedTenant {
	if c.Tenants.Source == TenantSourceSQL {
		return nil
	}
	list := make([]ResolvedTenant, 0, len(c.TenantList))
	for _, t := range c.TenantList {
		list = append(list, ResolvedTenant{ID: t.ID, Origin: t.Origin(), KeyFile: t.KeyFile, Enabled: t.Enabled})
	}
	return list
}

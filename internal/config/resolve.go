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

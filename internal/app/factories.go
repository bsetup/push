package app

import "bsetup-push/internal/config"

// driverFactory — конструктор драйвера порта. Подпись уточнится в шаге 4
// вместе с интерфейсами Store/Bus/Presence в internal/push; до тех пор тип
// фиксирует только форму таблицы: имя драйвера из config → конструктор.
type driverFactory func(config.Driver) (any, error)

// Таблицы фабрик драйверов трёх портов (ADR-0003). Заведены пустыми: первые
// записи — memory и sqlite — появятся в шаге 4, полный набор — к шагу 11.
// Ключи обязаны быть подмножеством списков допустимых значений в config
// (NFR-09) — единственный источник правды по именам там, а не здесь.
var (
	storeFactories    = map[string]driverFactory{}
	busFactories      = map[string]driverFactory{}
	presenceFactories = map[string]driverFactory{}
)

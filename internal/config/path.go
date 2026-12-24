package config

import (
	"errors"
	"strings"
)

// nginx сопоставляет нормализованный путь, а роутер — сырой request-target.
// Неканонический путь мог бы направить запрос на доверенный маршрут (ADR-0033).
func CheckPath(path string) error {
	switch {
	case !strings.HasPrefix(path, "/"):
		return errors.New("путь не начинается со слэша")
	case strings.Contains(path, "%"):
		return errors.New("путь содержит процентное кодирование")
	case strings.Contains(path, `\`):
		return errors.New("путь содержит обратную косую черту")
	case strings.Contains(path, "//"):
		return errors.New("путь содержит пустой сегмент «//»")
	}
	for _, segment := range strings.Split(path, "/") {
		if segment == "." || segment == ".." {
			return errors.New("путь содержит сегмент «.» или «..»")
		}
	}
	return nil
}

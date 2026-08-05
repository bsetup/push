package app

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"bsetup-push/internal/config"
)

// NFR-09: имя драйвера, известное таблице фабрик, обязано входить в список
// допустимых значений конфига — иначе фабрика недостижима из конфигурации.
// Совпадение множеств целиком проверяется с шага 11, когда список драйверов
// становится полным; до тех пор таблицы — подмножество списков.
func TestFactoryKeysAreValidDriverNames(t *testing.T) {
	ports := []struct {
		port      string
		factories map[string]driverFactory
		allowed   []string
	}{
		{"store", storeFactories, config.StoreDrivers},
		{"bus", busFactories, config.BusDrivers},
		{"presence", presenceFactories, config.PresenceDrivers},
	}

	for _, p := range ports {
		for name := range p.factories {
			assert.Containsf(t, p.allowed, name,
				"%s.driver = %q есть в таблице фабрик, но не входит в допустимые значения конфига (NFR-09)", p.port, name)
		}
	}
}

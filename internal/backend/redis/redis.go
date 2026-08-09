// Package redis — драйверы портов Bus и Presence поверх Redis (шаг 10);
// драйвер Store добавляется шагом 11. Пакет называется так же, как библиотека
// github.com/redis/go-redis/v9, поэтому она импортируется под именем goredis:
// имя каталога задано раскладкой backend-драйверов (docs/development.md §3), а
// не удобством импорта.
package redis

import (
	"fmt"

	goredis "github.com/redis/go-redis/v9"
)

// defaultKeyPrefix — общее пространство имён ключей и каналов pub/sub. Номер
// базы из DSN изолирует ключи, но не публикации: SUBSCRIBE и PUBLISH в Redis
// не привязаны к базе вовсе, и две установки на одном инстансе разъезжаются
// только префиксом.
const defaultKeyPrefix = "bspush"

// newClient открывает клиента по строке подключения. Соединение не
// проверяется: недоступный Redis — это деградация, а не неработоспособная
// конфигурация (docs/architecture.md §9), и валить из-за него старт процесса
// нельзя. Неразбираемый адрес — наоборот, отказ прямо здесь.
func newClient(dsn string) (*goredis.Client, error) {
	opt, err := goredis.ParseURL(dsn)
	if err != nil {
		// В текст ошибки не попадает сам DSN: в нём пароль (NFR-22).
		return nil, fmt.Errorf("адрес redis не разобран: %w", err)
	}
	return goredis.NewClient(opt), nil
}

// prefixOr подставляет умолчание пространства имён.
func prefixOr(prefix string) string {
	if prefix == "" {
		return defaultKeyPrefix
	}
	return prefix
}

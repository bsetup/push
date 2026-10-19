// Package redis — драйверы портов Bus и Presence поверх Redis (шаг 10);
// драйвер Store добавляется шагом 11. Пакет называется так же, как библиотека
// github.com/redis/go-redis/v9, поэтому она импортируется под именем goredis:
// имя каталога задано раскладкой backend-драйверов (docs/development.md §3), а
// не удобством импорта.
package redis

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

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
	// «@» вне учётных данных — пароль, начатый «/», «?» или «#» (или цифрами
	// перед ними): url.Parse принимает такую строку, но хвост пароля вместе с
	// «@» и адресом становится путём, и go-redis цитирует его в отказе
	// (`invalid URL path: /<хвост>@…`, `invalid database number: "<хвост>@…"`).
	if u, perr := url.Parse(dsn); perr == nil && strings.Contains(u.Path+u.RawQuery+u.Fragment, "@") {
		return nil, errUnparsedDSN
	}
	opt, err := goredis.ParseURL(dsn)
	if err != nil {
		// Отказ url.Parse цитирует строку целиком, а его Err — её фрагмент
		// (`invalid URL escape "%zz"` — два символа пароля): ни то ни другое в
		// текст не попадает (NFR-22; аудит П3-10). Остальные отказы go-redis
		// называют схему, путь, номер базы или имя параметра; пароль в них
		// попадал только через «@» вне учётных данных, отсечённый выше.
		var unparsed *url.Error
		if errors.As(err, &unparsed) {
			return nil, errUnparsedDSN
		}
		return nil, fmt.Errorf("адрес redis не разобран: %w", err)
	}
	return goredis.NewClient(opt), nil
}

// errUnparsedDSN — отказ разбора адреса redis. Текст постоянный: граница
// пароля в неразобранной строке неизвестна, и любая цитата из неё могла бы
// оказаться паролем (NFR-22).
var errUnparsedDSN = errors.New("адрес redis не разобран как URL; символы «/ ? # @ %» в пароле " +
	"записываются как %2F %3F %23 %40 %25")

// prefixOr подставляет умолчание пространства имён.
func prefixOr(prefix string) string {
	if prefix == "" {
		return defaultKeyPrefix
	}
	return prefix
}

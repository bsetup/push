package config

import "time"

// Секции трёх портов — [store], [bus] и [presence] (ADR-0003).

// Driver — секция одного порта: драйвер, адрес и границы работы с сервисом
// за ним. OpTimeout ограничивает одну операцию порта, MaxOpenConns — число
// соединений процесса с сервисом: без них одна зависшая операция держала бы
// горутину издателя без срока, а пул рос бы до «Too many connections» у
// соседей по СУБД. Драйверы без сервиса (memory, local) их не читают. Ноль и
// отрицательное значение отвергает валидатор (checkDrivers); драйвер,
// собранный не из конфигурации, заменяет их своим умолчанием, а не понимает
// как «без предела».
type Driver struct {
	Name         string   `toml:"driver"`
	DSN          string   `toml:"dsn"`
	OpTimeout    Duration `toml:"op_timeout"`
	MaxOpenConns int      `toml:"max_open_conns"`
}

// Bus — секция [bus]: ключи порта и срок хранения потока шины. Driver
// встроен без тега: TOML разбирает его ключи как ключи самой [bus], как у
// [store] и [presence].
type Bus struct {
	Driver
	// Retention — срок хранения записей потока шины redis (ADR-0080): разрыв,
	// который вместе с обнаружением и последней паузой переподключения короче
	// него, процесс дочитывает, не снимая соединений. Шина local его не
	// читает; короче MinBusRetention отвергает валидатор (checkDrivers).
	Retention Duration `toml:"retention"`
}

// defaultDriver — умолчания секции порта. Имя драйвера здесь не задаётся: его
// подставляет пресет режима, и только если ключ не задан явно. Те же значения
// драйверы держат своими умолчаниями defaultOpTimeout и defaultMaxOpenConns
// (sqldb/connect.go).
func defaultDriver() Driver {
	return Driver{
		OpTimeout:    Duration(5 * time.Second),
		MaxOpenConns: 32,
	}
}

// defaultBus — умолчания секции [bus]. Срок хранения — пять минут: с запасом
// на разрыв, дошедший до потолка паузы переподключения (больше минуты пауз),
// и на переключение мастера Redis (ADR-0080). То же умолчание драйвер держит
// своим defaultRetention.
func defaultBus() Bus {
	return Bus{Driver: defaultDriver(), Retention: Duration(5 * time.Minute)}
}

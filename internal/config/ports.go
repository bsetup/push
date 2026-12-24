package config

import "time"

type Driver struct {
	Name         string   `toml:"driver"`
	DSN          string   `toml:"dsn"`
	OpTimeout    Duration `toml:"op_timeout"`
	MaxOpenConns int      `toml:"max_open_conns"`
}

type Bus struct {
	Driver
	// Разрыв дочитывается, если с обнаружением и паузой он короче Retention (ADR-0080).
	Retention Duration `toml:"retention"`
}

func defaultDriver() Driver {
	return Driver{
		OpTimeout:    Duration(5 * time.Second),
		MaxOpenConns: 32,
	}
}

// Запас учитывает паузы переподключения и смену мастера Redis (ADR-0080).
func defaultBus() Bus {
	return Bus{Driver: defaultDriver(), Retention: Duration(5 * time.Minute)}
}

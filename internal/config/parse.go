package config

import (
	"fmt"
	"os"

	"github.com/BurntSushi/toml"
)

// Parse — тестируемое ядро разбора: принимает содержимое TOML-файла и функцию
// доступа к окружению, ничего не читая из процесса. Возвращает конфигурацию,
// список предупреждений валидатора и ошибку, если конфигурация неработоспособна.
//
// Порядок наложения слоёв (docs/configuration.md §6): умолчания схемы →
// умолчания пресета режима → значения файла → переменные окружения.
func Parse(src []byte, getenv func(string) (string, bool)) (Config, []string, error) {
	cfg, md, err := decode(src)
	if err != nil {
		return Config{}, nil, err
	}

	if envErr := applyEnv(&cfg, getenv); envErr != nil {
		return Config{}, nil, envErr
	}
	applyModePreset(&cfg, md, getenv)

	if len(cfg.Listeners) == 0 {
		cfg.Listeners = []Listener{defaultListener()}
	}

	warnings, err := cfg.validate()
	if err != nil {
		return Config{}, warnings, err
	}
	return cfg, warnings, nil
}

// Load читает файл по пути и разбирает его с окружением процесса.
func Load(path string) (Config, []string, error) {
	// Путь приходит из флага -config, то есть от оператора, запускающего
	// демон: прочитать названный им файл — это и есть назначение функции,
	// ограничивать выбор каталога здесь нечем и незачем.
	src, err := os.ReadFile(path) //nolint:gosec // G304: путь задаёт оператор через -config
	if err != nil {
		return Config{}, nil, fmt.Errorf("чтение конфигурации: %w", err)
	}
	return Parse(src, os.LookupEnv)
}

// applyModePreset подставляет драйверы по режиму — но только тем трём ключам,
// которые не заданы ни в файле, ни в окружении. Точечно заданный драйвер
// всегда сильнее пресета (docs/configuration.md §7).
func applyModePreset(cfg *Config, md toml.MetaData, getenv func(string) (string, bool)) {
	preset, ok := modePresets[cfg.Server.Mode]
	if !ok {
		return // неизвестный режим отклонит валидатор, подставлять нечего
	}
	set := func(dst *string, section, value string) {
		if *dst != "" {
			return
		}
		if md.IsDefined(section, "driver") {
			return
		}
		if _, fromEnv := getenv(envName(section, "driver")); fromEnv {
			return
		}
		*dst = value
	}
	set(&cfg.Store.Name, "store", preset.Store)
	set(&cfg.Bus.Name, "bus", preset.Bus)
	set(&cfg.Presence.Name, "presence", preset.Presence)
}

// decode разбирает TOML в два прохода. Первый узнаёт общие [limits] и число
// арендаторов, второй — раскладывает файл поверх конфигурации, где лимиты
// каждого арендатора уже заполнены общими, а enabled выставлен в true.
//
// Два прохода нужны потому, что для массива таблиц метаданные не различают
// элементы по индексу (ключ приходит как "tenant.limits.max_payload" без
// номера), и по ним нельзя понять, задал ли конкретный арендатор конкретный
// лимит. Зато декодер переиспользует уже существующие элементы среза, поэтому
// предзаполнение работает как наследование: не встреченное в файле поле
// сохраняет предзаполненное значение.
func decode(src []byte) (Config, toml.MetaData, error) {
	first := defaults()
	if _, err := toml.Decode(string(src), &first); err != nil {
		return Config{}, toml.MetaData{}, fmt.Errorf("разбор TOML: %w", err)
	}

	cfg := defaults()
	cfg.Limits = first.Limits
	cfg.TenantList = make([]Tenant, len(first.TenantList))
	for i := range cfg.TenantList {
		cfg.TenantList[i] = Tenant{Enabled: true, Limits: first.Limits}
	}
	cfg.Limits = defaults().Limits

	md, err := toml.Decode(string(src), &cfg)
	if err != nil {
		return Config{}, toml.MetaData{}, fmt.Errorf("разбор TOML: %w", err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		return Config{}, toml.MetaData{}, fmt.Errorf("неизвестные ключи в конфигурации: %s", joinKeys(undecoded))
	}
	return cfg, md, nil
}

func joinKeys(keys []toml.Key) string {
	out := ""
	for i, k := range keys {
		if i > 0 {
			out += ", "
		}
		out += k.String()
	}
	return out
}

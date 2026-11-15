package config

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/BurntSushi/toml"
)

// Parse — тестируемое ядро разбора: принимает содержимое TOML-файла и функцию
// доступа к окружению. Возвращает конфигурацию, список предупреждений
// валидатора и ошибку, если конфигурация неработоспособна. Из файловой
// системы читаются только файлы TLS, названные конфигурацией: нечитаемый
// сертификат — неработоспособная конфигурация, и узнать об этом обязан уже
// config (FR-49), а не первый старт serve.
//
// Порядок наложения слоёв (docs/configuration.md §6): умолчания схемы →
// умолчания пресета режима → значения файла → переменные окружения. Лимиты
// арендатора собираются последними — из итоговых общих [limits] после
// окружения и собственных ключей арендатора из файла и окружения (FR-44).
func Parse(src []byte, getenv func(string) (string, bool)) (Config, []string, error) {
	cfg, warnings, err := assemble(src, getenv)
	if err != nil {
		return Config{}, warnings, err
	}
	return cfg, warnings, nil
}

// assemble — Parse без обнуления результата: при отказе валидатора или
// значения переменной окружения возвращает и то, что успело собраться.
// Собранное нужно Load, чтобы предупредить о неизвестных переменных и вместе с
// отказом. Не собирается ничего только при отказе разбора файла — такой отказ
// помечен типом unassembled.
func assemble(src []byte, getenv func(string) (string, bool)) (cfg Config, warnings []string, err error) {
	cfg, own, err := decode(src)
	if err != nil {
		return Config{}, nil, &unassembled{err}
	}

	// Слушатели по умолчанию подставляются до окружения: иначе
	// BSPUSH_LISTENER_0_ADDRESS не действовал бы на конфигурацию без
	// [[listener]] в файле — переопределять было бы ещё нечего.
	if len(cfg.Listeners) == 0 {
		cfg.Listeners = defaultListeners()
	}

	// Арендаторы к этому моменту — те, что объявил файл, с id из файла:
	// окружение адресует их по id и ни id не меняет, ни арендаторов не
	// добавляет (ADR-0066), поэтому привязки ниже и проверка совпадений имён
	// в валидаторе видят один и тот же набор.
	if envErr := applyEnv(&cfg, getenv); envErr != nil {
		return cfg, nil, envErr
	}
	applyModePreset(&cfg, own.md, getenv)

	problems, envErr := inheritTenantLimits(&cfg, own.limits, getenv)
	if envErr != nil {
		return cfg, nil, envErr
	}

	warnings, err = cfg.validate(problems)
	return cfg, warnings, err
}

// unassembled — отказ, при котором конфигурация не собрана вовсе: файл не
// разобран как TOML или в нём неизвестные ключи.
type unassembled struct{ err error }

func (u *unassembled) Error() string { return u.err.Error() }
func (u *unassembled) Unwrap() error { return u.err }

// Load читает файл по пути и разбирает его с окружением процесса. Кроме
// предупреждений валидатора возвращает и предупреждения о переменных BSPUSH_,
// которые не соответствуют ни одному ключу: опечатка в имени переменной иначе
// молча не действовала бы. Они приходят и вместе с отказом: ключ
// арендатора под опечаткой даёт отказ «ключ подписи пуст», и причина видна
// только из них.
// Файл, не разобранный как TOML, своих слушателей и арендаторов не знает —
// сверять переменные тогда не с чем.
func Load(path string) (Config, []string, error) {
	// Путь приходит из флага -config, то есть от оператора, запускающего
	// демон: прочитать названный им файл — это и есть назначение функции,
	// ограничивать выбор каталога здесь нечем и незачем.
	src, err := os.ReadFile(path) //nolint:gosec // G304: путь задаёт оператор через -config
	if err != nil {
		return Config{}, nil, fmt.Errorf("чтение конфигурации: %w", err)
	}
	cfg, warnings, err := assemble(src, os.LookupEnv)
	var broken *unassembled
	if !errors.As(err, &broken) {
		warnings = append(warnings, unknownEnv(cfg, os.Environ())...)
	}
	if err != nil {
		return Config{}, warnings, err
	}
	return cfg, warnings, nil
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

// fileFacts — то, что разбор файла знает помимо значений: метаданные TOML и
// ключи лимитов, названные каждым арендатором.
type fileFacts struct {
	md toml.MetaData
	// limits[i] — ключи limits i-го [[tenant]] файла: номер — порядок
	// разбора, наружу он не выходит.
	limits []map[string]bool
}

// decode разбирает TOML поверх умолчаний схемы. Ключи лимитов, названные
// арендатором, узнаются вторым разбором в карты: метаданные TOML для массива
// таблиц элементы по индексу не различают (ключ приходит как
// "tenant.limits.max_payload" без номера), а наследование обязано знать, что
// именно задал каждый арендатор, — иначе явное значение не отличить от
// унаследованного (FR-44).
func decode(src []byte) (Config, fileFacts, error) {
	cfg := defaults()
	var first struct {
		Tenant []struct{} `toml:"tenant"`
	}
	if _, err := toml.Decode(string(src), &first); err != nil {
		return Config{}, fileFacts{}, fmt.Errorf("разбор TOML: %w", err)
	}
	cfg.TenantList = make([]Tenant, len(first.Tenant))
	for i := range cfg.TenantList {
		cfg.TenantList[i] = Tenant{Enabled: true}
	}

	md, err := toml.Decode(string(src), &cfg)
	if err != nil {
		return Config{}, fileFacts{}, fmt.Errorf("разбор TOML: %w", err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		return Config{}, fileFacts{}, fmt.Errorf("неизвестные ключи в конфигурации: %s", joinKeys(undecoded))
	}

	var named struct {
		Tenant []struct {
			Limits map[string]any `toml:"limits"`
		} `toml:"tenant"`
	}
	if _, err := toml.Decode(string(src), &named); err != nil {
		return Config{}, fileFacts{}, fmt.Errorf("разбор TOML: %w", err)
	}
	facts := fileFacts{md: md, limits: make([]map[string]bool, len(cfg.TenantList))}
	for i := range facts.limits {
		facts.limits[i] = map[string]bool{}
		if i < len(named.Tenant) {
			for key := range named.Tenant[i].Limits {
				facts.limits[i][key] = true
			}
		}
	}
	return cfg, facts, nil
}

func joinKeys(keys []toml.Key) string {
	names := make([]string, len(keys))
	for i, k := range keys {
		names[i] = k.String()
	}
	return strings.Join(names, ", ")
}

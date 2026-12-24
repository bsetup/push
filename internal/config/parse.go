package config

import (
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"github.com/BurntSushi/toml"
)

// Parse не читает include и файлы секретов; их обрабатывает LoadFS.
func Parse(src []byte, getenv func(string) (string, bool)) (Config, []string, error) {
	cfg, warnings, err := assemble(src, getenv, nil, nil, checkPairs)
	if err != nil {
		return Config{}, warnings, err
	}
	return cfg, warnings, nil
}

// assemble сохраняет частичный результат для предупреждений об окружении.
func assemble(
	src []byte,
	getenv func(string) (string, bool),
	origins []origin,
	fsys fs.FS,
	pairs pairCheck,
) (cfg Config, warnings []string, err error) {
	cfg, own, err := decode(src)
	if err != nil {
		return Config{}, nil, &unassembled{tenantTableHint(src, err)}
	}
	if own.md.IsDefined("include") {
		return Config{}, nil, &unassembled{errIncludeWithoutFiles}
	}
	if own.md.IsDefined("tenants", "include") {
		return Config{}, nil, &unassembled{errTenantsIncludeWithoutFiles}
	}
	for i := range min(len(cfg.TenantList), len(origins)) {
		cfg.TenantList[i].origin = origins[i]
	}

	// Без слушателя до applyEnv переменная BSPUSH_LISTENER_0_ADDRESS не действует.
	if len(cfg.Listeners) == 0 {
		cfg.Listeners = defaultListeners()
	}

	if envErr := applyEnv(&cfg, getenv); envErr != nil {
		return cfg, nil, envErr
	}
	applyModePreset(&cfg, own.md, getenv)
	applyCloudPaths(&cfg, own.md, getenv)

	// Пути файлов секретов и TLS могут задаваться окружением.
	problems := readSecretFiles(&cfg, fsys)
	if pairs == checkPairs {
		problems = append(problems, pairProblems(cfg.Listeners)...)
	}
	inherited, envErr := inheritTenantLimits(&cfg, own.limits, getenv)
	if envErr != nil {
		return cfg, nil, envErr
	}

	warnings, err = cfg.validate(append(problems, inherited...))
	return cfg, warnings, err
}

var errIncludeWithoutFiles = errors.New(
	"include: фрагменты читает только загрузка файла конфигурации, а разбор содержимого их не видит")

// unassembled означает, что исходный файл не удалось собрать.
type unassembled struct{ err error }

func (u *unassembled) Error() string { return u.err.Error() }
func (u *unassembled) Unwrap() error { return u.err }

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

func applyCloudPaths(cfg *Config, md toml.MetaData, getenv func(string) (string, bool)) {
	if !cfg.Server.CloudMode {
		return
	}
	set := func(dst *string, key, value string) {
		if md.IsDefined("paths", key) {
			return
		}
		if _, fromEnv := getenv(envName("paths", key)); fromEnv {
			return
		}
		*dst = value
	}
	set(&cfg.Paths.Sub, "sub", cloudPaths.Sub)
	set(&cfg.Paths.SubWS, "subws", cloudPaths.SubWS)
	set(&cfg.Paths.Pub, "pub", cloudPaths.Pub)
	set(&cfg.Paths.Rest, "rest", cloudPaths.Rest)
}

type fileFacts struct {
	md toml.MetaData
	// limits[i] содержит ключи i-го арендатора файла.
	limits []map[string]bool
}

// Метаданные TOML не различают индексы массива таблиц, поэтому нужен второй разбор.
func decode(src []byte) (Config, fileFacts, error) {
	cfg := defaults()
	var first struct {
		Tenant []struct{} `toml:"tenant"`
	}
	if _, err := toml.Decode(string(src), &first); err != nil {
		return Config{}, fileFacts{}, parseError(src, err)
	}
	cfg.TenantList = make([]Tenant, len(first.Tenant))
	for i := range cfg.TenantList {
		// Пустой publish_auth означает «не объявлен», а не network (ADR-0075).
		cfg.TenantList[i] = Tenant{Enabled: true}
	}

	md, err := toml.Decode(string(src), &cfg)
	if err != nil {
		return Config{}, fileFacts{}, parseError(src, err)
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
		return Config{}, fileFacts{}, parseError(src, err)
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

package config

import (
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"github.com/BurntSushi/toml"
)

// Parse — тестируемое ядро разбора: принимает содержимое TOML-файла и функцию
// доступа к окружению. Возвращает конфигурацию, список предупреждений
// валидатора и ошибку, если конфигурация неработоспособна. Из файловой
// системы читаются только файлы TLS, названные конфигурацией: нечитаемый
// сертификат — неработоспособная конфигурация, и узнать об этом обязан уже
// config (FR-49), а не первый старт serve. Фрагментов include, файлов
// арендаторов tenants.include и файлов ключей key_file Parse не читает и
// такую конфигурацию отвергает: их читает LoadFS.
//
// Порядок наложения слоёв (site/content/docs/configuration/README.md, «Приоритет
// источников конфигурации»): умолчания схемы →
// умолчания пресета режима (драйверы server.mode, пути server.cloud_mode) →
// значения файла → переменные окружения; у LoadFS за окружением идёт ещё
// слой файлов секретов key_file и publish_secret_file, который Parse
// отвергает.
// Лимиты арендатора собираются последними — из итоговых общих [limits] после
// окружения и собственных ключей арендатора из файла и окружения (FR-44).
func Parse(src []byte, getenv func(string) (string, bool)) (Config, []string, error) {
	cfg, warnings, err := assemble(src, getenv, nil, nil, checkPairs)
	if err != nil {
		return Config{}, warnings, err
	}
	return cfg, warnings, nil
}

// assemble — Parse без обнуления результата: при отказе валидатора или
// значения переменной окружения возвращает и то, что успело собраться.
// Собранное нужно LoadFS, чтобы предупредить о неизвестных переменных и вместе
// с отказом. Не собирается ничего только при отказе разбора файла — такой отказ
// помечен типом unassembled. origins[i] — файл i-го [[tenant]] в src:
// сообщения об арендаторе называют его, поэтому он ставится до окружения и
// валидации, которые их пишут. fsys — файловая система, из которой читаются
// ключи key_file; nil — у Parse файлов нет. pairs — загружать ли пары TLS
// слушателей.
func assemble(
	src []byte,
	getenv func(string) (string, bool),
	origins []origin,
	fsys fs.FS,
	pairs pairCheck,
) (cfg Config, warnings []string, err error) {
	cfg, own, err := decode(src)
	if err != nil {
		// src — содержимое одного файла (Parse) или слитое из файлов, где
		// арендаторов объявляют основной файл и файлы арендаторов.
		return Config{}, nil, &unassembled{tenantTableHint(src, err)}
	}
	// До assemble include и tenants.include доходят только из Parse: LoadFS
	// вынимает их из слитого содержимого, прочитав файлы.
	if own.md.IsDefined("include") {
		return Config{}, nil, &unassembled{errIncludeWithoutFiles}
	}
	if own.md.IsDefined("tenants", "include") {
		return Config{}, nil, &unassembled{errTenantsIncludeWithoutFiles}
	}
	for i := range min(len(cfg.TenantList), len(origins)) {
		cfg.TenantList[i].origin = origins[i]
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
	applyCloudPaths(&cfg, own.md, getenv)

	// Файлы секретов и пары TLS читаются после окружения: путь задают и
	// переменные BSPUSH_TENANT_<ID>_KEY_FILE, …_PUBLISH_SECRET_FILE (FR-58,
	// ADR-0075) и BSPUSH_LISTENER_<n>_TLS_*.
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

// errIncludeWithoutFiles — include в содержимом, разобранном без файловой
// системы: фрагменты читать неоткуда, а молча пропущенный include оставил бы
// конфигурацию без них.
var errIncludeWithoutFiles = errors.New(
	"include: фрагменты читает только загрузка файла конфигурации, а разбор содержимого их не видит")

// unassembled — отказ, при котором конфигурация не собрана: файл не
// разобран как TOML, в нём неизвестные ключи или include либо
// tenants.include, которых не прочитать.
type unassembled struct{ err error }

func (u *unassembled) Error() string { return u.err.Error() }
func (u *unassembled) Unwrap() error { return u.err }

// applyModePreset подставляет драйверы по режиму только тем трём ключам,
// которые не заданы ни в файле, ни в окружении. Точечно заданный драйвер
// всегда сильнее пресета (site/content/docs/configuration/README.md, «Приоритет источников конфигурации»).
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

// applyCloudPaths подставляет пути облачного режима (cloudPaths) по образцу
// пресета режима: только ключам [paths], не заданным ни в файле, ни в
// окружении. Явный путь сильнее режима: его задают за nginx, переписывающим
// пути.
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
// задал каждый арендатор: иначе явное значение не отличить от
// унаследованного (FR-44). Отказы разбора проходят parseError: текст
// разборщика о секретном ключе значения не показывает (NFR-22).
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
		// publish_auth умолчания здесь нет: пустое значение — «не объявлен»,
		// и правило объявления при двух и более арендаторах обязано его
		// отличать от network (ADR-0075).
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

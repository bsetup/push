package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// Load читает конфигурацию из файла — основной файл, фрагменты его include и
// файлы арендаторов tenants.include (ADR-0068) — и собирает её с окружением
// процесса. Путь приводится к абсолютному: отказы и предупреждения называют
// файлы путями, которые оператор найдёт сам, а относительный шаблон
// отсчитывается от каталога основного файла, а не от рабочего каталога.
func Load(file string) (Config, []string, error) {
	return LoadEnv(file, os.LookupEnv, os.Environ())
}

// LoadEnv — Load с окружением getenv и его перечнем environ вместо окружения
// процесса: окружение работающего процесса снаружи не меняется, и свежее
// приходит снимком от подкоманды reload (FR-57, ADR-0070).
func LoadEnv(file string, getenv func(string) (string, bool), environ []string) (Config, []string, error) {
	return loadDisk(file, getenv, environ, checkPairs)
}

// ReloadEnv — LoadEnv, которым serve перечитывает конфигурацию по SIGHUP:
// правила те же, кроме загрузки пар TLS слушателей. Пару перечитывает сам
// слушатель по пути, с которым процесс запущен, и со своим итогом (FR-63,
// ADR-0077): битая пара — не отказ арендаторам, а путь пары меняет только
// перезапуск. Половина пары — по-прежнему отказ: это правка файла
// конфигурации, а не содержимое пары. Подкоманды config и reload и старт
// serve пару загружают (Load): битую пару reload отвергает до сигнала.
func ReloadEnv(file string, getenv func(string) (string, bool), environ []string) (Config, []string, error) {
	return loadDisk(file, getenv, environ, leavePairs)
}

// loadDisk — загрузка файла file с диска с проверкой пар TLS pairs.
func loadDisk(
	file string,
	getenv func(string) (string, bool),
	environ []string,
	pairs pairCheck,
) (Config, []string, error) {
	abs, err := filepath.Abs(file)
	if err != nil {
		return Config{}, nil, fmt.Errorf("чтение конфигурации: %w", err)
	}
	// Путь приходит из флага -config, то есть от оператора, запускающего
	// демон, а фрагменты называет его же файл: прочитать их — это и есть
	// назначение функции, ограничивать выбор каталога здесь нечем и незачем.
	disk := loader{fsys: os.DirFS("/"), prefix: "/", pairs: pairs}
	return disk.load(strings.TrimPrefix(filepath.ToSlash(abs), "/"), getenv, environ)
}

// LoadFS — Load над файловой системой fsys: name и шаблоны include и
// tenants.include — пути fsys, шаблон с «/» в начале отсчитывается от её
// корня; от него же — абсолютный путь key_file арендатора (FR-58).
// getenv — доступ к окружению, environ — его перечень: по нему
// приходят предупреждения о переменных BSPUSH_, которые не соответствуют ни
// одному ключу, — опечатка в имени переменной иначе молча не действовала бы.
// Они приходят и вместе с отказом: ключ арендатора под опечаткой даёт отказ
// «ключ подписи пуст», и причина видна только из них. Файл, не разобранный
// как TOML, своих слушателей и арендаторов не знает — сверять переменные
// тогда не с чем.
func LoadFS(fsys fs.FS, name string, getenv func(string) (string, bool), environ []string) (Config, []string, error) {
	return loader{fsys: fsys}.load(name, getenv, environ)
}

// Files — файлы, из которых собрана конфигурация, в порядке чтения:
// основной, затем фрагменты include, затем файлы арендаторов tenants.include.
// Пути — те же, что в сообщениях загрузки, у Load — абсолютные. Какой файл
// объявил арендатора, говорит Tenant.Origin. У конфигурации из Parse список
// пуст.
func (c Config) Files() []string { return slices.Clone(c.files) }

// loader читает файлы одной конфигурации из fsys. prefix приписывается к пути
// fsys в сообщениях: у Load это «/», и путь в сообщении — настоящий. pairs —
// загружать ли пары TLS слушателей; нулевое значение — загружать.
type loader struct {
	fsys   fs.FS
	prefix string
	pairs  pairCheck
}

// merged — конфигурация, слитая из файлов, до окружения и валидации.
type merged struct {
	// src — основной файл с наложенными фрагментами и дописанными
	// арендаторами файлов арендаторов, без include и tenants.include.
	src []byte
	// include — шаблоны основного файла, как записаны.
	include []string
	// tenantsInclude — шаблоны файлов арендаторов после слияния, как записаны.
	tenantsInclude []string
	// origins[i] — файл i-го [[tenant]] в src.
	origins []origin
	// files — прочитанные файлы в порядке чтения, путями для сообщений.
	files    []string
	warnings []string
}

func (l loader) load(name string, getenv func(string) (string, bool), environ []string) (Config, []string, error) {
	read, err := l.readLayers(name, getenv)
	if err != nil {
		return Config{}, read.warnings, err
	}
	cfg, more, err := assemble(read.src, getenv, read.origins, l.fsys, l.pairs)
	warnings := slices.Concat(read.warnings, more)
	var broken *unassembled
	if !errors.As(err, &broken) {
		warnings = append(warnings, unknownEnv(cfg, environ)...)
	}
	if err != nil {
		return Config{}, warnings, err
	}
	cfg.Include = read.include
	cfg.Tenants.Include = read.tenantsInclude
	cfg.files = read.files
	return cfg, warnings, nil
}

// readLayers читает основной файл, затем фрагменты include по порядку и
// накладывает их на основной (mergeTables), затем дописывает арендаторов
// файлов tenants.include (appendTenantFiles). Каждый файл сначала строго
// разбирается сам: отказ называет файл, а в слитой конфигурации его уже не
// найти. getenv нужен файлам арендаторов: при tenants.source = "sql" из
// окружения они не читаются.
func (l loader) readLayers(name string, getenv func(string) (string, bool)) (merged, error) {
	base, include, err := l.table(name, true)
	if err != nil {
		return merged{}, err
	}
	delete(base, "include")
	read := merged{include: include, files: []string{l.show(name)}}
	// tenantsFrom — файл, чьё значение tenants.include действует: отказ его
	// шаблона называет этот файл.
	tenantsFrom := name

	fragments, warnings, err := l.expand(name, includeKey, include)
	read.warnings = warnings
	if err != nil {
		return read, fmt.Errorf("%s: %w", l.show(name), err)
	}
	for _, p := range fragments {
		fragment, fragmentErr := l.fragment(p)
		if fragmentErr != nil {
			return read, fragmentErr
		}
		if _, set := tenantsInclude(fragment); set {
			tenantsFrom = p
		}
		mergeTables(base, fragment)
		read.files = append(read.files, l.show(p))
	}
	if err = l.appendTenantFiles(&read, base, name, tenantsFrom, tenantsSource(base, getenv)); err != nil {
		return read, err
	}
	read.src, err = encodeMerged(base)
	return read, err
}

// fragment читает фрагмент p и проверяет, что в нём нет ключей, которые
// фрагмент не объявляет.
func (l loader) fragment(p string) (map[string]any, error) {
	fragment, _, err := l.table(p, false)
	if err != nil {
		return nil, err
	}
	if err = fragmentKeys(fragment); err != nil {
		return nil, fmt.Errorf("%s: %w", l.show(p), err)
	}
	return fragment, nil
}

// table читает файл и разбирает его дважды: строго, по схеме — синтаксис,
// неизвестные ключи и типы значений, — и в карту для слияния. Вторым
// значением возвращает include файла. tenants — файл объявляет арендаторов
// (основной и файл арендаторов, но не фрагмент): отказ разбора тогда
// подсказывает [[tenant]] вместо [tenant].
func (l loader) table(name string, tenants bool) (map[string]any, []string, error) {
	src, err := fs.ReadFile(l.fsys, name)
	if err != nil {
		return nil, nil, fmt.Errorf("чтение конфигурации %s: %w", l.show(name), pathCause(err))
	}
	cfg, _, err := decode(src)
	if err != nil {
		if tenants {
			err = tenantTableHint(src, err)
		}
		return nil, nil, fmt.Errorf("%s: %w", l.show(name), err)
	}
	var table map[string]any
	if _, err := toml.Decode(string(src), &table); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", l.show(name), parseError(src, err))
	}
	return table, cfg.Include, nil
}

// fragmentKeys отвергает во фрагменте то, что фрагмент не объявляет. include
// — порядок слоёв задаёт один список, и фрагмент других файлов не включает.
// [[tenant]] — массив фрагмента заменил бы арендаторов основного файла
// целиком, и порталы пропали бы из-за файла, который правили ради другой
// настройки; арендаторам место в основном файле или в файлах арендаторов.
func fragmentKeys(table map[string]any) error {
	if _, ok := table["include"]; ok {
		return errors.New("include допустим только в основном файле: фрагмент других файлов не включает")
	}
	if _, ok := table["tenant"]; ok {
		return errors.New("[[tenant]] во фрагменте не допускается: арендаторы — в основном файле " +
			"или в файлах [tenants] include (tenants.d); если это файл арендаторов — уберите его из include")
	}
	return nil
}

// show — путь fsys в сообщении.
func (l loader) show(name string) string {
	if l.prefix == "" {
		return name
	}
	return path.Join(l.prefix, name)
}

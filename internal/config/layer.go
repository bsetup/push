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

func Load(file string) (Config, []string, error) {
	return LoadEnv(file, os.LookupEnv, os.Environ())
}

func LoadEnv(file string, getenv func(string) (string, bool), environ []string) (Config, []string, error) {
	return loadDisk(file, getenv, environ, checkPairs)
}

func ReloadEnv(file string, getenv func(string) (string, bool), environ []string) (Config, []string, error) {
	return loadDisk(file, getenv, environ, leavePairs)
}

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
	// Пути задаёт оператор, поэтому корень файловой системы — «/».
	disk := loader{fsys: os.DirFS("/"), prefix: "/", pairs: pairs}
	return disk.load(strings.TrimPrefix(filepath.ToSlash(abs), "/"), getenv, environ)
}

// LoadFS отсчитывает абсолютные пути шаблонов и секретов от корня fsys.
// Предупреждения об окружении возвращаются и при отказе после разбора файла.
func LoadFS(fsys fs.FS, name string, getenv func(string) (string, bool), environ []string) (Config, []string, error) {
	return loader{fsys: fsys}.load(name, getenv, environ)
}

// Files пуст у конфигурации из Parse.
func (c Config) Files() []string { return slices.Clone(c.files) }

type loader struct {
	fsys   fs.FS
	prefix string
	pairs  pairCheck
}

type merged struct {
	src []byte

	include []string

	tenantsInclude []string
	// origins[i] соответствует i-му арендатору в src.
	origins []origin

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

// Каждый файл разбирается отдельно, чтобы отказ назвал его до слияния.
func (l loader) readLayers(name string, getenv func(string) (string, bool)) (merged, error) {
	base, include, err := l.table(name, true)
	if err != nil {
		return merged{}, err
	}
	delete(base, "include")
	read := merged{include: include, files: []string{l.show(name)}}
	// Отказ шаблона называет файл, задавший действующий tenants.include.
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

// Строгий разбор проверяет схему, разбор в карту нужен для слияния.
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

func (l loader) show(name string) string {
	if l.prefix == "" {
		return name
	}
	return path.Join(l.prefix, name)
}

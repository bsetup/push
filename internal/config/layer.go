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

// Load читает конфигурацию из файла — основной файл и фрагменты его include
// (ADR-0068) — и собирает её с окружением процесса. Путь приводится к
// абсолютному: отказы и предупреждения называют файлы путями, которые
// оператор найдёт сам, а относительный шаблон include отсчитывается от
// каталога основного файла, а не от рабочего каталога.
func Load(file string) (Config, []string, error) {
	abs, err := filepath.Abs(file)
	if err != nil {
		return Config{}, nil, fmt.Errorf("чтение конфигурации: %w", err)
	}
	// Путь приходит из флага -config, то есть от оператора, запускающего
	// демон, а фрагменты называет его же файл: прочитать их — это и есть
	// назначение функции, ограничивать выбор каталога здесь нечем и незачем.
	disk := loader{fsys: os.DirFS("/"), prefix: "/"}
	return disk.load(strings.TrimPrefix(filepath.ToSlash(abs), "/"), os.LookupEnv, os.Environ())
}

// LoadFS — Load над файловой системой fsys: name и шаблоны include — пути
// fsys, шаблон с «/» в начале отсчитывается от её корня. getenv — доступ к
// окружению, environ — его перечень: по нему приходят предупреждения о
// переменных BSPUSH_, которые не соответствуют ни одному ключу, — опечатка в
// имени переменной иначе молча не действовала бы. Они приходят и вместе с
// отказом: ключ арендатора под опечаткой даёт отказ «ключ подписи пуст», и
// причина видна только из них. Файл, не разобранный как TOML, своих
// слушателей и арендаторов не знает — сверять переменные тогда не с чем.
func LoadFS(fsys fs.FS, name string, getenv func(string) (string, bool), environ []string) (Config, []string, error) {
	return loader{fsys: fsys}.load(name, getenv, environ)
}

// Files — файлы, из которых собрана конфигурация, в порядке наложения:
// основной, затем фрагменты include. Пути — те же, что в сообщениях загрузки,
// у Load — абсолютные. У конфигурации из Parse список пуст.
func (c Config) Files() []string { return slices.Clone(c.files) }

// loader читает файлы одной конфигурации из fsys. prefix приписывается к пути
// fsys в сообщениях: у Load это «/», и путь в сообщении — настоящий.
type loader struct {
	fsys   fs.FS
	prefix string
}

// merged — конфигурация, слитая из файлов, до окружения и валидации.
type merged struct {
	// src — основной файл с наложенными фрагментами, без include.
	src []byte
	// include — шаблоны основного файла, как записаны.
	include []string
	// files — прочитанные файлы в порядке наложения, путями для сообщений.
	files    []string
	warnings []string
}

func (l loader) load(name string, getenv func(string) (string, bool), environ []string) (Config, []string, error) {
	read, err := l.readLayers(name)
	if err != nil {
		return Config{}, read.warnings, err
	}
	cfg, more, err := assemble(read.src, getenv)
	warnings := slices.Concat(read.warnings, more)
	var broken *unassembled
	if !errors.As(err, &broken) {
		warnings = append(warnings, unknownEnv(cfg, environ)...)
	}
	if err != nil {
		return Config{}, warnings, err
	}
	cfg.Include = read.include
	cfg.files = read.files
	return cfg, warnings, nil
}

// readLayers читает основной файл, затем фрагменты include по порядку и
// накладывает их на основной (mergeTables). Каждый файл сначала строго
// разбирается сам: отказ называет файл, а в слитой конфигурации его уже не
// найти.
func (l loader) readLayers(name string) (merged, error) {
	base, include, err := l.table(name)
	if err != nil {
		return merged{}, err
	}
	delete(base, "include")
	read := merged{include: include, files: []string{l.show(name)}}

	fragments, warnings, err := l.expand(name, include)
	read.warnings = warnings
	if err != nil {
		return read, fmt.Errorf("%s: %w", l.show(name), err)
	}
	for _, p := range fragments {
		if err = l.overlay(base, p); err != nil {
			return read, err
		}
		read.files = append(read.files, l.show(p))
	}
	read.src, err = encodeMerged(base)
	return read, err
}

// overlay читает фрагмент p и накладывает его на собранное base.
func (l loader) overlay(base map[string]any, p string) error {
	fragment, _, err := l.table(p)
	if err != nil {
		return err
	}
	if err = fragmentKeys(fragment); err != nil {
		return fmt.Errorf("%s: %w", l.show(p), err)
	}
	mergeTables(base, fragment)
	return nil
}

// table читает файл и разбирает его дважды: строго, по схеме — синтаксис,
// неизвестные ключи и типы значений, — и в карту для слияния. Вторым
// значением возвращает include файла.
func (l loader) table(name string) (map[string]any, []string, error) {
	src, err := fs.ReadFile(l.fsys, name)
	if err != nil {
		return nil, nil, fmt.Errorf("чтение конфигурации %s: %w", l.show(name), pathCause(err))
	}
	cfg, _, err := decode(src)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", l.show(name), err)
	}
	var table map[string]any
	if _, err := toml.Decode(string(src), &table); err != nil {
		return nil, nil, fmt.Errorf("%s: разбор TOML: %w", l.show(name), err)
	}
	return table, cfg.Include, nil
}

// fragmentKeys отвергает во фрагменте то, что объявляет только основной файл.
// include — порядок слоёв задаёт один список, и фрагмент других файлов не
// включает. [[tenant]] — массив фрагмента заменил бы арендаторов основного
// файла целиком, и порталы пропали бы из-за файла, который правили ради
// другой настройки.
func fragmentKeys(table map[string]any) error {
	if _, ok := table["include"]; ok {
		return errors.New("include допустим только в основном файле: фрагмент других файлов не включает")
	}
	if _, ok := table["tenant"]; ok {
		return errors.New("[[tenant]] во фрагменте не допускается: арендаторы объявляются в основном файле")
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

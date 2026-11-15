package config

import (
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"
)

// patternKey — ключ шаблонов файлов и то, что читается из найденных им
// файлов: сообщения называют ключ, а предупреждение об отсутствующем каталоге
// — ещё и то, чего конфигурация без него не получит.
type patternKey struct {
	name, reads string
	// self — отказ, когда шаблон нашёл сам основной файл.
	self string
}

var (
	// includeKey — фрагменты общих настроек (FR-55).
	includeKey = patternKey{"include", "фрагменты", "основной файл не включается сам в себя"}
	// tenantsIncludeKey — файлы арендаторов (FR-56).
	tenantsIncludeKey = patternKey{"tenants.include", "арендаторы", "основной файл не бывает файлом арендаторов"}
)

// expand раскрывает шаблоны key основного файла name в пути fsys: в порядке
// шаблонов, внутри шаблона — по возрастанию имени. Файл, найденный дважды, и
// сам основной файл — отказ: слой, наложенный второй раз, менял бы порядок
// незаметно для читающего список, а арендаторы файла, прочитанного дважды,
// совпали бы id сами с собой.
func (l loader) expand(name string, key patternKey, patterns []string) ([]string, []string, error) {
	var paths, warnings []string
	from := map[string]string{} // путь → шаблон, которым он найден
	for _, pattern := range patterns {
		found, warning, err := l.expandPattern(path.Dir(name), key, pattern)
		if warning != "" {
			warnings = append(warnings, warning)
		}
		if err != nil {
			return nil, warnings, fmt.Errorf("%s %q: %w", key.name, pattern, err)
		}
		for _, p := range found {
			if p == name {
				return nil, warnings, fmt.Errorf("%s %q: %s", key.name, pattern, key.self)
			}
			if first, dup := from[p]; dup {
				return nil, warnings, fmt.Errorf("%s %q: файл %s уже включён шаблоном %q",
					key.name, pattern, l.show(p), first)
			}
			from[p] = pattern
			paths = append(paths, p)
		}
	}
	return paths, warnings, nil
}

// expandPattern раскрывает один шаблон, относительный — от каталога dir.
// Подстановка (*, ?, [) допустима только в последнем элементе пути, каталог
// шаблона пишется буквально. Нет каталога — предупреждение, а не отказ:
// контейнер без смонтированного каталога фрагментов обязан стартовать. Нет
// файла, названного буквально, — отказ: его ждут. Из каталога берутся только
// обычные файлы (симлинк разыменовывается) с именем не на «.»: скрытые файлы
// редакторов слоями не становятся. Обход свой, а не fs.Glob: тот молча
// пропускает каталог, который не прочитать.
func (l loader) expandPattern(dir string, key patternKey, pattern string) ([]string, string, error) {
	if pattern == "" {
		return nil, "", errors.New("пустой шаблон")
	}
	full := pattern
	if !path.IsAbs(full) {
		full = path.Join(dir, full)
	}
	// Корень fsys — предел: «..» выше него остаются в нём, как «/..» в
	// файловой системе.
	full = strings.TrimPrefix(path.Clean("/"+full), "/")
	if full == "" {
		full = "."
	}
	parent, base := path.Split(full)
	parent = path.Clean(parent)
	if hasMeta(parent) {
		return nil, "", errors.New("подстановка допустима только в имени файла, каталог пишется буквально")
	}
	if !hasMeta(base) {
		if err := l.regular(full); err != nil {
			return nil, "", err
		}
		return []string{full}, "", nil
	}
	if _, err := path.Match(base, ""); err != nil {
		return nil, "", fmt.Errorf("шаблон не разбирается: %w", err)
	}

	entries, err := fs.ReadDir(l.fsys, parent)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Sprintf("каталога %s из %s %q нет: %s из него не читаются",
			l.show(parent), key.name, pattern, key.reads), nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("каталог %s не читается: %w", l.show(parent), pathCause(err))
	}
	var found []string
	for _, e := range entries { // fs.ReadDir отдаёт записи по возрастанию имени
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if match, _ := path.Match(base, e.Name()); !match {
			continue
		}
		p := path.Join(parent, e.Name())
		if err := l.regular(p); err != nil {
			return nil, "", err
		}
		found = append(found, p)
	}
	return found, "", nil
}

// regular проверяет, что по пути — обычный файл; симлинк разыменовывается.
func (l loader) regular(name string) error {
	info, err := fs.Stat(l.fsys, name)
	switch {
	case errors.Is(err, fs.ErrNotExist) && l.isLink(name):
		return fmt.Errorf("%s — ссылка на файл, которого нет", l.show(name))
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("файла %s нет", l.show(name))
	case err != nil:
		return fmt.Errorf("%s не читается: %w", l.show(name), pathCause(err))
	case info.IsDir():
		return fmt.Errorf("%s — каталог: файлы каталога включает шаблон вида \"каталог/*.toml\"", l.show(name))
	case !info.Mode().IsRegular():
		return fmt.Errorf("%s — не обычный файл", l.show(name))
	}
	return nil
}

// isLink — симлинк ли сам путь, без разыменования. fsys без ReadLinkFS
// ссылок не различает — тогда путь считается не ссылкой.
func (l loader) isLink(name string) bool {
	info, err := fs.Lstat(l.fsys, name)
	return err == nil && info.Mode()&fs.ModeSymlink != 0
}

// hasMeta — есть ли в элементе пути подстановка path.Match.
func hasMeta(s string) bool { return strings.ContainsAny(s, `*?[\`) }

// pathCause — причина отказа файловой системы без её пути: путь fsys у Load
// записан без «/» в начале, и сообщение называет файл само.
func pathCause(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

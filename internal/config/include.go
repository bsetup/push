package config

import (
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"
)

type patternKey struct {
	name, reads string

	self string
}

var (
	includeKey = patternKey{"include", "фрагменты", "основной файл не включается сам в себя"}

	tenantsIncludeKey = patternKey{"tenants.include", "арендаторы", "основной файл не бывает файлом арендаторов"}
)

func (l loader) expand(name string, key patternKey, patterns []string) ([]string, []string, error) {
	var paths, warnings []string
	from := map[string]string{}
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

// Отсутствие каталога допустимо для контейнера без смонтированных фрагментов.
// fs.Glob не подходит: он молча пропускает нечитаемый каталог.
func (l loader) expandPattern(dir string, key patternKey, pattern string) ([]string, string, error) {
	if pattern == "" {
		return nil, "", errors.New("пустой шаблон")
	}
	full := pattern
	if !path.IsAbs(full) {
		full = path.Join(dir, full)
	}
	// path.Clean удерживает «..» внутри корня fsys.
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

// Без ReadLinkFS файловая система не различает ссылки.
func (l loader) isLink(name string) bool {
	info, err := fs.Lstat(l.fsys, name)
	return err == nil && info.Mode()&fs.ModeSymlink != 0
}

func hasMeta(s string) bool { return strings.ContainsAny(s, `*?[\`) }

// Сообщение уже называет файл, а путь fsys не содержит начального «/».
func pathCause(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

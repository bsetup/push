package main

import (
	"context"
	"fmt"
	"strings"
)

// change — Markdown-файл, изменённый от базы: буква статуса git (A, M, R, C),
// путь в рабочем дереве и, у переименования и копии, прежний путь.
type change struct {
	status    byte
	old, path string
}

// addedLines — новые строки Markdown от base до рабочего дерева. Имена
// файлов берутся из вывода -z (пробелы, кавычки и иные знаки в имени не
// портят разбор), а из самих диффов читаются только заголовки фрагментов —
// префиксы путей и прочие настройки diff пользователя на разбор не влияют.
// Новый, скопированный и неотслеживаемый файл новы целиком.
func addedLines(ctx context.Context, base string) (map[string]lineSet, error) {
	status, err := git(ctx, "diff", "--name-status", "-z", "-M", "--diff-filter=AMRC", base, "--", "*.md")
	if err != nil {
		return nil, err
	}
	changes, err := parseNameStatus(status)
	if err != nil {
		return nil, err
	}
	added := map[string]lineSet{}
	for _, c := range changes {
		switch c.status {
		case 'A', 'C':
			added[c.path] = nil
		default:
			paths := []string{c.path}
			if c.status == 'R' {
				paths = []string{c.old, c.path}
			}
			diff, derr := git(ctx, append([]string{"diff", "-U0", "--no-color", "--no-ext-diff", "-M", base, "--"},
				paths...)...)
			if derr != nil {
				return nil, derr
			}
			added[c.path] = parseHunks(diff)
		}
	}
	untracked, err := git(ctx, "ls-files", "-z", "--others", "--exclude-standard", "--", "*.md")
	if err != nil {
		return nil, err
	}
	for path := range strings.SplitSeq(untracked, "\x00") {
		if path != "" {
			added[path] = nil
		}
	}
	return added, nil
}

// parseNameStatus разбирает git diff --name-status -z: статус и путь, у
// переименования и копии — два пути, прежний и новый; поля разделены NUL.
func parseNameStatus(out string) ([]change, error) {
	fields := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	var changes []change
	for i := 0; i < len(fields) && fields[i] != ""; {
		status := fields[i][0]
		c := change{status: status}
		switch status {
		case 'R', 'C':
			if i+2 >= len(fields) {
				return nil, fmt.Errorf("git diff --name-status: у %q нет двух путей", fields[i])
			}
			c.old, c.path = fields[i+1], fields[i+2]
			i += 3
		default:
			if i+1 >= len(fields) {
				return nil, fmt.Errorf("git diff --name-status: у %q нет пути", fields[i])
			}
			c.path = fields[i+1]
			i += 2
		}
		changes = append(changes, c)
	}
	return changes, nil
}

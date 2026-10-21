// Command links проверяет ссылки документации без сети (шаг 26): у каждой
// относительной ссылки Markdown есть файл или каталог, на который она
// указывает, у ссылки с якорем — заголовок с таким якорем в целевом
// документе, а внешний адрес записан как URL http(s) и ведёт на домен из
// списка ниже. Существование внешних страниц не проверяется: сеть в make
// audit не нужна, а чужой сайт, отвечающий раз в сутки ошибкой, делал бы
// гейт плавающим. Битая ссылка — отказ make audit, а не находка читателя.
package main

import (
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path"
	"slices"
	"strings"
)

// externalHosts — домены, на которые документация вправе ссылаться. Новый
// домен добавляется сюда сознательно: опечатка в адресе или ссылка на
// случайную страницу иначе не видны никому, кроме читателя.
var externalHosts = []string{
	"go.dev",                    // спецификация Go, Effective Go
	"pkg.go.dev",                // документация модулей
	"github.com",                // репозиторий проекта и зависимостей
	"raw.githubusercontent.com", // тексты руководств стиля (CLAUDE.md, development.md)
	"www.alexedwards.net",       // статьи Alex Edwards (development.md §9)
	"datatracker.ietf.org",      // RFC
	"keepachangelog.com",        // формат CHANGELOG.md
	"semver.org",                // версия выпуска (ADR-0047)
}

// skipDirs — каталоги, где Markdown не документация проекта: служебные
// каталоги инструментов, артефакты сборки и данные разработки.
var skipDirs = []string{".git", ".superpowers", ".claude", ".cache", ".idea", "bin", "dist", "data", "node_modules"}

func main() {
	problems, err := check(os.DirFS("."))
	if err != nil {
		fmt.Fprintf(os.Stderr, "links: %v\n", err)
		os.Exit(2)
	}
	if len(problems) > 0 {
		fmt.Fprintln(os.Stderr, "links: ссылки документации расходятся с репозиторием:")
		for _, p := range problems {
			fmt.Fprintf(os.Stderr, "  - %s\n", p)
		}
		os.Exit(1)
	}
}

// check возвращает битые ссылки всех документов Markdown дерева.
func check(fsys fs.FS) ([]string, error) {
	var docs []string
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && p != "." && slices.Contains(skipDirs, d.Name()) {
			return fs.SkipDir
		}
		if !d.IsDir() && strings.HasSuffix(p, ".md") {
			docs = append(docs, p)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	anchors := map[string][]string{}
	anchorsOf := func(doc string) ([]string, error) {
		if a, ok := anchors[doc]; ok {
			return a, nil
		}
		src, err := fs.ReadFile(fsys, doc)
		if err != nil {
			return nil, err
		}
		anchors[doc] = headingAnchors(string(src))
		return anchors[doc], nil
	}

	var problems []string
	for _, doc := range docs {
		src, err := fs.ReadFile(fsys, doc)
		if err != nil {
			return nil, err
		}
		for _, l := range links(string(src)) {
			if msg := checkLink(fsys, doc, l.target, anchorsOf); msg != "" {
				problems = append(problems, fmt.Sprintf("%s:%d: %s — %s", doc, l.line, l.target, msg))
			}
		}
	}
	return problems, nil
}

// checkLink — причина, по которой ссылка битая, или пустая строка.
func checkLink(fsys fs.FS, doc, target string, anchorsOf func(string) ([]string, error)) string {
	if strings.Contains(target, "://") || strings.HasPrefix(target, "mailto:") {
		return checkExternal(target)
	}
	file, anchor, _ := strings.Cut(target, "#")
	dest := doc
	if file != "" {
		unescaped, err := url.PathUnescape(file)
		if err != nil {
			return "путь не разбирается: " + err.Error()
		}
		dest = path.Clean(path.Join(path.Dir(doc), unescaped))
		if dest == ".." || strings.HasPrefix(dest, "../") {
			return "ведёт за пределы репозитория"
		}
		if _, err := fs.Stat(fsys, dest); err != nil {
			return "файла или каталога нет"
		}
	}
	if anchor == "" {
		return ""
	}
	if !strings.HasSuffix(dest, ".md") {
		return "якорь у ссылки не на документ Markdown"
	}
	known, err := anchorsOf(dest)
	if err != nil {
		return "документ не читается: " + err.Error()
	}
	if !slices.Contains(known, anchor) {
		return fmt.Sprintf("в %s нет заголовка с якорем «%s»", dest, anchor)
	}
	return ""
}

// checkExternal проверяет внешний адрес без обращения к сети: форму URL и
// домен из списка externalHosts.
func checkExternal(target string) string {
	u, err := url.Parse(target)
	if err != nil {
		return "адрес не разбирается: " + err.Error()
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return "схема " + u.Scheme + " — ссылки ведут только на http(s)"
	}
	if u.Host == "" || strings.ContainsAny(u.Host, " <>") {
		return "в адресе нет хоста"
	}
	if !slices.Contains(externalHosts, u.Hostname()) {
		return "домен " + u.Hostname() + " не в списке scripts/links (externalHosts)"
	}
	return ""
}

package main

import (
	"fmt"
	"io"
	"strings"

	"bsetup-push/internal/config"
)

// cmdConfig — FR-49: разбор и валидация конфигурации без сети и печать
// итогового набора: прочитанных файлов, источников состояния, арендаторов
// конфигурации и адресов, которые процесс займёт. Печатается то, что
// разрешилось из всех слоёв приоритета (site/content/docs/configuration/README.md,
// «Приоритет источников конфигурации»): адрес хранилища и адрес слушателя правят и
// фрагментом, и переменной окружения, и по основному файлу узнать, куда пойдёт
// процесс, нельзя.
//
// Сети нет: ни биндинга слушателей, ни подключения к драйверам. config
// запускают на машине, с которой СУБД или Redis могут быть недоступны, и отказ
// проверки по этой причине был бы ложным.
func cmdConfig(args []string, stdout, stderr io.Writer) int {
	cfg, warnings, code, ok := loadConfig(configFlags(stderr), args, stdout, stderr)
	if !ok {
		return code
	}
	printWarnings(stderr, warnings)

	fmt.Fprintln(stdout, "конфигурация корректна")
	printFiles(stdout, cfg.Files())
	fmt.Fprintf(stdout, "режим: %s\n", cfg.Server.Mode)
	for _, s := range cfg.ResolvedSources() {
		printSource(stdout, s)
	}
	for _, t := range cfg.ResolvedTenants() {
		printTenant(stdout, t)
	}
	for i, l := range cfg.Listeners {
		routes := strings.Join(l.Routes, ", ")
		if l.TLS.CertFile != "" {
			routes += ", TLS"
		}
		fmt.Fprintf(stdout, "listener[%d]: %s — %s\n", i, l.Address, routes)
	}
	if cfg.Observability.Address == "" {
		fmt.Fprintln(stdout, "observability: выключен")
	} else {
		fmt.Fprintf(stdout, "observability: %s\n", cfg.Observability.Address)
	}
	return exitOK
}

// printFiles печатает файлы, из которых собрана конфигурация, в порядке
// чтения: основной, фрагменты include, файлы арендаторов. По списку видно, что
// файл, не подошедший под шаблон (conf.d/50-log.conf вместо .toml), не
// прочитан: иначе о нём говорило бы лишь то, что его настройка не действует.
func printFiles(w io.Writer, files []string) {
	fmt.Fprintln(w, "файлы:")
	for _, f := range files {
		fmt.Fprintf(w, "  %s\n", f)
	}
}

// printSource печатает источник одной строкой: драйвер и в скобках адрес и
// срок хранения потока шины, если источник ими пользуется. Скобка с пустым
// значением читалась бы как ключ, который забыли задать.
func printSource(w io.Writer, s config.ResolvedSource) {
	var details []string
	if s.DSN != "" {
		details = append(details, "dsn: "+s.DSN)
	}
	if s.Retention > 0 {
		details = append(details, "retention: "+s.Retention.String())
	}
	if len(details) == 0 {
		fmt.Fprintf(w, "%s: %s\n", s.Label, s.Name)
		return
	}
	fmt.Fprintf(w, "%s: %s (%s)\n", s.Label, s.Name, strings.Join(details, ", "))
}

// printTenant печатает арендатора конфигурации одной строкой: id, файл,
// объявивший арендатора (его править в tenants.d), путь key_file, если ключ
// пришёл из него, и способ защиты публикации с путём файла секрета
// (ADR-0075). Ни ключа, ни секрета в строке нет: ResolvedTenant их не несёт
// (NFR-22). Арендатор облачного режима способа не имеет: публикацию проверяет
// подпись (ADR-0076). Выключенный арендатор помечается: в списке он выглядел
// бы действующим.
func printTenant(w io.Writer, t config.ResolvedTenant) {
	line := fmt.Sprintf("арендатор %s: %s", t.ID, t.Origin)
	if t.KeyFile != "" {
		line += ", ключ из файла " + t.KeyFile
	}
	if t.PublishAuth != "" {
		line += ", публикация " + t.PublishAuth
	}
	if t.PublishSecretFile != "" {
		line += ", секрет из файла " + t.PublishSecretFile
	}
	if !t.Enabled {
		line += ", выключен"
	}
	fmt.Fprintln(w, line)
}

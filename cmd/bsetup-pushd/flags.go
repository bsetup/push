package main

import (
	"errors"
	"flag"
	"fmt"
	"io"

	"bsetup-push/internal/app"
)

// flagSet — флаги подкоманды вместе с общим -config (у version его нет).
type flagSet struct {
	*flag.FlagSet
	config *string
}

// newFlagSet заводит набор флагов подкоманды. Подсказку печатает parseFlags, и
// Usage пакета flag пуст: на -h подсказка уходит в stdout с нулевым кодом, на
// ошибку — в stderr.
func newFlagSet(name string, stderr io.Writer, withConfig bool) *flagSet {
	fs := &flagSet{FlagSet: flag.NewFlagSet(name, flag.ContinueOnError)}
	fs.SetOutput(stderr)
	fs.Usage = func() {}
	if withConfig {
		fs.config = fs.String("config", "", "путь к TOML-файлу конфигурации")
	}
	return fs
}

func serveFlags(stderr io.Writer) *flagSet   { return newFlagSet("serve", stderr, true) }
func configFlags(stderr io.Writer) *flagSet  { return newFlagSet("config", stderr, true) }
func reloadFlags(stderr io.Writer) *flagSet  { return newFlagSet("reload", stderr, true) }
func versionFlags(stderr io.Writer) *flagSet { return newFlagSet("version", stderr, false) }

// inspectFlags — флаги inspect, разобранные в o.
func inspectFlags(stderr io.Writer, o *app.InspectOptions) *flagSet {
	fs := newFlagSet("inspect", stderr, true)
	fs.StringVar(&o.Tenant, "tenant", "", "идентификатор арендатора (обязателен вместе с -channel)")
	fs.StringVar(&o.Channel, "channel", "", "CHANNEL_ID: privateId[:publicId][.signature], несколько — через /")
	fs.BoolVar(&o.History, "history", false, "показать хранящиеся сообщения канала")
	fs.StringVar(&o.Since, "since", "", "курсор докачки: mid, строго после которого показывать историю")
	fs.BoolVar(&o.Presence, "presence", false, "показать метки присутствия по обеим частям канала")
	fs.BoolVar(&o.Processes, "processes", false, "показать живые процессы установки")
	fs.BoolVar(&o.Tenants, "tenants", false, "показать список арендаторов из всех источников")
	return fs
}

// subcommandFlags — флаги подкоманды по имени для help; nil — такой нет.
func subcommandFlags(name string, stderr io.Writer) *flagSet {
	switch name {
	case "serve":
		return serveFlags(stderr)
	case "config":
		return configFlags(stderr)
	case "reload":
		return reloadFlags(stderr)
	case "inspect":
		return inspectFlags(stderr, &app.InspectOptions{})
	case "version":
		return versionFlags(stderr)
	}
	return nil
}

// parseFlags разбирает флаги подкоманды. При ok = false продолжать нельзя, а
// code — код выхода: на -h подсказка в stdout и ноль, на неизвестный флаг и
// лишний позиционный аргумент — ошибка командной строки. Лишний аргумент не
// пропускается молча: «config -config a.toml b.toml» иначе проверял бы один
// первый файл.
func parseFlags(fs *flagSet, args []string, stdout, stderr io.Writer) (code int, ok bool) {
	err := fs.Parse(args)
	switch {
	case errors.Is(err, flag.ErrHelp):
		printFlags(fs, stdout)
		return exitOK, false
	case err != nil:
		// Текст ошибки пакет flag уже напечатал в stderr.
		printFlags(fs, stderr)
		return exitUsage, false
	case fs.NArg() > 0:
		fmt.Fprintf(stderr, "%s: лишние аргументы: %q\n", fs.Name(), fs.Args())
		return exitUsage, false
	}
	return exitOK, true
}

// printFlags печатает подсказку по флагам подкоманды.
func printFlags(fs *flagSet, w io.Writer) {
	fmt.Fprintf(w, "использование: bsetup-pushd %s [флаги]\n", fs.Name())
	out := fs.Output()
	fs.SetOutput(w)
	fs.PrintDefaults()
	fs.SetOutput(out)
}

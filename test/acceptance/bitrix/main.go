//go:build harness

// Command bitrix воспроизводит издателя pull и подписчиков pull.js без портала
// (pull 26.100, lib/protobuftransport.php:18 и install/js/pull/connector/src/connector.js).
package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"strconv"
	"time"
)

type options struct {
	key      string
	portal   string
	mobile   string
	secure   string
	publish  string
	hostname string
	expiry   uint32

	algo string
	// clientID — хеш лицензии портала; пусто в обычном режиме.
	clientID string
	server   string
	prefix   string
}

func (o *options) register(fs *flag.FlagSet) {
	fs.StringVar(&o.key, "key", "", "ключ подписи портала (pull.signature_key)")
	fs.StringVar(&o.portal, "portal", "http://nginx", "домен портала: im_subscrider.conf в server-блоке портала")
	fs.StringVar(&o.mobile, "mobile", "http://nginx:8893", "мобильный порт без TLS")
	fs.StringVar(&o.secure, "secure", "https://nginx:8894", "мобильный порт с TLS (сертификат самоподписан)")
	fs.StringVar(&o.publish, "publish", "http://nginx:8895/bitrix/pub/", "path_to_publish модуля pull")
	fs.StringVar(&o.hostname, "hostname", "portal.bitrix.test", "Config::getHostname() портала — параметр hostname")
	fs.StringVar(&o.algo, "algo", "sha1", "pull.signature_algo: алгоритм подписей каналов и публикации")
	fs.StringVar(&o.clientID, "cloud", "", "облачный режим: clientId портала — хеш лицензии (32 hex)")
	fs.StringVar(&o.server, "server", "", "облачный режим: TLS-слушатель bsetup-pushd, https://хост[:порт]")
	fs.StringVar(&o.prefix, "prefix", "", "id арендатора: префикс пути /<id>/ (shared_server_address = <хост>/<id>)")
	fs.Func("expiry", "expiry событий, секунды (умолчание 86400)", func(v string) error {
		n, err := strconv.ParseUint(v, 10, 32)
		o.expiry = uint32(n)
		return err
	})
}

func main() {
	log.SetFlags(log.Ltime | log.Lmicroseconds)
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "использование: bitrix php|traffic [флаги]")
		os.Exit(2)
	}
	var o options
	fs := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	o.expiry = 86400
	o.register(fs)
	switch os.Args[1] {
	case "php":
		_ = fs.Parse(os.Args[2:])
		need(o)
		os.Exit(runPHP(o))
	case "traffic":
		var t trafficOptions
		fs.IntVar(&t.perKind, "per-kind", 2, "клиентов на сочетание транспорта, формата и порта (их 12)")
		fs.Float64Var(&t.rate, "rate", 3, "хитов PHP в секунду на всех издателей")
		fs.IntVar(&t.publishers, "publishers", 2, "издателей — воркеров PHP")
		fs.StringVar(
			&t.ready,
			"ready",
			"/tmp/traffic.ready",
			"файл, который появляется, когда все клиенты получили опорное сообщение",
		)
		fs.StringVar(&t.stop, "stop", "/tmp/traffic.stop", "файл, по появлению которого издатели останавливаются")
		fs.StringVar(
			&t.window,
			"window",
			"/tmp/traffic.window",
			"файл окна перезапуска: пока он есть (и три секунды после), недоступность сервера законна",
		)
		fs.StringVar(
			&t.reload,
			"reload",
			"/tmp/traffic.reload",
			"файл окна перечитывания: пока он есть (и три секунды после), обрыв подписки — дефект",
		)
		fs.DurationVar(&t.limit, "limit", 15*time.Minute, "наибольшая длительность сценария")
		fs.DurationVar(
			&t.settle,
			"settle",
			90*time.Second,
			"сколько ждать доставки опубликованного после остановки издателей",
		)
		fs.IntVar(
			&t.restarts,
			"restarts",
			0,
			"сколько перезапусков сервера ждёт сценарий: каждый подписчик WebSocket обязан увидеть SERVER_RESTART столько раз",
		)
		_ = fs.Parse(os.Args[2:])
		need(o)
		os.Exit(runTraffic(o, t))
	default:
		fmt.Fprintf(os.Stderr, "неизвестная подкоманда %q: php или traffic\n", os.Args[1])
		os.Exit(2)
	}
}

func need(o options) {
	if err := o.check(); err != nil {
		log.Fatal(err)
	}
}

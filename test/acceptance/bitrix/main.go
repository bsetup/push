//go:build harness

// Command bitrix — клиенты стенда приёмки (test/acceptance/stand):
// издатель в форме PHP-модуля pull и подписчики по правилам pull.js. Живого
// портала у приёмки нет, поэтому обе стороны повторяют код модуля по смыслу,
// со ссылками на его строки (pull 26.100):
//
//   - публикация — ProtobufTransport::sendMessages
//     (lib/protobuftransport.php:18): получатели события режутся по
//     limit_max_channels_per_request, все сообщения хита идут в один Request,
//     Request — в свой RequestBatch и свой POST на path_to_publish с
//     binaryMode=true&hostname=…; текстовый путь — CPullChannel::Send
//     (classes/general/pull_channel.php:556-617): каналы — по
//     nginx_command_per_hit на POST, CHANNEL_ID через «/», Message-Expiry;
//   - подписка — Connector pull.js (install/js/pull/connector/src/connector.js,
//     install/js/pull/connector/src/transport/longpolling.js): курсор
//     session.mid — mid последнего события, на 304 — Last-Message-Id, повторы
//     по последним десяти mid, SERVER_RESTART — переподключение через 15
//     секунд (install/js/pull/connector/src/connector.js:365), обрыв — по
//     таблице задержек getConnectionAttemptDelay.
//
// Подкоманды:
//
//	bitrix php     — формы хита PHP: [100+50] и [60+60] одним Request, текстовый
//	                 путь по nginx_command_per_hit каналов, channelStats; доставка
//	                 каждому получателю
//	bitrix traffic — клиенты LP и WS (текст и binaryMode, порт портала, 8893,
//	                 8894 с TLS) под непрерывными публикациями PHP-формой, пока не
//	                 появится файл -stop; итог — потери, инверсии, повторы, а в
//	                 окне перечитывания (-reload) — доставки и обрывы подписки
//
// Облачный режим модуля (-cloud <clientId> -server https://хост[:порт]):
// публикация с clientId и подписью signature= алгоритмом -algo, подписчики —
// напрямую к TLS-слушателю bsetup-pushd на корневой /subws/; -prefix <id> —
// префикс пути /<id>/ (shared_server_address = <хост>/<id>), в обычном режиме
// — перед путями path_to_* (cloud.go).
//
// Собирается с тегом harness (make build/harness) под linux и запускается в
// контейнере-клиенте стенда (test/acceptance/stand/run.sh).
package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"strconv"
	"time"
)

// options — адреса стенда и ключ. Значения по умолчанию — раскладка
// test/acceptance/stand/compose.yaml: nginx под именем nginx, portal.bitrix.test
// — домен портала.
type options struct {
	key      string
	portal   string
	mobile   string
	secure   string
	publish  string
	hostname string
	expiry   uint32

	// algo — pull.signature_algo: подписи каналов и публикации.
	algo string
	// clientID — облачный режим: хеш лицензии портала (getPublicLicenseCode);
	// пусто — обычный режим.
	clientID string
	// server — облачный режим: TLS-слушатель bsetup-pushd, https://хост[:порт]
	// — shared_server_address без префикса.
	server string
	// prefix — id арендатора префиксом пути /<id>/.
	prefix string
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

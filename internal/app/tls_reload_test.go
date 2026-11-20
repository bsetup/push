package app

import (
	"context"
	"crypto/x509"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
)

// Перечитывание пары TLS слушателя по SIGHUP (FR-63, ADR-0077) проверяется
// через Run, как перечитывание арендаторов. Пара лежит в файлах tls/cert.pem
// и tls/key.pem каталога процесса, слушатель подписки работает на TLS,
// публикация идёт открытым HTTP на loopback. Какую пару слушатель отдаёт,
// видно по серийному номеру сертификата в рукопожатии.

// Записи журнала о перечитывании пары.
const (
	pairReloaded = "пара TLS перечитана"
	pairRefused  = "пара TLS не перечитана: действует прежняя"
	pairMoved    = "пара TLS не перечитана: путь изменён, нужен перезапуск"
)

// notAfterSeries — серия срока сертификата слушателя подписки: метка — адрес
// из конфигурации, а не тот, что занял слушатель.
const notAfterSeries = `bsetup_push_tls_cert_not_after_seconds{listener="127.0.0.1:0"}`

// tlsMain — reloadMain, у которого слушатель подписки — на TLS с парой
// certFile и keyFile.
func tlsMain(certFile, keyFile string) string {
	return strings.Replace(reloadMain, "routes = [\"sub\"]\n",
		fmt.Sprintf("routes = [\"sub\"]\n[listener.tls]\ncert_file = %q\nkey_file = %q\n", certFile, keyFile), 1)
}

// newTLSReloadable — процесс с окружением vars, подпиской по TLS с парой pair
// в файлах tls/cert.pem и tls/key.pem и файлами files, не запущенный.
func newTLSReloadable(t *testing.T, vars []string, pair testPair, files ...string) *reloadable {
	t.Helper()
	p := newReloadable(t, vars, files...)
	p.write("tls/cert.pem", string(pair.cert), "tls/key.pem", string(pair.key),
		"config.toml", tlsMain(p.path("tls/cert.pem"), p.path("tls/key.pem")))
	return p
}

// path — абсолютный путь файла name каталога конфигурации.
func (p *reloadable) path(name string) string { return filepath.Join(p.root, filepath.FromSlash(name)) }

// writePair кладёт пару pair в файлы tls/cert.pem и tls/key.pem.
func (p *reloadable) writePair(pair testPair) {
	p.t.Helper()
	p.write("tls/cert.pem", string(pair.cert), "tls/key.pem", string(pair.key))
}

// serial — серийный номер сертификата, который слушатель подписки предъявляет
// новому рукопожатию: serverName — имя SNI, пусто — без SNI.
func (p *reloadable) serial(serverName string, roots *x509.CertPool) string {
	p.t.Helper()
	serial, _ := handshake(p.t, routeAddress(p.t, p.out, config.RouteSub), serverName, roots)
	return serial
}

// gauge — значение серии series в выдаче /metrics body.
func gauge(t *testing.T, body, series string) float64 {
	t.Helper()
	for _, line := range strings.Split(body, "\n") {
		if value, ok := strings.CutPrefix(line, series+" "); ok {
			v, err := strconv.ParseFloat(value, 64)
			require.NoErrorf(t, err, "значение серии %s — число: %q", series, value)
			return v
		}
	}
	t.Fatalf("в выдаче /metrics нет серии %s:\n%s", series, body)
	return 0
}

// notAfterOf — время из атрибута not_after записи rec.
func notAfterOf(t *testing.T, rec map[string]any) time.Time {
	t.Helper()
	text, _ := rec["not_after"].(string)
	at, err := time.Parse(time.RFC3339, text)
	require.NoErrorf(t, err, "not_after записи — время RFC 3339: %v", rec)
	return at
}

// После SIGHUP новое рукопожатие видит новую пару — и с SNI, и без него:
// клиенту без SNI crypto/tls отдал бы первую пару списка Certificates, будь он
// непуст. Неизменная пара — запись info с changed=false. Соединение, открытое
// до подмены, живёт: WebSocket, подключённый до подмены пары, получает
// публикацию после неё (FR-63).
func TestHangupSwapsTLSPairForNewHandshakes(t *testing.T) {
	a, b := issuePair(t, 1), issuePair(t, 2)
	roots := rootsOf(t, a, b)
	p := newTLSReloadable(t, nil, a, "tenants.d/a.toml", portalFile("a"))
	p.start()
	require.Equalf(t, a.notAfter.Unix(), int64(gauge(t, p.metric(), notAfterSeries)),
		"срок сертификата виден метрикой с самого старта")
	conn, _, err := websocket.Dial(t.Context(), "wss://"+routeAddress(t, p.out, config.RouteSub)+
		"/bitrix/subws/?CHANNEL_ID="+parkedChannel, &websocket.DialOptions{HTTPClient: tlsClient(t, roots)})
	require.NoErrorf(t, err, "подписка поверх TLS обязана подключаться")
	t.Cleanup(func() { _ = conn.CloseNow() })
	metrics := observabilityAddress(t, p.out)
	require.Eventuallyf(t, func() bool {
		return strings.Contains(metricsText(metrics), `bsetup_push_connections{transport="websocket"} 1`)
	}, 3*time.Second, 5*time.Millisecond, "подписка обязана встать в реестр")

	p.hangup()
	kept := p.records(pairReloaded)
	require.Lenf(t, kept, 1, "неизменная пара — тоже запись, журнал: %s", p.out.String())
	assert.Equalf(t, "INFO", kept[0]["level"], "перечитанная пара — запись info: %v", kept[0])
	assert.Equalf(t, false, kept[0]["changed"], "пара не менялась: %v", kept[0])
	assert.Equalf(t, a.serial, kept[0]["serial"], "запись называет серийный номер: %v", kept[0])
	assert.Truef(t, a.notAfter.Equal(notAfterOf(t, kept[0])), "запись называет срок: %v", kept[0])
	assert.Equalf(t, "127.0.0.1:0", kept[0]["listener"], "запись называет слушателя: %v", kept[0])

	p.writePair(b)
	rec := p.hangup()

	require.Equalf(t, reloadApplied, rec["msg"], "перечитывание обязано примениться: %v", rec)
	swapped := p.records(pairReloaded)
	require.Lenf(t, swapped, 2, "подмена — запись, журнал: %s", p.out.String())
	assert.Equalf(t, true, swapped[1]["changed"], "пара сменилась: %v", swapped[1])
	assert.Equalf(t, b.serial, swapped[1]["serial"], "запись называет новый номер: %v", swapped[1])
	assert.Equalf(t, b.serial, p.serial(tlsHost, roots), "рукопожатие с SNI видит новую пару")
	assert.Equalf(t, b.serial, p.serial("", roots), "рукопожатие без SNI видит новую пару")
	body := p.metric()
	assert.Equalf(t, b.notAfter.Unix(), int64(gauge(t, body, notAfterSeries)), "метрика срока — новой пары")
	assert.Containsf(t, body, `bsetup_push_tls_reloads_total{result="applied"} 2`, "оба перечитывания считаются")
	require.Equalf(t, http.StatusOK, p.publish("client-a"), "публикация принимается")
	assert.Equalf(t, "тело", readText(t, conn), "соединение, открытое на прежней паре, живо")
}

// Битая пара не заменяет действующую и даёт свой отказ (запись error и
// счётчик), а арендаторы того же перечитывания применяются: правило «отказ —
// целиком» (ADR-0070, п. 7) пары не касается (ADR-0077).
func TestHangupWithBrokenTLSPairKeepsItAndAppliesTenants(t *testing.T) {
	a := issuePair(t, 1)
	p := newTLSReloadable(t, nil, a, "tenants.d/a.toml", portalFile("a"), "tenants.d/b.toml", portalFile("b"))
	p.start()
	p.write("tls/cert.pem", "не PEM", "tenants.d/c.toml", portalFile("c"))

	rec := p.hangup()

	require.Equalf(t, reloadApplied, rec["msg"], "битая пара не отвергает арендаторов: %v", rec)
	assert.Equalf(t, []string{"c"}, stringsOf(rec["added"]), "арендатор нового файла применён")
	assert.Equalf(t, http.StatusOK, p.publish("client-c"), "арендатор нового файла обслуживается")
	refused := p.records(pairRefused)
	require.Lenf(t, refused, 1, "битая пара — свой отказ, журнал: %s", p.out.String())
	assert.Equalf(t, "ERROR", refused[0]["level"], "отказ пары — запись error: %v", refused[0])
	assert.Equalf(t, p.path("tls/cert.pem"), refused[0]["cert_file"], "отказ называет файл: %v", refused[0])
	assert.NotEmptyf(t, refused[0]["error"], "отказ называет причину: %v", refused[0])
	assert.Equalf(t, a.serial, p.serial(tlsHost, rootsOf(t, a)), "действует прежняя пара")
	body := p.metric()
	assert.Containsf(t, body, `bsetup_push_tls_reloads_total{result="refused"} 1`, "отказ пары считается")
	assert.Containsf(t, body, `bsetup_push_config_reloads_total{result="applied"} 1`, "арендаторы применены")
}

// Отказ арендаторов подмену пары не блокирует: битый файл арендаторов
// отвергает набор, а новая пара действует для новых рукопожатий.
func TestHangupWithRefusedTenantsStillSwapsTLSPair(t *testing.T) {
	a, b := issuePair(t, 1), issuePair(t, 2)
	p := newTLSReloadable(t, nil, a, "tenants.d/a.toml", portalFile("a"), "tenants.d/b.toml", portalFile("b"))
	p.start()
	p.writePair(b)
	p.write("tenants.d/b.toml", "[[tenant]\nid = \"b\"\n")

	rec := p.hangup()

	require.Equalf(t, reloadRefused, rec["msg"], "битый файл арендаторов отвергает набор: %v", rec)
	assert.Equalf(t, b.serial, p.serial(tlsHost, rootsOf(t, a, b)), "новая пара действует и при отказе арендаторов")
	swapped := p.records(pairReloaded)
	require.Lenf(t, swapped, 1, "подмена пары — запись, журнал: %s", p.out.String())
	assert.Equalf(t, true, swapped[0]["changed"], "пара сменилась: %v", swapped[0])
	body := p.metric()
	assert.Containsf(t, body, `bsetup_push_tls_reloads_total{result="applied"} 1`, "подмена считается")
	assert.Containsf(t, body, `bsetup_push_config_reloads_total{result="refused"} 1`, "отказ арендаторов считается")
}

// Путь пары изменён, а файла по старому пути уже нет: путь меняет только
// перезапуск, и процесс предупреждает об этом, продолжая на паре, прочитанной
// при старте; для арендаторов это не отказ.
func TestHangupWithMovedTLSPairWarnsAndAppliesTenants(t *testing.T) {
	a, b := issuePair(t, 1), issuePair(t, 2)
	p := newTLSReloadable(t, nil, a, "tenants.d/a.toml", portalFile("a"), "tenants.d/b.toml", portalFile("b"))
	p.start()
	p.write("tls/next-cert.pem", string(b.cert), "tls/next-key.pem", string(b.key),
		"config.toml", tlsMain(p.path("tls/next-cert.pem"), p.path("tls/next-key.pem")),
		"tenants.d/c.toml", portalFile("c"))
	p.remove("tls/cert.pem")
	p.remove("tls/key.pem")

	rec := p.hangup()

	require.Equalf(t, reloadApplied, rec["msg"], "смена пути не отвергает арендаторов: %v", rec)
	assert.Equalf(t, []string{"c"}, stringsOf(rec["added"]), "арендатор нового файла применён")
	moved := p.records(pairMoved)
	require.Lenf(t, moved, 1, "смена пути — предупреждение, журнал: %s", p.out.String())
	assert.Equalf(t, "WARN", moved[0]["level"], "смена пути — запись warn: %v", moved[0])
	assert.Emptyf(t, p.records(pairRefused), "смена пути — не отказ пары: %s", p.out.String())
	restart := p.records(restartRequired)
	require.Lenf(t, restart, 1, "смена слушателя — запись «нужен перезапуск», журнал: %s", p.out.String())
	assert.Containsf(t, stringsOf(restart[0]["sections"]), "listener",
		"слушатель назван среди разделов, которым нужен перезапуск")
	assert.Equalf(t, a.serial, p.serial(tlsHost, rootsOf(t, a, b)), "действует пара, прочитанная при старте")
	assert.Containsf(t, p.metric(), `bsetup_push_tls_reloads_total{result="refused"} 1`,
		"новая пара не действует — перечитывание пары не состоялось")
}

// FIFO на месте сертификата — отказ пары, а не чтение без срока: открытие
// канала на чтение ждало бы писателя, и горутина перечитывания повисла бы
// вместе со всеми следующими SIGHUP. Остаётся действующая пара.
func TestHangupWithPairReplacedByFIFOKeepsIt(t *testing.T) {
	a := issuePair(t, 1)
	p := newTLSReloadable(t, nil, a, "tenants.d/a.toml", portalFile("a"))
	p.start()
	cert := p.path("tls/cert.pem")
	p.remove("tls/cert.pem")
	require.NoErrorf(t, syscall.Mkfifo(cert, 0o600), "FIFO на месте сертификата")
	t.Cleanup(func() { // будит горутину перечитывания, если она всё же открыла канал
		if f, err := os.OpenFile(cert, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = f.Close()
		}
	})

	rec := p.hangup()

	require.Equalf(t, reloadApplied, rec["msg"], "пара не отвергает арендаторов: %v", rec)
	refused := p.records(pairRefused)
	require.Lenf(t, refused, 1, "FIFO — отказ пары, журнал: %s", p.out.String())
	assert.Containsf(t, refused[0]["error"], "не обычный файл", "отказ называет причину: %v", refused[0])
	assert.Equalf(t, a.serial, p.serial(tlsHost, rootsOf(t, a)), "действует прежняя пара")
}

// Путь пары изменён, а файл по старому пути на месте: перечитывается пара по
// пути, с которым запущен процесс, и это не отказ.
func TestHangupWithMovedTLSPairRereadsOldPath(t *testing.T) {
	a, b, c := issuePair(t, 1), issuePair(t, 2), issuePair(t, 3)
	p := newTLSReloadable(t, nil, a, "tenants.d/a.toml", portalFile("a"))
	p.start()
	p.writePair(c)
	p.write("tls/next-cert.pem", string(b.cert), "tls/next-key.pem", string(b.key),
		"config.toml", tlsMain(p.path("tls/next-cert.pem"), p.path("tls/next-key.pem")))

	rec := p.hangup()

	require.Equalf(t, reloadApplied, rec["msg"], "перечитывание обязано примениться: %v", rec)
	assert.Equalf(t, c.serial, p.serial(tlsHost, rootsOf(t, a, b, c)), "действует пара по прежнему пути")
	assert.Emptyf(t, p.records(pairMoved), "прежний путь читается — предупреждать не о чем: %s", p.out.String())
}

// Рукопожатия идут, пока горутина перечитывания подменяет пару: указатель на
// пару атомарный, и под -race ни рукопожатие, ни подмена гонки не видят;
// каждое рукопожатие проходит и получает одну из пар целиком, а каждую
// подмену видит хотя бы одно рукопожатие после неё.
func TestTLSPairSwapRacesHandshakes(t *testing.T) {
	a, b := issuePair(t, 1), issuePair(t, 2)
	roots := rootsOf(t, a, b)
	p := newTLSReloadable(t, nil, a, "tenants.d/a.toml", portalFile("a"))
	p.start()
	sub := routeAddress(t, p.out, config.RouteSub)

	ctx, stop := context.WithCancel(t.Context())
	var shakers sync.WaitGroup
	var sawA, sawB atomic.Int64
	seen := make([]map[string]int, 4)
	failed := make([]error, len(seen))
	for i := range seen {
		seen[i] = map[string]int{}
		shakers.Go(func() {
			for ctx.Err() == nil {
				state, err := tryHandshake(ctx, sub, tlsHost, roots)
				if err != nil {
					if ctx.Err() == nil {
						failed[i] = err
					}
					return
				}
				serial := serialOf(state.PeerCertificates[0])
				seen[i][serial]++
				switch serial {
				case a.serial:
					sawA.Add(1)
				case b.serial:
					sawB.Add(1)
				}
			}
		})
	}
	const swaps = 6
	for i := range swaps {
		next, saw := b, &sawB
		if i%2 == 1 {
			next, saw = a, &sawA
		}
		before := saw.Load()
		p.writePair(next)
		p.hangup()
		require.Eventuallyf(t, func() bool { return saw.Load() > before }, 3*time.Second, time.Millisecond,
			"подмену %d видит рукопожатие после неё: пара %s", i, next.serial)
	}
	stop()
	shakers.Wait()

	for i, err := range failed {
		require.NoErrorf(t, err, "рукопожатие %d обязано проходить и во время подмены", i)
	}
	total := 0
	for _, counts := range seen {
		for serial, n := range counts {
			assert.Containsf(t, []string{a.serial, b.serial}, serial, "предъявлена одна из пар целиком")
			total += n
		}
	}
	assert.Positivef(t, total, "рукопожатия шли во время подмены")
	assert.Positivef(t, sawB.Load(), "новую пару %s видели рукопожатия", b.serial)
	assert.Containsf(t, p.metric(), fmt.Sprintf(`bsetup_push_tls_reloads_total{result="applied"} %d`, swaps),
		"каждая подмена считается")
}

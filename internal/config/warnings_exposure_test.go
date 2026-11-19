package config

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Предупреждения открытости (NFR-35): сочетания, которые работают, но
// открывают процесс шире, чем эксплуатант, вероятно, задумал. Старт они не
// блокируют.

// storeOnly — основной файл без арендаторов и слушателей.
const storeOnly = "[store]\ndsn = \"/tmp/s.db\"\n"

// listenerAt — [[listener]] на address с маршрутами routes ("\"sub\"" и т. п.).
func listenerAt(address, routes string) string {
	return "[[listener]]\naddress = \"" + address + "\"\nroutes = [" + routes + "]\n"
}

// withTLS — секция TLS последнего [[listener]].
func withTLS(cert, key string) string {
	return "[listener.tls]\ncert_file = \"" + cert + "\"\nkey_file = \"" + key + "\"\n"
}

// basicPortal — basic-арендатор с hosts <id>.example и секретом публикации.
func basicPortal(id, secret string) string {
	return undeclaredPortal(id) + "publish_auth = \"basic\"\npublish_secret = \"" + secret + "\"\n"
}

// twoBasic — два basic-арендатора: сценарий изолированных порталов на одной
// машине.
var twoBasic = basicPortal("portal-a", secretA) + basicPortal("portal-b", secretB)

// warningsOf — предупреждения конфигурации src, которая обязана приниматься.
func warningsOf(t *testing.T, src string) []string {
	t.Helper()
	_, warnings, err := Parse([]byte(src), noEnv)
	require.NoErrorf(t, err, "предупреждение старт не блокирует: %v", err)
	return warnings
}

// Подписка с TLS — прямой выход к браузерам без прокси: без предела
// соединений адреса и без ограничителя частоты подписки один адрес займёт
// процесс. Предупреждение называет, что выключено, и что предел соединений до
// рукопожатия ставит файрвол, а не процесс.
func TestTLSSubscriptionWithoutLimitsIsWarned(t *testing.T) {
	cert, key := tlsPair(t)
	tlsSub := listenerAt("0.0.0.0:8443", `"sub"`) + withTLS(cert, key)
	const addrOff, rateOff = "limits.max_connections_per_addr = 0", "выключенном ограничителе частоты подписки"
	cases := map[string]struct {
		src  string
		want []string // пусто — предупреждения нет
	}{
		"пределов нет":       {src: tlsSub, want: []string{addrOff, rateOff}},
		"есть предел адреса": {src: tlsSub + "[limits]\nmax_connections_per_addr = 20\n", want: []string{rateOff}},
		"частота без порога sub": {
			src:  tlsSub + "[limits]\nmax_connections_per_addr = 20\nrate_limit_enabled = true\nrate_limit_pub_rps = 5\n",
			want: []string{rateOff},
		},
		"есть частота подписки": {
			src:  tlsSub + "[limits]\nrate_limit_enabled = true\nrate_limit_sub_rps = 5\n",
			want: []string{addrOff},
		},
		"оба предела": {
			src: tlsSub + "[limits]\nmax_connections_per_addr = 20\nrate_limit_enabled = true\nrate_limit_sub_rps = 5\n",
		},
		"подписка без TLS": {src: listenerAt("0.0.0.0:8080", `"sub"`)},
		"TLS без подписки": {src: listenerAt("127.0.0.1:9443", `"pub"`) + withTLS(cert, key)},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			warnings := warningsOf(t, storeOnly+oneTenant+c.src)

			const prefix = "listener[0]: sub на 0.0.0.0:8443 с TLS при "
			if len(c.want) == 0 {
				assert.Falsef(t, hasWarning(warnings, "с TLS при "), "%s: предупреждать не о чем: %q", name, warnings)
				return
			}
			require.Truef(t, hasWarning(warnings, prefix), "%s: ожидалось предупреждение, получено: %q", name, warnings)
			for _, w := range warnings {
				if !strings.Contains(w, prefix) {
					continue
				}
				for _, part := range []string{addrOff, rateOff} {
					assert.Equalf(t, slices.Contains(c.want, part), strings.Contains(w, part), "%s: %q в тексте: %q", name, part, w)
				}
				assert.Containsf(t, w, "nftables ct count", "%s: текст называет предел до рукопожатия файрволом: %q", name, w)
			}
		})
	}
}

// Слушатель pub не на loopback без ограничителя частоты публикации даёт
// предупреждение: любой, кто достаёт до порта, без предела заставляет читать
// тела до max_payload. Ограничитель считается заданным при rate_limit_enabled
// и ненулевом rate_limit_pub_rps. Loopback — любой адрес 127.0.0.0/8, ::1 и
// имя localhost; другие имена хостов не разрешаются и loopback не считаются.
func TestPublicationOffLoopbackWithoutRateLimitIsWarned(t *testing.T) {
	const want = "не на loopback при выключенном ограничителе частоты публикации"
	cases := map[string]struct {
		address, limits string
		warned          bool
	}{
		"внутренний адрес": {address: "10.0.0.5:9010", warned: true},
		"wildcard":         {address: "0.0.0.0:9010", warned: true},
		"имя хоста":        {address: "push.internal:9010", warned: true},
		"частота без порога pub": {
			address: "10.0.0.5:9010",
			limits:  "rate_limit_enabled = true\nrate_limit_sub_rps = 5\n",
			warned:  true,
		},
		"частота публикации задана": {
			address: "10.0.0.5:9010",
			limits:  "rate_limit_enabled = true\nrate_limit_pub_rps = 50\n",
		},
		"127.0.0.1": {address: "127.0.0.1:9010"},
		"127.0.0.2": {address: "127.0.0.2:9010"},
		"::1":       {address: "[::1]:9010"},
		"localhost": {address: "localhost:9010"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			warnings := warningsOf(t, storeOnly+oneTenant+listenerAt(c.address, `"pub"`)+"[limits]\n"+c.limits)

			assert.Equalf(t, c.warned, hasWarning(warnings, "listener[0]: pub на "+c.address+" "+want),
				"%s: предупреждения: %q", name, warnings)
		})
	}
}

// Доверенный pub на адресе, открытом всем сетям, защищает только сетевая
// изоляция лишь у network-арендатора (NFR-21), в том числе единственного без
// способа. basic-арендатор доказывает право паролем, облачный подписью, и о
// них предупреждать нечего. Арендаторов таблицы валидатор не видит, поэтому
// при tenants.source ≠ "config" предупреждение приходит всегда, кроме
// облачного режима. Отключённого network-арендатора публикация не достигает.
func TestTrustedRoutesOnWildcardAreWarned(t *testing.T) {
	const networkCause, tableCause = "— network, без пароля", "арендаторов таблицы (tenants.source = "
	cases := map[string]struct {
		tenants, address, routes string
		want                     string
	}{
		"pub на 0.0.0.0": {tenants: oneTenant, address: "0.0.0.0:9010", routes: `"pub"`, want: networkCause},
		"pub на [::]":    {tenants: oneTenant, address: "[::]:9010", routes: `"rest","pub"`, want: networkCause},
		"pub без хоста":  {tenants: oneTenant, address: ":9010", routes: `"pub"`, want: networkCause},
		"network рядом": {
			tenants: portal("portal-n") + basicPortal("portal-b", secretB),
			address: "0.0.0.0:9010",
			routes:  `"pub"`,
			want:    networkCause,
		},
		"одни basic": {tenants: twoBasic, address: "0.0.0.0:9010", routes: `"pub"`},
		"network отключён": {
			tenants: portal("portal-n") + "enabled = false\n" + basicPortal("portal-b", secretB),
			address: "0.0.0.0:9010",
			routes:  `"pub"`,
		},
		"basic и таблица": {
			tenants: "[tenants]\nsource = \"both\"\ndsn = \"t.db\"\n" + twoBasic,
			address: "0.0.0.0:9010",
			routes:  `"pub"`,
			want:    tableCause + `"both")`,
		},
		"только таблица": {
			tenants: "[tenants]\nsource = \"sql\"\ndsn = \"t.db\"\n",
			address: "0.0.0.0:9010",
			routes:  `"pub"`,
			want:    tableCause + `"sql")`,
		},
		"облачный режим":     {tenants: cloudTenantsOnly, address: "0.0.0.0:9010", routes: `"pub"`},
		"sub и rest":         {tenants: oneTenant, address: "0.0.0.0:8080", routes: `"sub","rest"`},
		"pub на loopback":    {tenants: oneTenant, address: "127.0.0.1:9010", routes: `"pub","rest"`},
		"pub на адресе сети": {tenants: oneTenant, address: "10.0.0.5:9010", routes: `"pub","rest"`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			warnings := warningsOf(t, storeOnly+c.tenants+listenerAt(c.address, c.routes))

			prefix := "listener[0]: маршрут pub на " + c.address + " открыт всем сетям — "
			if c.want == "" {
				assert.Falsef(t, hasWarning(warnings, "открыт всем сетям"), "%s: предупреждать не о чем: %q", name, warnings)
				return
			}
			require.Truef(t, hasWarning(warnings, prefix), "%s: ожидалось %q, получено: %q", name, prefix, warnings)
			assert.Truef(t, hasWarning(warnings, c.want), "%s: причина %q, получено: %q", name, c.want, warnings)
		})
	}
}

// cloudTenantsOnly — облачный режим с одним облачным арендатором, без
// [store]: его даёт storeOnly.
const cloudTenantsOnly = "[server]\ncloud_mode = true\n" +
	"[[tenant]]\nid = \"default\"\nkey = \"" + key32 + "\"\nclient_id = \"" + cloudClientA + "\"\n"

// При двух и более basic-арендаторах на одной машине слушатель loopback на
// непривилегированном порту в окне перезапуска займёт сосед и получит пароли
// Basic, события и подписанные CHANNEL_ID (ADR-0075, остаточный риск). Порт
// ниже 1024 соседу не достаётся. Отключённый basic-арендатор считается: его
// портал на машине остаётся. Совет в предупреждении называет дроп-ин с
// CAP_NET_BIND_SERVICE.
func TestUnprivilegedLoopbackPortsWithSeveralBasicTenantsAreWarned(t *testing.T) {
	const want = "порт loopback от 1024 при двух и более basic-арендаторах"
	pair := listenerAt("127.0.0.1:8080", `"sub"`) + listenerAt("127.0.0.1:9010", `"pub","rest"`)
	cases := map[string]struct {
		src    string
		warned []string
	}{
		"два basic": {
			src:    twoBasic + pair,
			warned: []string{"listener[0]: 127.0.0.1:8080", "listener[1]: 127.0.0.1:9010"},
		},
		"один basic отключён": {
			src:    twoBasic + "enabled = false\n" + pair,
			warned: []string{"listener[0]: 127.0.0.1:8080", "listener[1]: 127.0.0.1:9010"},
		},
		"localhost": {
			src:    twoBasic + listenerAt("localhost:9010", `"pub"`),
			warned: []string{"listener[0]: localhost:9010"},
		},
		"порты ниже 1024": {
			src: twoBasic + listenerAt("127.0.0.1:80", `"sub"`) + listenerAt("127.0.0.1:1023", `"pub"`),
		},
		"порт 1024": {
			src:    twoBasic + listenerAt("127.0.0.1:1024", `"pub"`),
			warned: []string{"listener[0]: 127.0.0.1:1024"},
		},
		"не loopback": {
			src: twoBasic + listenerAt(
				"10.0.0.5:9010",
				`"pub"`,
			) + "[limits]\nrate_limit_enabled = true\nrate_limit_pub_rps = 50\n",
		},
		"basic и network":        {src: portal("portal-n") + basicPortal("portal-b", secretB) + pair},
		"basic при source = sql": {src: "[tenants]\nsource = \"sql\"\ndsn = \"t.db\"\n" + twoBasic + pair},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			warnings := warningsOf(t, storeOnly+c.src)

			var got []string
			for _, w := range warnings {
				if strings.Contains(w, want) {
					listener, _, _ := strings.Cut(w, " — ")
					got = append(got, listener)
				}
			}
			assert.Equalf(t, c.warned, got, "%s: предупреждены слушатели: %q", name, warnings)
			for _, w := range warnings {
				if strings.Contains(w, want) {
					assert.Containsf(t, w, "CAP_NET_BIND_SERVICE", "%s: совет называет дроп-ин: %q", name, w)
				}
			}
		})
	}
}

// Служебный слушатель с профилировщиком, открытым loopback, при двух и более
// basic-арендаторах отдаёт дампы кучи и стеков любому локальному
// пользователю — соседнему порталу тоже (ADR-0075, остаточный риск).
func TestPprofOpenToLoopbackWithSeveralBasicTenantsIsWarned(t *testing.T) {
	const want = "observability.pprof_allow пускает loopback при двух и более basic-арендаторах"
	cases := map[string]struct {
		src    string
		warned bool
	}{
		"умолчание pprof_allow": {src: twoBasic + "[observability]\npprof_enabled = true\n", warned: true},
		"вся сеть": {
			src:    twoBasic + "[observability]\npprof_enabled = true\npprof_allow = [\"0.0.0.0/0\"]\n",
			warned: true,
		},
		"только ::1": {
			src:    twoBasic + "[observability]\npprof_enabled = true\npprof_allow = [\"::1/128\"]\n",
			warned: true,
		},
		"сеть без loopback": {src: twoBasic + "[observability]\npprof_enabled = true\npprof_allow = [\"10.0.0.0/8\"]\n"},
		"pprof выключен":    {src: twoBasic},
		"один basic": {
			src: portal("portal-n") + basicPortal("portal-b", secretB) + "[observability]\npprof_enabled = true\n",
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			warnings := warningsOf(t, storeOnly+c.src)

			assert.Equalf(t, c.warned, hasWarning(warnings, want), "%s: предупреждения: %q", name, warnings)
		})
	}
}

// tlsPairFor выписывает самоподписанный сертификат на имена names и кладёт его
// парой файлов.
func tlsPairFor(t *testing.T, names ...string) (certFile, keyFile string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoErrorf(t, err, "ключ сертификата обязан порождаться")
	template := x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: names[0]},
		DNSNames:     names,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	require.NoErrorf(t, err, "сертификат обязан выписываться")
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoErrorf(t, err, "приватный ключ обязан кодироваться")

	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	require.NoError(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600))
	return certFile, keyFile
}

// Слушатель отдаёт один сертификат (ADR-0077): имя из hosts облачного
// арендатора, которого сертификат TLS-слушателя sub не покрывает, браузер
// портала отвергнет на рукопожатии. Порт в hosts на имя не влияет; wildcard
// сертификата покрывает поддомен. В обычном режиме hosts — имена за nginx, и
// предупреждения нет; слушатель без sub браузерам не отвечает.
func TestCertificateNotCoveringCloudTenantHostIsWarned(t *testing.T) {
	cert, key := tlsPairFor(t, "push.example", "*.portals.example")
	tenants := "[[tenant]]\nid = \"b\"\nkey = \"" + key32 + "-b\"\nclient_id = \"" + cloudClientB + "\"\n" +
		"hosts = [\"push.example\", \"b.portals.example:8443\", \"other.example\"]\n"
	cloudListener := listenerAt("0.0.0.0:8443", `"sub"`) + withTLS(cert, key)

	warnings := warningsOf(t, cloudMain+tenants+cloudListener)

	want := `listener[0]: арендатор "b": хост "other.example" не покрыт сертификатом ` + cert
	assert.Truef(t, hasWarning(warnings, want), "ожидалось %q, получено: %q", want, warnings)
	for _, covered := range []string{`"push.example"`, `"b.portals.example:8443"`} {
		assert.Falsef(t, hasWarning(warnings, "хост "+covered+" не покрыт"), "%s покрыт сертификатом: %q", covered, warnings)
	}

	normal := storeOnly + "[[tenant]]\nid = \"b\"\nkey = \"" + key32 + "\"\nhosts = [\"other.example\"]\n" + cloudListener
	assert.Falsef(t, hasWarning(warningsOf(t, normal), "не покрыт сертификатом"), "обычный режим: hosts — имена за nginx")
	pubOnly := cloudMain + tenants + listenerAt("0.0.0.0:8443", `"pub"`) + withTLS(cert, key)
	assert.Falsef(
		t,
		hasWarning(warningsOf(t, pubOnly), "не покрыт сертификатом"),
		"слушатель без sub браузерам не отвечает",
	)
}

// Облачный портал строит адреса от корня — https://<shared_server_address>/pub/
// (ADR-0076): явный путь не от корня без nginx, переписывающего пути, портал
// не найдёт. Путь, равный корневому умолчанию, и обычный режим — не повод.
func TestCloudPathsNotAtRootAreWarned(t *testing.T) {
	cases := map[string]struct {
		src  string
		want []string
	}{
		"пути по умолчанию":  {src: cloudMain},
		"корневой путь явно": {src: cloudMain + "[paths]\nsub = \"/sub/\"\n"},
		"pub не от корня": {
			src:  cloudMain + "[paths]\npub = \"/push/pub/\"\n",
			want: []string{`paths.pub = "/push/pub/" в облачном режиме`},
		},
		"обычный режим": {src: storeOnly + oneTenant + "[paths]\npub = \"/push/pub/\"\n"},
		"subws и rest не от корня": {
			src:  cloudMain + "[paths]\nsubws = \"/bitrix/subws/\"\nrest = \"/bitrix/rest/\"\n",
			want: []string{`paths.subws = "/bitrix/subws/" в облачном режиме`, `paths.rest = "/bitrix/rest/" в облачном режиме`},
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			warnings := warningsOf(t, c.src)

			var got []string
			for _, w := range warnings {
				if path, _, ok := strings.Cut(w, ": портал строит адреса от корня"); ok {
					got = append(got, path)
				}
			}
			assert.Equalf(t, c.want, got, "%s: предупреждения: %q", name, warnings)
		})
	}
}

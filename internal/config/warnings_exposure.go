package config

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
)

// Предупреждения открытости (NFR-35): сочетания, которые работают, но
// открывают процесс шире, чем эксплуатант, вероятно, задумал, — прямой
// выход к браузерам без пределов, публикация вне loopback без ограничителя
// частоты, непривилегированные порты и профилировщик рядом с соседними
// порталами, сертификат не на все имена, пути облачного режима не от корня.
// Отказом это не сделано: каждое сочетание законно в своей топологии —
// за файрволом, в закрытой сети, за nginx, переписывающим пути.

func (c Config) exposureWarnings(add reporter) {
	c.tlsSubscriptionWithoutLimits(add)
	c.publicationWithoutRateLimit(add)
	c.trustedRoutesOnWildcard(add)
	c.unprivilegedLoopbackPorts(add)
	c.pprofOpenToNeighbours(add)
	c.certificateMissesHosts(add)
	c.cloudPathsNotAtRoot(add)
}

// tlsSubscriptionWithoutLimits — sub с TLS: браузеры подключаются напрямую,
// без прокси, и без предела соединений адреса и ограничителя частоты
// подписки один адрес займёт процесс. Соединений до рукопожатия сервер не
// ограничивает вовсе — их предел ставит файрвол (ADR-0077).
func (c Config) tlsSubscriptionWithoutLimits(add reporter) {
	var off, fix []string
	if c.Limits.MaxConnectionsPerAddr == 0 {
		off, fix = append(off, "limits.max_connections_per_addr = 0"), append(fix, "limits.max_connections_per_addr")
	}
	if !c.Limits.RateLimitEnabled || c.Limits.RateLimitSubRPS <= 0 {
		off = append(off, "выключенном ограничителе частоты подписки (limits.rate_limit_enabled = false или "+
			"limits.rate_limit_sub_rps = 0)")
		fix = append(fix, "limits.rate_limit_enabled с limits.rate_limit_sub_rps")
	}
	if len(off) == 0 {
		return
	}
	for i, l := range c.Listeners {
		if !slices.Contains(l.Routes, RouteSub) || l.TLS.CertFile == "" || l.TLS.KeyFile == "" {
			continue
		}
		add("listener[%d]: sub на %s с TLS при %s: браузеры подключаются напрямую, без прокси, и один адрес "+
			"займёт места соединений и частоту запросов процесса — задайте %s; соединений до рукопожатия TLS сервер "+
			"не ограничивает вовсе — их предел с адреса ставит файрвол (nftables ct count) (NFR-35, ADR-0077)",
			i, l.Address, strings.Join(off, " и "), strings.Join(fix, " и "))
	}
}

// publicationWithoutRateLimit — pub не на loopback без ограничителя частоты
// публикации: любой, кто достаёт до порта, без предела заставляет сервер
// читать тела до max_payload арендатора, а неверная подпись тела облачного
// режима тратит корзину, только если она есть (ADR-0076). Порог —
// общей секции [limits]: арендаторы таблицы наследуют её.
func (c Config) publicationWithoutRateLimit(add reporter) {
	if c.Limits.RateLimitEnabled && c.Limits.RateLimitPubRPS > 0 {
		return
	}
	for i, l := range c.Listeners {
		if !slices.Contains(l.Routes, RoutePub) {
			continue
		}
		if ep, err := parseEndpoint(l.Address); err != nil || ep.loopback() {
			continue
		}
		add("listener[%d]: pub на %s не на loopback при выключенном ограничителе частоты публикации "+
			"(limits.rate_limit_enabled = false или limits.rate_limit_pub_rps = 0): любой, кто достаёт до порта, без "+
			"предела заставляет сервер читать тела до max_payload арендатора — включите limits.rate_limit_enabled с "+
			"limits.rate_limit_pub_rps (NFR-35)", i, l.Address)
	}
}

// trustedRoutesOnWildcard предупреждает о доверенном pub на адресе, открытом
// всем сетям, когда публикацию защищает только сеть (NFR-21): у
// network-арендатора — в том числе единственного без способа — и у
// арендаторов таблицы, которых валидатор не видит. basic-арендатор
// доказывает право паролем, облачный — подписью: в облачном режиме правило
// неприменимо. Отказом это не сделано: в контейнере и в топологии bitrix-env
// с WS_HOST слушать шире loopback законно, если сеть закрыта снаружи
// (docs/deployment.md §3.2).
func (c Config) trustedRoutesOnWildcard(add reporter) {
	cause := c.networkPublication()
	if cause == "" {
		return
	}
	for i, l := range c.Listeners {
		ep, err := parseEndpoint(l.Address)
		if err != nil || !ep.wildcard || !slices.Contains(l.Routes, RoutePub) {
			continue
		}
		add("listener[%d]: маршрут %s на %s открыт всем сетям — публикацию защищает только сетевая изоляция: %s; "+
			"закройте порт снаружи, слушайте внутренний адрес или объявите арендаторам publish_auth = \"basic\" "+
			"(NFR-21, NFR-35)", i, RoutePub, l.Address, cause)
	}
}

// networkPublication — почему публикацию защищает только сеть: включённый
// network-арендатор файлов или арендаторы таблицы; пусто — не защищает
// только сеть.
func (c Config) networkPublication() string {
	if c.Server.CloudMode {
		return ""
	}
	if c.Tenants.Source != TenantSourceSQL {
		for _, t := range c.TenantList {
			// Единственный арендатор без способа — network (ADR-0075); при
			// двух и более без способа — отказ, и предупреждать о нём незачем.
			network := t.PublishAuth == PublishAuthNetwork || t.PublishAuth == "" && len(c.TenantList) == 1
			if t.Enabled && network {
				return tenantRef(t) + " — network, без пароля"
			}
		}
	}
	if c.Tenants.Source != TenantSourceConfig {
		return fmt.Sprintf("арендаторов таблицы (tenants.source = %q) валидатор не видит", c.Tenants.Source)
	}
	return ""
}

// basicTenants — сколько basic-арендаторов объявлено в действующих файлах,
// отключённых тоже: их портал на машине остаётся. Таблицу валидатор не
// видит.
func (c Config) basicTenants() int {
	if c.Server.CloudMode || c.Tenants.Source == TenantSourceSQL {
		return 0
	}
	n := 0
	for _, t := range c.TenantList {
		if t.PublishAuth == PublishAuthBasic {
			n++
		}
	}
	return n
}

// unprivilegedLoopbackPorts — слушатель loopback на порту от 1024 при двух и
// более basic-арендаторах: в окне перезапуска порт займёт сосед и получит
// пароли Basic, события и подписанные CHANNEL_ID. Порт ниже 1024 без
// CAP_NET_BIND_SERVICE соседу не достаётся (ADR-0075, ADR-0077).
func (c Config) unprivilegedLoopbackPorts(add reporter) {
	if c.basicTenants() < 2 {
		return
	}
	for i, l := range c.Listeners {
		ep, err := parseEndpoint(l.Address)
		if err != nil || !ep.loopback() || ep.port < 1024 {
			continue
		}
		add("listener[%d]: %s — порт loopback от 1024 при двух и более basic-арендаторах: в окне перезапуска "+
			"соседний пользователь займёт порт и получит пароли Basic, события и подписанные CHANNEL_ID — слушайте "+
			"порт ниже 1024 с дроп-ином CAP_NET_BIND_SERVICE (deployment.md §2.3, ADR-0077), а в path_to_publish "+
			"пишите литерал 127.0.0.1 (NFR-35, ADR-0075)", i, l.Address)
	}
}

// pprofOpenToNeighbours — профилировщик, открытый loopback, при двух и более
// basic-арендаторах: дампы кучи и стеков процесса получит любой локальный
// пользователь, соседний портал тоже (ADR-0075). Сеть — та же, что у
// служебного слушателя: netip.Prefix (transport.NewAllowlist).
func (c Config) pprofOpenToNeighbours(add reporter) {
	o := c.Observability
	if !o.PprofEnabled || o.Address == "" || c.basicTenants() < 2 {
		return
	}
	loopback4 := netip.MustParsePrefix("127.0.0.0/8")
	for _, s := range o.PprofAllow {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			continue // неразбираемую сеть отвергло своё правило
		}
		if p = p.Masked(); p.Overlaps(loopback4) || p.Contains(netip.IPv6Loopback()) {
			add("observability.pprof_enabled = true, а observability.pprof_allow пускает loopback при двух и более " +
				"basic-арендаторах: дампы кучи и стеков процесса получит любой локальный пользователь, в том числе " +
				"пул php-fpm соседнего портала — выключите профилировщик или закройте observability.address " +
				"правилом nftables meta skuid (NFR-35, ADR-0075)")
			return
		}
	}
}

// certificateMissesHosts — имя из hosts облачного арендатора, которого
// сертификат TLS-слушателя sub не покрывает: браузер портала с этим именем
// отвергнет рукопожатие. Слушатель отдаёт один сертификат, выбора по SNI нет
// (ADR-0077). В обычном режиме hosts — имена за nginx, сертификат которых
// сервер не знает. Пару, которая не загружается, отвергло своё правило.
func (c Config) certificateMissesHosts(add reporter) {
	if !c.Server.CloudMode || c.Tenants.Source == TenantSourceSQL {
		return
	}
	for i, l := range c.Listeners {
		if !slices.Contains(l.Routes, RouteSub) || l.TLS.CertFile == "" || l.TLS.KeyFile == "" {
			continue
		}
		leaf, err := leafOf(l.TLS)
		if err != nil {
			continue
		}
		for _, t := range c.TenantList {
			for _, h := range t.Hosts {
				if t.Enabled && leaf.VerifyHostname(hostOnly(h)) != nil {
					add("listener[%d]: %s: хост %q не покрыт сертификатом %s — браузер портала с этим именем "+
						"отвергнет рукопожатие TLS; слушатель отдаёт один сертификат — выпустите его на все имена "+
						"(wildcard или список имён) или вынесите портал на свой слушатель (NFR-35, ADR-0077)",
						i, tenantRef(t), h, l.TLS.CertFile)
				}
			}
		}
	}
}

// leafOf — сертификат пары TLS, которым слушатель отвечает.
func leafOf(t TLS) (*x509.Certificate, error) {
	pair, err := tls.LoadX509KeyPair(t.CertFile, t.KeyFile)
	if err != nil {
		return nil, err
	}
	if pair.Leaf != nil {
		return pair.Leaf, nil
	}
	return x509.ParseCertificate(pair.Certificate[0])
}

// hostOnly — имя из записи hosts без порта: Host запроса несёт порт, если он
// нестандартный, а сертификат выдан имени.
func hostOnly(h string) string {
	if host, _, err := net.SplitHostPort(h); err == nil {
		return host
	}
	return h
}

// cloudPathsNotAtRoot — явный путь облачного режима не от корня: портал
// строит адреса строкой от корня — https://<shared_server_address>/pub/ — и
// без nginx, переписывающего пути, их не найдёт (ADR-0076).
func (c Config) cloudPathsNotAtRoot(add reporter) {
	if !c.Server.CloudMode {
		return
	}
	for _, p := range []struct{ key, path, root string }{
		{"sub", c.Paths.Sub, cloudPaths.Sub},
		{"subws", c.Paths.SubWS, cloudPaths.SubWS},
		{"pub", c.Paths.Pub, cloudPaths.Pub},
		{"rest", c.Paths.Rest, cloudPaths.Rest},
	} {
		if p.path != p.root {
			add("paths.%s = %q в облачном режиме: портал строит адреса от корня — https://<shared_server_address>%s — "+
				"и без nginx, переписывающего пути, его запросы получат 404 (NFR-35, ADR-0076)", p.key, p.path, p.root)
		}
	}
}

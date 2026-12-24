package config

import (
	"crypto/x509"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
)

func (c Config) exposureWarnings(add reporter) {
	c.tlsSubscriptionWithoutLimits(add)
	c.publicationWithoutRateLimit(add)
	c.trustedRoutesOnWildcard(add)
	c.unprivilegedLoopbackPorts(add)
	c.pprofOpenToNeighbours(add)
	c.certificateMissesHosts(add)
	c.cloudPathsNotAtRoot(add)
}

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

func (c Config) networkPublication() string {
	if c.Server.CloudMode {
		return ""
	}
	if c.Tenants.Source != TenantSourceSQL {
		for _, t := range c.TenantList {
			// Единственный арендатор без publish_auth считается network (ADR-0075).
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

// Отключённый арендатор тоже учитывается: его портал остаётся на машине.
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
			"порт ниже 1024 с дроп-ином CAP_NET_BIND_SERVICE (site/content/docs/deployment/systemd.md, ADR-0077), а в path_to_publish "+
			"пишите литерал 127.0.0.1 (NFR-35, ADR-0075)", i, l.Address)
	}
}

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

// В обычном режиме сертификаты hosts находятся за nginx и процессу неизвестны.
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

func leafOf(t TLS) (*x509.Certificate, error) {
	pair, err := LoadPair(t)
	if err != nil {
		return nil, err
	}
	return pair.Leaf, nil
}

func hostOnly(h string) string {
	if host, _, err := net.SplitHostPort(h); err == nil {
		return host
	}
	return h
}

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

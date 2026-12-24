package config

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

const maxPayloadCeiling = 16 << 20

const MaxChannelsPerListCeiling = 1000

const MinOnlineTTL = 40 * time.Second

const maxBufferCeiling = 1 << 30

var instanceSuffixGrammar = regexp.MustCompile(`^[A-Za-z0-9._-]{0,32}$`)

func (c Config) checkServer(add reporter) {
	s := c.Server
	if !instanceSuffixGrammar.MatchString(s.InstanceSuffix) {
		add("server.instance_suffix = %q: допустимы латинские буквы, цифры, «.», «_» и «-», не длиннее 32 символов — "+
			"суффикс входит в uid процесса (ADR-0019)", s.InstanceSuffix)
	}
	positive(add, "server.read_header_timeout", s.ReadHeaderTimeout)
	positive(add, "server.idle_timeout", s.IdleTimeout)
	positive(add, "server.shutdown_timeout", s.ShutdownTimeout)
	if s.ShutdownDelay < 0 {
		add("server.shutdown_delay = %s: пауза не бывает отрицательной", s.ShutdownDelay)
	}
	if s.MaxHeaderBytes <= 0 {
		add("server.max_header_bytes = %d: предел заголовков обязан быть больше нуля", s.MaxHeaderBytes)
	}
	positive(add, "server.read_body_timeout", s.ReadBodyTimeout)
	c.checkWriterBuffer(add)
	// time.NewTicker паникует при неположительном периоде.
	if c.Tenants.Source != TenantSourceConfig && c.Tenants.ReloadInterval <= 0 {
		add("tenants.reload_interval = %s при tenants.source = %q: период опроса таблицы арендаторов обязан быть больше нуля",
			c.Tenants.ReloadInterval, c.Tenants.Source)
	}
}

func (c Config) checkWriterBuffer(add reporter) {
	size := c.Server.MaxBufferBytes
	switch {
	case size <= 0:
		add(
			"server.max_buffer_bytes = %d: предел буфера писателя обязан быть больше нуля — ноль не означает «без предела»",
			size,
		)
		return
	case size > maxBufferCeiling:
		add("server.max_buffer_bytes = %d больше потолка %d (1 ГиБ на соединение)", size, maxBufferCeiling)
		return
	}
	if c.Limits.MaxPayload > size {
		add("server.max_buffer_bytes = %d меньше limits.max_payload = %d: сообщения крупнее буфера "+
			"проходили бы только в пустой буфер, по одному", size, c.Limits.MaxPayload)
	}
	for _, t := range c.TenantList {
		if t.Limits.MaxPayload > size && t.Limits.MaxPayload != c.Limits.MaxPayload {
			add("%s: limits.max_payload = %d больше server.max_buffer_bytes = %d: сообщения крупнее "+
				"буфера проходили бы только в пустой буфер, по одному", tenantRef(t), t.Limits.MaxPayload, size)
		}
	}
}

// Унаследованное нарушение не повторяется; собственное сообщается всегда.
func (c Config) checkLimits(add reporter) {
	global := limitProblems("limits", c.Limits)
	inherited := map[string]bool{}
	for _, p := range global {
		add("%s", p)
		inherited[strings.TrimPrefix(p, "limits")] = true
	}
	for _, t := range c.TenantList {
		section := tenantRef(t) + ": limits"
		for _, p := range limitProblems(section, t.Limits) {
			rest := strings.TrimPrefix(p, section)
			if inherited[rest] && !t.ownLimits[problemKey(rest)] {
				continue
			}
			add("%s", p)
		}
	}
}

func problemKey(rest string) string {
	key, _, _ := strings.Cut(strings.TrimPrefix(rest, "."), " ")
	return key
}

func limitProblems(section string, l Limits) []string {
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	key := func(name string) string { return section + "." + name }

	switch {
	case l.MaxPayload <= 0:
		add("%s = %d: предел тела обязан быть больше нуля — ноль не означает «без предела»", key("max_payload"), l.MaxPayload)
	case l.MaxPayload > maxPayloadCeiling:
		add("%s = %d больше потолка %d (16 МиБ): сообщение такого размера не примет хранилище",
			key("max_payload"), l.MaxPayload, maxPayloadCeiling)
	}
	if l.MaxMessagesPerRequest <= 0 {
		add("%s = %d: предел обязан быть больше нуля — иначе отвергалась бы любая публикация",
			key("max_messages_per_request"), l.MaxMessagesPerRequest)
	}
	switch {
	case l.MaxChannelsPerRequest <= 0:
		add("%s = %d: предел обязан быть больше нуля — иначе отвергались бы любая публикация и подписка",
			key("max_channels_per_request"), l.MaxChannelsPerRequest)
	case l.MaxChannelsPerRequest > MaxChannelsPerListCeiling:
		add("%s = %d больше потолка %d: подписку такой длины не отметит в присутствии SQL-драйвер",
			key("max_channels_per_request"), l.MaxChannelsPerRequest, MaxChannelsPerListCeiling)
	}
	if l.MaxConnPerChannel <= 0 {
		add("%s = %d: предел обязан быть больше нуля — иначе каждое новое соединение вытесняло бы предыдущее",
			key("max_conn_per_channel"), l.MaxConnPerChannel)
	}
	if l.MaxConnections < 0 {
		add("%s = %d: предел соединений не бывает отрицательным — без предела означает 0",
			key("max_connections"), l.MaxConnections)
	}
	if l.MaxConnectionsPerAddr < 0 {
		add("%s = %d: предел соединений не бывает отрицательным — без предела означает 0",
			key("max_connections_per_addr"), l.MaxConnectionsPerAddr)
	}
	atLeastSecond(add, key("message_ttl"), l.MessageTTL)
	atLeastSecond(add, key("channel_ttl"), l.ChannelTTL)
	if l.OnlineTTL < Duration(MinOnlineTTL) {
		add("%s = %s: срок не меньше %s, ожидания long-polling — иначе метка присутствия истекала бы "+
			"посреди опроса (ADR-0079)", key("online_ttl"), l.OnlineTTL, MinOnlineTTL)
	}
	positive(add, key("online_delta"), l.OnlineDelta)
	for _, r := range []struct {
		name  string
		value int
	}{
		{"rate_limit_pub_rps", l.RateLimitPubRPS},
		{"rate_limit_pub_burst", l.RateLimitPubBurst},
		{"rate_limit_sub_rps", l.RateLimitSubRPS},
		{"rate_limit_sub_burst", l.RateLimitSubBurst},
	} {
		if r.value < 0 {
			add("%s = %d: порог частоты не бывает отрицательным", key(r.name), r.value)
		}
	}
	return problems
}

func positive(add reporter, key string, d Duration) {
	if d <= 0 {
		add("%s = %s: длительность обязана быть больше нуля", key, d)
	}
}

func atLeastSecond(add reporter, key string, d Duration) {
	if d < Duration(time.Second) {
		add("%s = %s: срок не меньше секунды — в протоколе он считается целыми секундами", key, d)
	}
}

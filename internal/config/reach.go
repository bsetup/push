package config

import (
	"fmt"
	"slices"
)

// Недостижимый арендатор не должен останавливать остальные порталы.
type ReachIssue string

const (
	// В обычном режиме clientId называет публикацию, а не браузер.
	ReachPrefixOnly ReachIssue = "prefix_only"

	ReachNoBrowser ReachIssue = "no_browser"

	ReachOpenToNeighbours ReachIssue = "open_to_neighbours"
)

func (i ReachIssue) Summary() string {
	switch i {
	case ReachPrefixOnly:
		return "без hosts: при нескольких арендаторах браузеры найдут его только по префиксу пути, иначе 4025"
	case ReachNoBrowser:
		return "без hosts недостижим для браузера: при нескольких арендаторах браузеры находят арендатора по hosts " +
			"или по префиксу пути, а id не из латинских букв префиксом не служит"
	case ReachOpenToNeighbours:
		return "с publish_auth = \"network\" рядом с basic-арендаторами: в него публикует любой, кто достаёт до " +
			"маршрута pub, в том числе соседние порталы"
	}
	return string(i)
}

func (i ReachIssue) Advice(id string) string {
	switch i {
	case ReachPrefixOnly:
		return fmt.Sprintf("задайте hosts (домен портала) или адреса подписки портала с префиксом /%s/ "+
			"(FR-64, FR-65)", id)
	case ReachNoBrowser:
		return "задайте hosts (домен портала) (FR-64)"
	case ReachOpenToNeighbours:
		return "объявите и ему publish_auth = \"basic\" с секретом публикации (FR-64, ADR-0075)"
	}
	return ""
}

type ReachWarning struct {
	Index int
	Issue ReachIssue
}

// Отключённые соседи тоже учитываются при выборе единственного арендатора.
func ReachWarnings(cloudMode bool, tenants []Tenant) []ReachWarning {
	if cloudMode || len(tenants) < 2 {
		return nil
	}
	basic := slices.ContainsFunc(tenants, func(t Tenant) bool { return t.PublishAuth == PublishAuthBasic })
	var out []ReachWarning
	for i, t := range tenants {
		if !t.Enabled {
			continue
		}
		if len(t.Hosts) == 0 {
			issue := ReachPrefixOnly
			if !prefixIDGrammar.MatchString(t.ID) {
				issue = ReachNoBrowser
			}
			out = append(out, ReachWarning{Index: i, Issue: issue})
		}
		if basic && t.PublishAuth == PublishAuthNetwork {
			out = append(out, ReachWarning{Index: i, Issue: ReachOpenToNeighbours})
		}
	}
	return out
}

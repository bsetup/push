package config

import (
	"fmt"
	"slices"
)

// Достижимость арендатора среди нескольких обычных (FR-64). Правило
// экспортировано, как правила режима публикации: валидатор применяет его к
// арендаторам файлов, а реестр — к союзу источников, в том числе к строкам
// таблицы, которых валидатор не видит. Отказом это не сделано: недостижимый
// арендатор не мешает остальным, а отказ старта или перечитывания из-за него
// оставил бы без сервера все порталы.

// ReachIssue — причина предупреждения о достижимости арендатора: часть ключа,
// по которому реестр помнит, о чём уже предупредил.
type ReachIssue string

const (
	// ReachPrefixOnly — у арендатора нет hosts: браузер назовёт его только
	// префиксом пути /<id>/ (FR-65), без префикса подписка получит 4025.
	// clientId в обычном режиме называет публикацию портала, а не браузер.
	ReachPrefixOnly ReachIssue = "prefix_only"

	// ReachNoBrowser — нет hosts, а id не из латинских букв: в пути он
	// приходит закодированным процентами и префиксом не служит (ADR-0078) —
	// браузер арендатора не назовёт ничем.
	ReachNoBrowser ReachIssue = "no_browser"

	// ReachOpenToNeighbours — network-арендатор рядом с basic: в него
	// публикует любой, кто достаёт до маршрута pub, в том числе порталы,
	// которых basic отделил друг от друга (ADR-0075).
	ReachOpenToNeighbours ReachIssue = "open_to_neighbours"
)

// Summary — суть предупреждения без имени арендатора: валидатор пишет её
// после имени, реестр — текстом записи после слова «арендатор».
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

// Advice — что сделать с арендатором id.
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

// ReachWarning — предупреждение о достижимости: номер арендатора в наборе,
// который проверялся, и причина.
type ReachWarning struct {
	Index int
	Issue ReachIssue
}

// ReachWarnings проверяет набор арендаторов процесса (весь союз источников,
// отключённых тоже) правилами FR-64. Предупреждения — только среди двух и
// более обычных арендаторов: единственному достаётся любой запрос (FR-42), а
// облачного всегда находят clientId и префикс пути (FR-61, FR-65). Сосед —
// и отключённый: единственного реестр выбирает из всего союза, а
// basic-арендатор, отключённый тоже, говорит, что порталы разделены.
// Предупреждают только включённые: отключённый не обслуживается вовсе (4036).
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

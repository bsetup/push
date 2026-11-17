package tenant

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// Selector — признаки запроса, по которым Resolve находит арендатора. Пустое
// поле — признак не предъявлен.
type Selector struct {
	// Prefix — сегмент /<id>/, срезанный маршрутизатором с пути запроса
	// (ADR-0078): id арендатора, о котором Known ответил «есть». Первый
	// признак — раньше всех остальных и раньше единственного арендатора.
	Prefix string

	// ClientID — query-параметр clientId (FR-41).
	ClientID string

	// Host — заголовок Host (FR-41); сравнивается без учёта регистра.
	Host string

	// User — логин заголовка Basic доверенного маршрута (ADR-0075): селектор
	// по id наравне с clientId, но только если в союзе есть basic-арендатор —
	// иначе не учитывается вовсе. Пустой логин — «логина нет».
	User string
}

var errNotLoaded = errors.New("реестр арендаторов не загружен: Reload не вызывался или не проходил")

// Пометки отказа ErrUnknownTenant — что его вызвало. Код у отказа тот же, 4036,
// и текст тот же: пометка оборачивает сам сентинел. Запись о потерянной
// публикации доверенного маршрута транспорт пишет о любом 4036, а пометка
// называет в ней причину (ADR-0075, п. 12; ADR-0076, п. 6) — признак, которым
// портал публикует, когда отказ вызвал он, а не всякий раз, как запрос его
// предъявил: логин, который реестр не учёл, отказа не вызывал.
var (
	// ErrRefusedByLogin — логин Basic, учтённый реестром, не назвал
	// включённого арендатора или назвал не того, кого clientId или префикс.
	ErrRefusedByLogin = fmt.Errorf("%w", ErrUnknownTenant)

	// ErrRefusedByCloudClientID — clientId облачного режима не назвал
	// включённого арендатора или назвал не того, кого префикс.
	ErrRefusedByCloudClientID = fmt.Errorf("%w", ErrUnknownTenant)
)

// Resolve определяет арендатора запроса по признакам sel (ADR-0012,
// ADR-0075, ADR-0076, ADR-0078):
//
//   - префикс пути — первым, раньше ветки единственного арендатора: арендатор
//     префикса обязан быть включён, предъявленный clientId — его, логин —
//     его id; Host при префиксе не учитывается;
//   - логин Basic, если в союзе есть basic-арендатор: называет арендатора по
//     id, clientId обязан быть его же; Host не учитывается, а единственный
//     арендатор неизвестный логин не обслуживает;
//   - иначе прежний порядок: единственный арендатор при любых признаках,
//     clientId, Host (без учёта регистра — имена доменов регистронезависимы).
//     В облачном режиме предъявленный clientId обязан совпасть и при
//     единственном арендаторе.
//
// Предъявленный, но неизвестный или отключённый признак, как и признаки,
// назвавшие разных арендаторов, — ErrUnknownTenant (4036); отсутствие
// признаков при нескольких арендаторах — ErrTenantRequired (4025).
// Предъявленный признак не откатывается на следующий: он либо сработал, либо
// отказ.
//
// Арендатор принадлежит действующему снимку и общий для всех запросов: читать
// его можно, менять — нет. Текст отказа цитирует clientId не длиннее
// maxQuotedClientID байт: идентификатор присылает клиент, и запись об отказе
// иначе росла бы с запросом до max_header_bytes. Предъявленный логин не
// цитируется: в userinfo адреса публикации рядом с ним пароль, и перепутанные
// местами поля отдали бы секрет журналу (NFR-22). Отказ называет только id
// найденного арендатора — имя из конфигурации, а не строку запроса.
func (r *Registry) Resolve(_ context.Context, sel Selector) (*Tenant, error) {
	snap := r.snap.Load()
	if snap == nil {
		return nil, errNotLoaded
	}

	login := sel.User
	if !snap.logins {
		login = ""
	}
	switch {
	case sel.Prefix != "":
		return snap.byPrefix(sel.Prefix, sel.ClientID, login)
	case login != "":
		return snap.byLogin(login, sel.ClientID)
	}

	if t := snap.single; t != nil && (sel.ClientID == "" || !snap.cloud) {
		if !t.Enabled {
			return nil, fmt.Errorf("%w: единственный арендатор %q отключён", ErrUnknownTenant, t.ID)
		}
		return t, nil
	}
	if sel.ClientID != "" {
		if t := snap.byClientID[sel.ClientID]; t != nil && t.Enabled {
			return t, nil
		}
		return nil, fmt.Errorf(
			"%w: clientId %q не принадлежит ни одному включённому арендатору",
			snap.clientIDRefusal(),
			clipClientID(sel.ClientID),
		)
	}
	if sel.Host != "" {
		if t := snap.byHost[strings.ToLower(sel.Host)]; t != nil {
			if !t.Enabled {
				return nil, fmt.Errorf("%w: арендатор хоста %q отключён", ErrUnknownTenant, sel.Host)
			}
			return t, nil
		}
	}
	return nil, ErrTenantRequired
}

// byPrefix — арендатор префикса пути. Арендатора могло не стать между срезом
// префикса и резолюцией (перезагрузка снимка): тогда 4036, а не откат на Host
// или единственного — запрос назвал арендатора, и обслужить его другим нельзя.
// Предъявленный clientId сверяется с client_id арендатора, а не ищется:
// расхождение пути и clientId — ошибка настроек портала (ADR-0078).
func (s *snapshot) byPrefix(id, clientID, login string) (*Tenant, error) {
	t := s.byID[id]
	switch {
	case t == nil:
		return nil, fmt.Errorf("%w: префикс %q не называет ни одного арендатора", ErrUnknownTenant, id)
	case !t.Enabled:
		return nil, fmt.Errorf("%w: арендатор префикса %q отключён", ErrUnknownTenant, id)
	case clientID != "" && clientID != t.ClientID:
		return nil, fmt.Errorf("%w: clientId %q не принадлежит арендатору префикса %q",
			s.clientIDRefusal(), clipClientID(clientID), id)
	case login != "" && login != t.ID:
		return nil, fmt.Errorf("%w: логин Basic не равен id арендатора префикса %q", ErrRefusedByLogin, id)
	}
	return t, nil
}

// clientIDRefusal — отказ по clientId: в облачном режиме он помечен — clientId
// там хеш лицензии, которым портал публикует, и расхождение теряет публикации;
// в обычном clientId свободной формы, и отказ без пометки.
func (s *snapshot) clientIDRefusal() error {
	if s.cloud {
		return ErrRefusedByCloudClientID
	}
	return ErrUnknownTenant
}

// byLogin — арендатор логина Basic. Логин называет арендатора наравне с
// clientId: оба предъявлены — обязаны назвать одного (ADR-0075, п. 6).
func (s *snapshot) byLogin(login, clientID string) (*Tenant, error) {
	t := s.byID[login]
	switch {
	case t == nil || !t.Enabled:
		return nil, fmt.Errorf("%w: логин Basic не называет ни одного включённого арендатора", ErrRefusedByLogin)
	case clientID != "" && clientID != t.ClientID:
		return nil, fmt.Errorf("%w: clientId %q не принадлежит арендатору %q, названному логином Basic",
			ErrRefusedByLogin, clipClientID(clientID), t.ID)
	}
	return t, nil
}

// Known отвечает, есть ли в действующем снимке арендатор с этим id —
// включённый или отключённый. Сравнение — побайтное, с учётом регистра: в
// таблице Portal и portal — разные арендаторы (ADR-0066). По нему
// маршрутизатор решает, срезать ли префикс /<id>/ (ADR-0078).
func (r *Registry) Known(id string) bool {
	snap := r.snap.Load()
	return snap != nil && snap.byID[id] != nil
}

// maxQuotedClientID — сколько байт clientId попадает в текст отказа 4036.
// Тот же предел, что у пути запроса в записях транспорта (maxLoggedPath).
const maxQuotedClientID = 256

// clipClientID обрезает идентификатор до maxQuotedClientID байт по границе
// руны: оборванный посреди символа хвост печатался бы мусорным `\xd0`. Усечённое
// значение помечено многоточием, чтобы читавший запись не принял его за
// настоящий идентификатор.
func clipClientID(id string) string {
	if len(id) <= maxQuotedClientID {
		return id
	}
	cut := maxQuotedClientID
	for cut > 0 && !utf8.RuneStart(id[cut]) {
		cut--
	}
	return id[:cut] + "…"
}

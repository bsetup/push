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
	// (ADR-0078): id арендатора, о котором Known ответил «есть».
	Prefix string

	// ClientID — query-параметр clientId (FR-41).
	ClientID string

	// Host — заголовок Host (FR-41); сравнивается без учёта регистра.
	Host string

	// User — логин заголовка Basic доверенного маршрута (ADR-0075): селектор
	// по id наравне с clientId, если в союзе есть basic-арендатор; иначе
	// игнорируется. Пустой логин — «логина нет».
	User string
}

var errNotLoaded = errors.New("реестр арендаторов не загружен: Reload не вызывался или не проходил")

// Пометки отказа ErrUnknownTenant называют признак, вызвавший 4036. Код и
// текст у них те же: пометка оборачивает сам сентинел. Транспорт пишет запись о
// потерянной публикации на любой 4036 доверенного маршрута, а пометка даёт ей
// причину (ADR-0075, п. 12; ADR-0076, п. 6). Пометку получает только признак,
// вызвавший отказ: логин, которого реестр не учёл, её не получает.
var (
	// ErrRefusedByLogin — логин Basic, учтённый реестром, не назвал
	// включённого арендатора или назвал не того, кого clientId или префикс.
	ErrRefusedByLogin = fmt.Errorf("%w", ErrUnknownTenant)

	// ErrRefusedByCloudClientID — clientId облачного режима не назвал
	// включённого арендатора или назвал не того, кого префикс.
	ErrRefusedByCloudClientID = fmt.Errorf("%w", ErrUnknownTenant)
)

// Resolve определяет арендатора запроса по признакам sel в порядке FR-41
// (site/content/docs/compatibility/requests.md §4.4). Предъявленный признак на следующий не
// откатывается: он называет включённого арендатора или даёт отказ.
//
//  1. Префикс пути (ADR-0078): арендатор обязан быть включён; clientId и
//     логин, если предъявлены, обязаны назвать его же; Host не учитывается.
//  2. Логин Basic, если в союзе есть basic-арендатор (ADR-0075): называет
//     арендатора по id, clientId обязан назвать его же; Host не учитывается, и
//     единственный арендатор неизвестный логин не обслуживает.
//  3. Единственный арендатор при любых признаках, отключённый — 4036; в
//     облачном режиме предъявленный clientId обязан совпасть и с ним
//     (ADR-0076).
//  4. clientId, затем Host без учёта регистра: имена доменов
//     регистронезависимы.
//
// Отказ — ErrUnknownTenant (4036); неизвестный Host и отсутствие признаков при
// нескольких арендаторах — ErrTenantRequired (4025). Возвращённый арендатор
// общий для всех запросов: читать его можно, менять нельзя.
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
// префикса и определением (перезагрузка снимка): тогда 4036, а не откат на
// Host или единственного, потому что запрос назвал арендатора и обслужить его
// другим нельзя. Предъявленный clientId сверяется с client_id арендатора, а не
// ищется: расхождение пути и clientId — ошибка настроек портала (ADR-0078).
// Логин в текст отказа не попадает (NFR-22, см. byLogin).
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

// clientIDRefusal — отказ по clientId. В облачном режиме он помечен, потому что
// clientId там хеш лицензии, которым портал публикует, и расхождение теряет
// публикации; в обычном clientId свободной формы, и отказ без пометки.
func (s *snapshot) clientIDRefusal() error {
	if s.cloud {
		return ErrRefusedByCloudClientID
	}
	return ErrUnknownTenant
}

// byLogin — арендатор логина Basic. Логин называет арендатора наравне с
// clientId: оба предъявлены — обязаны назвать одного (ADR-0075, п. 6). Текст
// отказа логин не цитирует: в userinfo адреса публикации рядом с ним пароль, и
// перепутанные местами поля отдали бы секрет журналу (NFR-22); отказ называет
// id арендатора из конфигурации.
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
// Идентификатор присылает клиент, и запись об отказе иначе росла бы с запросом
// до server.max_header_bytes. Предел тот же, что у пути запроса в записях
// транспорта (maxLoggedPath).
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

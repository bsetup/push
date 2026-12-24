package tenant

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// Selector: пустое поле означает отсутствие признака.
type Selector struct {
	Prefix string

	ClientID string

	Host string

	User string
}

var errNotLoaded = errors.New("реестр арендаторов не загружен: Reload не вызывался или не проходил")

// Пометки ErrUnknownTenant позволяют журналу указать причину отказа публикации.
var (
	ErrRefusedByLogin = fmt.Errorf("%w", ErrUnknownTenant)

	ErrRefusedByCloudClientID = fmt.Errorf("%w", ErrUnknownTenant)
)

// Resolve возвращает общего арендатора, которого вызывающий не должен менять.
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

// Арендатор мог исчезнуть при перезагрузке: заменять его другим нельзя.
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

func (s *snapshot) clientIDRefusal() error {
	if s.cloud {
		return ErrRefusedByCloudClientID
	}
	return ErrUnknownTenant
}

// Логин не попадает в ошибку: перепутанные поля userinfo могли бы
// раскрыть пароль (NFR-22).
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

func (r *Registry) Known(id string) bool {
	snap := r.snap.Load()
	return snap != nil && snap.byID[id] != nil
}

// maxQuotedClientID ограничивает размер записи о клиентском идентификаторе.
const maxQuotedClientID = 256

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

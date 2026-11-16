package transport

import (
	"errors"
	"log/slog"
	"net/http"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/push"
	"bsetup-push/internal/tenant"
)

// Защита публикации (FR-59, FR-60, FR-61; ADR-0075, ADR-0076): что
// публикация предъявила, проверка права публиковать в найденного арендатора
// и след отказа. Какой способ защиты у арендатора и что считать верным
// предъявлением, решает пакет tenant; здесь — разбор запроса, ответ и учёт.

// Записи об отказах защиты публикации.
const (
	msgPublishAuthRefused   = "публикация отвергнута: право публиковать в арендатора не доказано"
	msgPublishAuthUnnamed   = "отказ защиты публикации без причины: проверка разошлась с моделью"
	msgLoginRefused         = "публикация с логином Basic отвергнута: арендатор не определён"
	msgCloudClientIDRefused = "публикация с clientId облачного режима отвергнута: арендатор не определён"
)

// credentials — что публикация предъявила (ADR-0075, п. 5; ADR-0076, п. 6).
// Читается только на доверенном маршруте: на sub, rest и в кадрах WebSocket
// ни Authorization, ни signature не значат ничего, и подписка за nginx с
// auth_basic не должна превращать заголовок в селектор. Заголовок не схемы
// Basic или не разобранный — «логина нет». Учитывать ли логин, решает
// реестр: без basic-арендатора в союзе он не селектор, и однопортальная
// установка его не замечает. У GET подписан CHANNEL_ID (схема №5), у POST —
// тело (схема №4), и его подпись сверяет обработчик, прочитав тело.
func credentials(rq *request) tenant.Credentials {
	if rq.trust != push.Trusted {
		return tenant.Credentials{}
	}
	c := tenant.Credentials{Signature: rq.signature}
	if rq.http.Method == http.MethodGet {
		c.Query, c.ChannelID = true, rq.query.Get(paramChannelID)
	}
	if user, password, ok := rq.http.BasicAuth(); ok {
		c.User, c.Password = user, tenant.Secret(password)
	}
	return c
}

// refusePublisher проверяет право публикации доверенного маршрута в
// найденного арендатора (ADR-0075, п. 7): проверку выбирает способ самого
// арендатора, а не то, что предъявлено, — пароль Basic, а облачному — наличие
// и формат подписи и у GET саму подпись CHANNEL_ID. Отказ — 4026 до
// ограничителя частоты и до чтения тела (п. 9, п. 11): цена проверки — одна
// SHA-256 или один HMAC строки query, и корзину пары (арендатор, источник)
// чужие попытки не тратят. Подпись тела сверяет обработчик после чтения тела
// (handlePublish, handleCommands). Возвращает, отвечен ли запрос отказом.
func (s *Server) refusePublisher(w http.ResponseWriter, rq *request, sp spec, c tenant.Credentials) bool {
	if sp.trust != push.Trusted {
		return false
	}
	err := tenant.AuthorizePublisher(rq.tenant, c)
	if err == nil {
		return false
	}
	s.publishAuthRefused(rq, err)
	writeCode(w, failCode(rq.log, err))
	return true
}

// publishAuthRefused — след отказа 4026 (ADR-0075, п. 12): портал кода ответа
// не читает, и потерянную публикацию видно только здесь. Метрика — каждый
// отказ, журнал — запись warn одна на окно по арендатору и причине: перебор
// чужого пароля и чужие подписи приходят потоком. Арендатор — найденный,
// причина — из закрытого набора tenant.RefusalReason, поэтому метки не растут
// с запросами. Ни логина, ни пароля, ни clientId, ни подписи, ни заголовка в
// записи нет (NFR-22). Зовут обвязка — отказ до тела — и publicationRefused —
// отказ подписи тела, который вернул обработчик: след у отказа один.
//
// Ошибка без сентинела 4026 — не отказ защиты: её отображает общая точка (500
// и запись error). Сентинел без причины — расхождение проверки с моделью:
// ответ тот же 4026, но молча он не пройдёт — запись error (NFR-13).
func (s *Server) publishAuthRefused(rq *request, err error) {
	var refusal tenant.PublishRefusal
	if !errors.As(err, &refusal) {
		if errors.Is(err, tenant.ErrPublishUnauthorized) {
			rq.log.Error(msgPublishAuthUnnamed, slog.String("tenant", rq.tenant.ID), slog.Any("error", err))
		}
		return
	}
	id, reason := rq.tenant.ID, string(refusal.Reason)
	s.metrics.PublishAuthRefused(id, reason)
	s.repeats.Log(rq.http.Context(), rq.log, slog.LevelWarn, "publish-auth/"+id+"/"+reason, msgPublishAuthRefused,
		slog.String("tenant", id), slog.String("reason", reason), slog.String("method", rq.http.Method),
		slog.String("client", clientText(rq.client)), slog.Any("error", err))
}

// selectorRefused — запись об отказе 4036 публикации доверенного маршрута,
// который вызвал признак, которым портал публикует (ADR-0075, п. 12; ADR-0076,
// п. 6): логин Basic, учтённый реестром, или clientId облачного режима не
// назвали включённого арендатора или разошлись с другим признаком. Портал
// кода ответа не читает, и опечатка в логине path_to_publish или в client_id
// без записи теряла бы публикации молча. Что вызвало отказ, отвечает пометка
// реестра, а не то, что запрос предъявил: логин, который реестр не учёл,
// отказа не вызывал. Счётчик отказов резолюции считает и этот отказ; запись
// одна на окно по маршруту и признаку. Текст отказа резолюции логина не
// цитирует — только id арендатора из конфигурации и clientId, обрезанный
// реестром.
func (s *Server) selectorRefused(rq *request, code protocol.Code, err error) {
	if rq.trust != push.Trusted {
		return
	}
	var key, msg string
	switch {
	case errors.Is(err, tenant.ErrRefusedByLogin):
		key, msg = "publish-login/", msgLoginRefused
	case errors.Is(err, tenant.ErrRefusedByCloudClientID):
		key, msg = "publish-client-id/", msgCloudClientIDRefused
	default:
		return
	}
	s.repeats.Log(rq.http.Context(), rq.log, slog.LevelWarn, key+rq.route, msg,
		slog.String("route", rq.route), slog.Int("code", int(code)),
		slog.String("client", clientText(rq.client)), slog.Any("error", err))
}

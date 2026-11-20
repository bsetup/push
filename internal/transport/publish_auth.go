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
	msgPublishAuthRefused = "публикация отвергнута: право публиковать в арендатора не доказано"
	msgPublishAuthUnnamed = "отказ защиты публикации без причины: проверка разошлась с моделью"
	msgTenantRefused      = "публикация отвергнута: арендатор не определён"
)

// Причины отказа арендатора публикации — значения атрибута cause записи
// msgTenantRefused: признак, которым портал публикует, по пометке реестра.
const (
	causeLogin         = "login"
	causeCloudClientID = "cloud_client_id"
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
		c.SignsChannelID, c.ChannelID = true, rq.query.Get(paramChannelID)
	}
	if user, password, ok := rq.http.BasicAuth(); ok {
		c.User, c.Password = user, tenant.Secret(password)
	}
	return c
}

// refusePublisher проверяет право публикации доверенного маршрута в
// найденного арендатора (ADR-0075, п. 7). Проверку выбирает способ защиты
// арендатора, а не то, что предъявлено: у basic проверяется пароль Basic, у
// облачного наличие и формат подписи, а у GET ещё и подпись CHANNEL_ID; у
// network проверять здесь нечего. Отказ — 4026 до ограничителя частоты и до
// чтения тела (п. 9, п. 11): цена проверки — одна SHA-256 или один HMAC строки
// query, и корзину пары (арендатор, источник) чужие попытки не тратят. Подпись
// тела сверяет обработчик после чтения тела (handlePublish, handleCommands).
// Возвращает, отвечен ли запрос отказом.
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

// publishAuthRefused — след отказа 4026 (ADR-0075, п. 12): портал код ответа
// не читает (см. publicationRefused), и потерянную публикацию видно только
// здесь. Метрика считает каждый отказ, журнал получает одну запись warn на
// окно по арендатору и причине: перебор чужого пароля и чужие подписи
// приходят потоком. Арендатор — найденный, причина — из закрытого набора
// tenant.RefusalReason, поэтому метки не растут с запросами. Ни логина, ни
// пароля, ни clientId, ни подписи, ни заголовка в записи нет (NFR-22). Зовут
// обвязка (отказ до тела) и publicationRefused (отказ подписи тела, который
// вернул обработчик): след у отказа один.
//
// Ошибка без сентинела 4026 не отказ защиты: её отображает failCode (500 и
// запись error). Сентинел без причины — расхождение проверки с моделью: ответ
// тот же 4026, но молча он не пройдёт, запись error (NFR-13).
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

// tenantRefused — запись об отказе арендатора публикации доверенного маршрута,
// 4036 и 4025 (ADR-0075, п. 12; ADR-0076, п. 6). Портал код ответа не читает
// (см. publicationRefused), и опечатка в логине или префиксе path_to_publish,
// в client_id, отключённый арендатор или второй портал без признака на общем
// адресе без записи теряли бы публикации молча. Запись одна на окно по
// маршруту; отказ подписки видит браузер, и о нём записи нет. Что вызвало
// 4036, отвечает пометка реестра, атрибут cause (refusalCause), а не то, что
// запрос предъявил: логин, который реестр не учёл, отказа не вызывал. Счётчик
// отказов определения арендатора считает и этот отказ. Текст такого отказа
// логина не цитирует, только id арендатора из конфигурации и clientId,
// обрезанный реестром.
func (s *Server) tenantRefused(rq *request, code protocol.Code, err error) {
	if rq.trust != push.Trusted || !tenantRefusal(err) {
		return
	}
	attrs := []slog.Attr{slog.String("route", rq.route), slog.Int("code", int(code))}
	if cause := refusalCause(err); cause != "" {
		attrs = append(attrs, slog.String("cause", cause))
	}
	attrs = append(attrs, slog.String("client", clientText(rq.client)), slog.Any("error", err))
	s.repeats.Log(rq.http.Context(), rq.log, slog.LevelWarn, "publish-tenant/"+rq.route, msgTenantRefused, attrs...)
}

// tenantRefusal — отказ определения арендатора: 4036 или 4025.
func tenantRefusal(err error) bool {
	return errors.Is(err, tenant.ErrUnknownTenant) || errors.Is(err, tenant.ErrTenantRequired)
}

// refusalCause — признак, вызвавший 4036, по пометке реестра: логин Basic,
// учтённый реестром, или clientId облачного режима. Пусто — отказ без пометки:
// clientId обычного режима, отключённый арендатор префикса или хоста, и 4025;
// что именно, называет текст отказа.
func refusalCause(err error) string {
	switch {
	case errors.Is(err, tenant.ErrRefusedByLogin):
		return causeLogin
	case errors.Is(err, tenant.ErrRefusedByCloudClientID):
		return causeCloudClientID
	}
	return ""
}

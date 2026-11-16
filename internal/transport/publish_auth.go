package transport

import (
	"errors"
	"log/slog"
	"net/http"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/push"
	"bsetup-push/internal/tenant"
)

// Защита публикации обычного режима (FR-59, FR-60, ADR-0075): что
// публикация предъявила, проверка права публиковать в найденного арендатора
// и след отказа. Какой способ защиты у арендатора и что считать верным
// предъявлением, решает пакет tenant; здесь — разбор заголовка, ответ и учёт.

// Записи об отказах защиты публикации.
const (
	msgPublishAuthRefused = "публикация отвергнута: право публиковать в арендатора не доказано"
	msgLoginRefused       = "публикация с логином Basic отвергнута: арендатор не определён"
)

// credentials — учётные данные Basic публикации (ADR-0075, п. 5). Читаются
// только на доверенном маршруте: на sub, rest и в кадрах WebSocket
// Authorization не значит ничего, и подписка за nginx с auth_basic не должна
// превращать его в селектор. Заголовок не схемы Basic или не разобранный —
// «логина нет». Учитывать ли логин, решает реестр: без basic-арендатора в
// союзе он не селектор, и однопортальная установка его не замечает.
func credentials(r *http.Request, trust push.Trust) tenant.Credentials {
	if trust != push.Trusted {
		return tenant.Credentials{}
	}
	user, password, ok := r.BasicAuth()
	if !ok {
		return tenant.Credentials{}
	}
	return tenant.Credentials{User: user, Password: tenant.Secret(password)}
}

// refusePublisher проверяет право публикации доверенного маршрута в
// найденного арендатора (ADR-0075, п. 7): проверку выбирает способ самого
// арендатора, а не то, что предъявлено. Отказ — 4026 до ограничителя частоты
// и до чтения тела (п. 9, п. 11): цена проверки — одна SHA-256, и корзину
// пары (арендатор, источник) чужие попытки не тратят. Возвращает, отвечен ли
// запрос отказом.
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
// чужого пароля приходит потоком. Арендатор — найденный, причина — из
// закрытого набора tenant.RefusalReason, поэтому метки не растут с запросами.
// Ни логина, ни пароля, ни clientId, ни заголовка в записи нет (NFR-22).
// Отказ без причины — не отказ защиты: его отображает общая точка (500 и
// запись error).
func (s *Server) publishAuthRefused(rq *request, err error) {
	var refusal tenant.PublishRefusal
	if !errors.As(err, &refusal) {
		return
	}
	id, reason := rq.tenant.ID, string(refusal.Reason)
	s.metrics.PublishAuthRefused(id, reason)
	s.repeats.Log(rq.http.Context(), rq.log, slog.LevelWarn, "publish-auth/"+id+"/"+reason, msgPublishAuthRefused,
		slog.String("tenant", id), slog.String("reason", reason), slog.String("method", rq.http.Method),
		slog.String("client", clientText(rq.client)), slog.Any("error", err))
}

// loginRefused — запись об отказе 4036 публикации, предъявившей логин Basic
// (ADR-0075, п. 12): логин не назвал включённого арендатора или разошёлся с
// clientId или префиксом пути. Портал кода ответа не читает, и опечатка в
// логине path_to_publish без записи теряла бы публикации молча. Счётчик
// отказов резолюции считает и этот отказ; запись одна на окно по маршруту.
// Текст отказа резолюции логина не цитирует — только id арендатора из
// конфигурации и clientId, обрезанный реестром.
func (s *Server) loginRefused(rq *request, c tenant.Credentials, code protocol.Code, err error) {
	if c.User == "" || code != protocol.CodeWrongClientID {
		return
	}
	s.repeats.Log(rq.http.Context(), rq.log, slog.LevelWarn, "publish-login/"+rq.route, msgLoginRefused,
		slog.String("route", rq.route), slog.Int("code", int(code)),
		slog.String("client", clientText(rq.client)), slog.Any("error", err))
}

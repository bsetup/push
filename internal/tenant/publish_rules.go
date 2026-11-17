package tenant

import "bsetup-push/internal/config"

// checkPublishAuth проверяет союз источников правилами защиты публикации
// режима процесса — теми же, что валидатор применяет к арендаторам файлов
// (config.CheckPublishAuth): строки таблицы валидатор не видит, а явное
// объявление считает союз источников, отключённых арендаторов тоже (FR-62,
// ADR-0075, п. 2–3). Отказ называет все нарушения, по одному на строку, без
// секретов и ключей.
//
// Прошедшему союзу проставляется итоговый способ: в обычном режиме
// необъявленный — а правила пропускают его только у единственного арендатора
// — значит network (ADR-0075, п. 2); в облачном способа нет (ADR-0076).
func (r *Registry) checkPublishAuth(loaded []Tenant, snap *snapshot) error {
	if err := config.CheckPublishAuth(r.def.CloudMode, string(r.def.TestKey), publishRules(loaded)); err != nil {
		return err
	}
	for i := range loaded {
		t := &loaded[i]
		if t.PublishAuth == "" && !r.def.CloudMode {
			t.PublishAuth = config.PublishAuthNetwork
		}
		if t.PublishAuth == config.PublishAuthBasic {
			snap.logins = true
		}
	}
	return nil
}

// publishRules — союз в том виде, в каком его проверяет config.CheckPublishAuth:
// ровно поля, которые читают правила режима. Пути файла секрета у арендатора
// реестра нет, и секрет, пришедший из файла, правила проверяют значением, как
// строку таблицы: слой файлов уже проверил его теми же правилами.
func publishRules(loaded []Tenant) []config.Tenant {
	out := make([]config.Tenant, 0, len(loaded))
	for _, t := range loaded {
		out = append(out, config.Tenant{
			ID:            t.ID,
			Key:           string(t.Key),
			ClientID:      t.ClientID,
			Enabled:       t.Enabled,
			PublishAuth:   t.PublishAuth,
			PublishSecret: string(t.PublishSecret),
		})
	}
	return out
}

package tenant

import "bsetup-push/internal/config"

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

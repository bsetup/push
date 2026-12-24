package config

import (
	"fmt"
	"strings"
)

// Иначе путь оригинала под префиксом читался бы как собственный маршрут (ADR-0078).
var reservedPrefixes = []string{
	"bitrix", "pub", "sub", "subws", "rest", "api", "register-client", "server-stat", "systemctl",
}

func CheckPrefixID(id string, paths Paths) error {
	if id == "" {
		return nil
	}
	prefix := "/" + id + "/"
	for _, p := range []struct{ key, path string }{
		{"paths.sub", paths.Sub},
		{"paths.subws", paths.SubWS},
		{"paths.pub", paths.Pub},
		{"paths.rest", paths.Rest},
	} {
		switch {
		case p.path == "":
		case strings.HasPrefix(p.path, prefix):
			return fmt.Errorf("id %q: префикс %s — начало %s = %q: запрос маршрута не отличить от запроса "+
				"арендатора — выберите другой id (ADR-0078)", id, prefix, p.key, p.path)
		case strings.HasPrefix(prefix, p.path):
			return fmt.Errorf("id %q: префикс %s — продолжение %s = %q: запрос арендатора поймал бы маршрут — "+
				"выберите другой id (ADR-0078)", id, prefix, p.key, p.path)
		}
	}
	for _, reserved := range reservedPrefixes {
		if id == reserved {
			return fmt.Errorf("id %q: /%s/ — путь маршрута оригинала, префиксом арендатора он быть не может — "+
				"выберите другой id (ADR-0078)", id, reserved)
		}
	}
	return nil
}

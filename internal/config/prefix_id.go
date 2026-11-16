package config

import (
	"fmt"
	"strings"
)

// reservedPrefixes — сегменты путей маршрутов оригинала: /bitrix/…, /pub/,
// /sub/, /subws/, /rest/, /api/, /register-client/, /server-stat/,
// /systemctl/. Префиксом арендатора ни один не бывает, какими бы ни были
// [paths]: путь оригинала под префиксом читался бы как его маршрут
// (ADR-0078).
var reservedPrefixes = []string{
	"bitrix", "pub", "sub", "subws", "rest", "api", "register-client", "server-stat", "systemctl",
}

// CheckPrefixID отвечает, годится ли id арендатора префиксом пути /<id>/
// (ADR-0078) при путях маршрутов paths: /<id>/ не начало ни одного пути и
// ни один путь не начало /<id>/, id — не сегмент маршрута оригинала. Так
// префикс срезается только у запросов, которые без него получали 404 или
// сырой 400 апгрейда. Сравнение — с учётом регистра, как у роутера. Пустой
// путь здесь пропускается: его отвергает своё правило, а начало пустой строки
// совпало бы с любым id. Пустой id — тоже: его отвергает CheckTenantID.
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

package config

import (
	"errors"
	"strings"
)

// CheckPath отвечает, записан ли путь в канонической форме: начинается с «/» и
// не содержит ни «%», ни «\», ни «//», ни сегментов «.» и «..». Правило одно
// на два места: роутер отвергает запрос, чей request-target до «?» его
// нарушает, а валидатор — такой путь в [paths] (ADR-0033).
//
// Причина одна. Роутер сопоставляет маршрут по сырому request-target, а nginx
// выбирает location по нормализованному пути и передаёт дальше сырой:
// /bitrix/pub/../rest/ nginx отправляет в location /bitrix/rest/, открытый
// наружу, а сервер — в доверенный /bitrix/pub/ (аудит П3-01). Отвергнуть
// неканоническую форму — значит сделать так, чтобы оба читали путь одинаково:
// у канонического пути нормализовать нечего. Путь маршрута с запрещёнными
// символами был бы недостижим вовсе — роутер отверг бы любой запрос на него.
func CheckPath(path string) error {
	switch {
	case !strings.HasPrefix(path, "/"):
		return errors.New("путь не начинается со слэша")
	case strings.Contains(path, "%"):
		return errors.New("путь содержит процентное кодирование")
	case strings.Contains(path, `\`):
		return errors.New("путь содержит обратную косую черту")
	case strings.Contains(path, "//"):
		return errors.New("путь содержит пустой сегмент «//»")
	}
	for _, segment := range strings.Split(path, "/") {
		if segment == "." || segment == ".." {
			return errors.New("путь содержит сегмент «.» или «..»")
		}
	}
	return nil
}

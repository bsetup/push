package config

import (
	"crypto/tls"
	"fmt"
	"strings"
)

// Проверки [[listener]] и служебного слушателя: адреса, их конфликты при
// биндинге, маршруты и пара файлов TLS. Отказ здесь — то, что иначе
// случилось бы при старте serve, уже с занятыми портами и половиной
// поднятых слушателей.

// boundAddress — адрес, который процесс займёт, с ключом конфигурации.
type boundAddress struct {
	key, address string
	ep           endpoint
}

func (c Config) checkListeners(add reporter) {
	var bound []boundAddress
	for i, l := range c.Listeners {
		where := fmt.Sprintf("listener[%d]", i)
		if l.Address == "" {
			add("%s: не задан address", where)
		} else if ep, err := parseEndpoint(l.Address); err != nil {
			add("%s.address = %q: %v", where, l.Address, err)
		} else {
			bound = append(bound, boundAddress{where + ".address", l.Address, ep})
		}

		if len(l.Routes) == 0 {
			add("%s (%s): пустой routes — слушатель не обслуживает ни одного запроса", where, l.Address)
		}
		seen := map[string]bool{}
		for _, r := range l.Routes {
			if !oneOf(r, Routes) {
				add("%s: маршрут %q не поддерживается — допустимы %s", where, r, strings.Join(Routes, ", "))
			}
			if seen[r] {
				add("%s: маршрут %q повторён в routes — опечатка, а не второй маршрут", where, r)
			}
			seen[r] = true
		}
		checkTLS(add, where, l.TLS)
	}

	if a := c.Observability.Address; a != "" {
		if ep, err := parseEndpoint(a); err != nil {
			add("observability.address = %q: %v", a, err)
		} else {
			bound = append(bound, boundAddress{"observability.address", a, ep})
		}
	}

	for i, a := range bound {
		for _, b := range bound[i+1:] {
			if a.ep.conflicts(b.ep) {
				add("%s = %q и %s = %q занимают один порт на пересекающихся адресах: конфликт биндинга при старте",
					a.key, a.address, b.key, b.address)
			}
		}
	}
}

// checkTLS проверяет, что у пары файлов TLS заданы обе половины. Загружается
// ли пара, проверяет pairProblems: это содержимое файлов, а не правка
// конфигурации.
func checkTLS(add reporter, where string, t TLS) {
	switch {
	case t.CertFile != "" && t.KeyFile == "":
		add("%s: задан tls.cert_file без tls.key_file — TLS требует оба файла", where)
	case t.KeyFile != "" && t.CertFile == "":
		add("%s: задан tls.key_file без tls.cert_file — TLS требует оба файла", where)
	}
}

// pairCheck — загружать ли при сборке пары TLS слушателей.
type pairCheck int

const (
	// checkPairs — загружать: нечитаемый сертификат иначе обнаружился бы
	// только при старте serve (FR-51). Нулевое значение.
	checkPairs pairCheck = iota
	// leavePairs — не загружать: пару работающего процесса перечитывает сам
	// слушатель (ReloadEnv, FR-63).
	leavePairs
)

// pairProblems — слушатели, у которых заданная целиком пара TLS не
// загружается: файла нет, он не читается или сертификат не от этого ключа.
func pairProblems(listeners []Listener) []string {
	var problems []string
	for i, l := range listeners {
		if l.TLS.CertFile == "" || l.TLS.KeyFile == "" {
			continue
		}
		if _, err := tls.LoadX509KeyPair(l.TLS.CertFile, l.TLS.KeyFile); err != nil {
			problems = append(problems, fmt.Sprintf("listener[%d].tls: пара сертификат и ключ не загружается: %v", i, err))
		}
	}
	return problems
}

package config

import (
	"fmt"
	"strings"
)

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

func checkTLS(add reporter, where string, t TLS) {
	switch {
	case t.CertFile != "" && t.KeyFile == "":
		add("%s: задан tls.cert_file без tls.key_file — TLS требует оба файла", where)
	case t.KeyFile != "" && t.CertFile == "":
		add("%s: задан tls.key_file без tls.cert_file — TLS требует оба файла", where)
	}
}

type pairCheck int

const (
	checkPairs pairCheck = iota
	leavePairs
)

func pairProblems(listeners []Listener) []string {
	var problems []string
	for i, l := range listeners {
		if l.TLS.CertFile == "" || l.TLS.KeyFile == "" {
			continue
		}
		if _, err := LoadPair(l.TLS); err != nil {
			problems = append(problems, fmt.Sprintf("listener[%d].tls: пара сертификат и ключ не загружается: %v", i, err))
		}
	}
	return problems
}

package transport

import (
	"net/http"
	"slices"
	"strings"
	"time"
)

type entry struct {
	methods []string
	path    string
	handler http.Handler
}

// router не использует ServeMux: нужен сырой путь и первое совпадение (routes.md §1.2).
type router struct {
	entries []entry

	refuse     func(w http.ResponseWriter, r *http.Request, reason string)
	unparsable func(w http.ResponseWriter, r *http.Request, reason, text string)

	upgradePath    string
	upgradeHandler http.Handler

	handshake func(w http.ResponseWriter, r *http.Request, status int, text string)

	bodyTimeout time.Duration

	known         func(id string) bool
	unknownPrefix func(r *http.Request, segment string)
}

func (rt *router) add(path string, handler http.Handler, methods ...string) {
	rt.entries = append(rt.entries, entry{methods: methods, path: path, handler: handler})
}

func (rt *router) addUpgrade(path string, handler http.Handler) {
	rt.upgradePath, rt.upgradeHandler = path, handler
}

func (rt *router) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if reason, text := unparsable(r); reason != "" {
		rt.unparsable(w, r, reason, text)
		return
	}
	// Hijack снимает срок чтения тела до работы WebSocket.
	boundBody(w, r, rt.bodyTimeout)
	// Каноничность проверяется до маршрутизации, чтобы прокси видел тот же путь (ADR-0033).
	if reason := nonCanonical(r); reason != "" {
		rt.refuse(w, r, reason)
		return
	}
	r = rt.strip(r)
	if rt.upgradeHandler != nil && nodeUpgrade(r) {
		status, text, subprotocol := handshakeVerdict(r, rt.upgradePath)
		if status != 0 {
			rt.missed(r, rt.upgrades)
			rt.handshake(w, r, status, text)
			return
		}
		rt.upgradeHandler.ServeHTTP(w, withSubprotocol(r, subprotocol))
		return
	}
	for _, e := range rt.entries {
		if e.matches(r) {
			e.handler.ServeHTTP(w, r)
			return
		}
	}
	rt.missed(r, rt.routes)
	writeText(w, http.StatusNotFound, "")
}

func (rt *router) upgrades(r *http.Request) bool { return rawPath(r) == rt.upgradePath }

func (rt *router) routes(r *http.Request) bool {
	return slices.ContainsFunc(rt.entries, func(e entry) bool { return e.matches(r) })
}

func (e entry) matches(r *http.Request) bool {
	return e.allows(r.Method) && strings.HasPrefix(target(r), e.path)
}

func (e entry) allows(method string) bool {
	for _, m := range e.methods {
		if m == method {
			return true
		}
	}
	return false
}

// target сохраняет сырой путь: URL.Path уже раскодирован (routes.md §1.2).
func target(r *http.Request) string {
	if r.RequestURI != "" {
		return r.RequestURI
	}
	return r.URL.RequestURI()
}

func rawPath(r *http.Request) string {
	path, _, _ := strings.Cut(target(r), "?")
	return path
}

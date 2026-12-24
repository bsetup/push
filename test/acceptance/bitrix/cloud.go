//go:build harness

package main

import (
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // G505: HMAC-SHA1 — алгоритм подписи протокола Bitrix (FR-04)
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"log"
	"net/url"
	"strings"
)

var algos = map[string]func() hash.Hash{
	"sha1":   sha1.New,
	"sha256": sha256.New,
	"sha384": sha512.New384,
	"sha512": sha512.New,
}

func (o options) sign(value []byte) string {
	mac := hmac.New(algos[o.algo], []byte(o.key))
	mac.Write(value)
	return hex.EncodeToString(mac.Sum(nil))
}

func (o options) signed(ch string) string { return ch + "." + o.sign([]byte(ch)) }

func (o options) cloud() bool { return o.clientID != "" }

// Ошибка разбора адреса останавливает прогон, чтобы не обратиться к чужому арендатору.
func (o options) prefixed(raw string) string {
	if o.prefix == "" {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		log.Fatalf("адрес %q не разбирается, префикс /%s к нему не добавить: %v", raw, o.prefix, err)
	}
	u.Path = "/" + o.prefix + u.Path
	return u.String()
}

func (o options) publishURL() string {
	if o.cloud() {
		return o.prefixed(o.server + "/pub/")
	}
	return o.prefixed(o.publish)
}

// Порядок параметров повторяет Uri::addParams модуля pull 26.100.
func (o options) publishTarget(params string, body []byte) string {
	q := params
	if o.cloud() {
		q = "clientId=" + o.clientID + "&" + params
		q += "&signature=" + o.sign(body)
	}
	return o.publishURL() + "?" + q
}

func (o options) subscriberBases() []string {
	if o.cloud() {
		return []string{o.server}
	}
	return []string{o.portal, o.mobile, o.secure}
}

// pull 26.100, install/js/pull/connector/src/connector.js:372-383.
func (o options) subscriptionPath(ws bool) string {
	switch {
	case o.cloud():
		return "/subws/"
	case ws:
		return "/bitrix/subws/"
	default:
		return "/bitrix/sub/"
	}
}

func (o options) check() error {
	if o.key == "" {
		return errors.New("нужен -key: ключ подписи портала")
	}
	if algos[o.algo] == nil {
		return fmt.Errorf("-algo %q: допустимы sha1, sha256, sha384, sha512", o.algo)
	}
	if o.cloud() && !strings.HasPrefix(o.server, "https://") {
		return errors.New("-cloud требует -server https://хост[:порт]: облачный портал ходит только по TLS")
	}
	return nil
}

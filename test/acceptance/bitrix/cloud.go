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

// Адреса и подписи портала: обычный режим, облачный (ADR-0076) и префикс пути
// /<id>/ (ADR-0078). Облачный портал склеивает адреса строкой из
// shared_server_address: https://<адрес>/pub/, wss://<адрес>/subws/,
// https://<адрес>/rest/, и long-polling браузера идёт на тот же /subws/
// (sharedserver/config.php:14-102). Публикация несёт clientId — хеш лицензии,
// первым параметром (Config::getPublishUrl, config.php:197-216), — и
// signature= над сырыми байтами тела алгоритмом signature_algo
// (protobuftransport.php:38-42, pull_channel.php:671-676). Это воспроизведение
// формы запроса по исходникам модуля (pull 26.100), а не доказательство
// совместимости с PHP: живого портала у приёмки нет.

// algos — допустимые pull.signature_algo: те же, что у algo арендатора.
var algos = map[string]func() hash.Hash{
	"sha1":   sha1.New,
	"sha256": sha256.New,
	"sha384": sha512.New384,
	"sha512": sha512.New,
}

// sign — CPullChannel::GetSignature: hash_hmac(signature_algo, value, key),
// строчные hex-цифры. Ключ — байты строки как есть (FR-04).
func (o options) sign(value []byte) string {
	mac := hmac.New(algos[o.algo], []byte(o.key))
	mac.Write(value)
	return hex.EncodeToString(mac.Sum(nil))
}

// signed — CHANNEL_ID подписки: «приватный.подпись» (схема №1).
func (o options) signed(ch string) string { return ch + "." + o.sign([]byte(ch)) }

// cloud — портал в облачном режиме: -cloud задаёт его clientId.
func (o options) cloud() bool { return o.clientID != "" }

// prefixed вставляет префикс /<id> перед путём адреса: портал с
// shared_server_address = <хост>/<id> или path_to_* с префиксом. Адрес, который
// не разбирается, — отказ прогона: без префикса запрос ушёл бы не тому
// арендатору, и прогон проверял бы не то, что заявлено.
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

// publishURL — адрес публикации: в облачном режиме <server>/<id>/pub/, иначе
// path_to_publish (-publish) с префиксом.
func (o options) publishURL() string {
	if o.cloud() {
		return o.prefixed(o.server + "/pub/")
	}
	return o.prefixed(o.publish)
}

// publishTarget — адрес публикации с параметрами в порядке модуля: clientId
// облачного режима, затем params, затем signature тела (Uri::addParams
// дописывает в конец).
func (o options) publishTarget(params string, body []byte) string {
	q := params
	if o.cloud() {
		q = "clientId=" + o.clientID + "&" + params
		q += "&signature=" + o.sign(body)
	}
	return o.publishURL() + "?" + q
}

// subscriberBases — откуда подключаются подписчики: в облачном режиме —
// напрямую к TLS-слушателю bsetup-pushd (-server), иначе домен портала и
// мобильные порты nginx.
func (o options) subscriberBases() []string {
	if o.cloud() {
		return []string{o.server}
	}
	return []string{o.portal, o.mobile, o.secure}
}

// subscriptionPath — путь подписки по транспорту (connector.js:409-463):
// облачный портал и long-polling, и WebSocket ведёт на /subws/.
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

// check — флаги, без которых прогон не имеет смысла.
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

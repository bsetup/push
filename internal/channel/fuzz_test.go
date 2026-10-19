package channel

import (
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // G505: HMAC-SHA1 — алгоритм подписи протокола Bitrix (FR-04), не выбор проекта
	"encoding/hex"
	"regexp"
	"strings"
	"testing"
)

// Фазз-цели аудита П11 (docs/plans/02-audit.md). Обычный go test прогоняет их
// на затравках как табличные тесты; поиском фаззер занимается make fuzz
// (шаг 24). Свойства сверяются с независимым оракулом — грамматикой,
// выписанной здесь отдельной регуляркой, и подписью, посчитанной заново, —
// а не с самим разбором.

// fuzzElemRe — грамматика одного элемента CHANNEL_ID (docs/compatibility.md
// §3.1): приватная часть, необязательная публичная, необязательная подпись.
var fuzzElemRe = regexp.MustCompile(`^([a-f0-9]{32})(?::([a-f0-9]{32}))?(?:\.([a-f0-9]{32,128}))?$`)

// fuzzSig — подпись ключом стенда, посчитанная мимо Verifier.
func fuzzSig(data string) string {
	m := hmac.New(sha1.New, []byte(labKey))
	m.Write([]byte(data))
	return hex.EncodeToString(m.Sum(nil))
}

// Принятый разбором CHANNEL_ID обязан укладываться в грамматику элемент за
// элементом, давать ровно столько каналов, сколько элементов, сериализоваться
// обратно в исходную строку и нести верную подпись там, где модель подписи её
// требует: у пары — всегда, у приватного канала — при verify (FR-02–FR-06).
func FuzzParseChannelID(f *testing.F) {
	f.Add(labPriv, false)
	f.Add(labPriv+"."+labSigPriv, true)
	f.Add(labPriv+":"+labPub+"."+labSigPair, true)
	f.Add(labPriv+":"+labPub+"."+labSigPair, false)
	f.Add(labPriv+":"+labPub+"."+labSigPriv, false)
	f.Add(labPriv+"."+labSigPriv+"/"+labPriv+":"+labPub+"."+labSigPair, true)
	f.Add(strings.ToUpper(labPriv), false)
	f.Add(labPriv+"/", false)
	f.Add(labPriv+"."+strings.Repeat("0", 33), true)
	f.Add("00000000000000000000000000000000", false)

	f.Fuzz(func(t *testing.T, raw string, verify bool) {
		v, err := NewVerifier("sha1", []byte(labKey))
		if err != nil {
			t.Fatalf("конструктор Verifier: %v", err)
		}
		refs, err := v.ParseChannelID(raw, verify)
		if err != nil {
			if refs != nil {
				t.Fatalf("отказ разбора вернул непустой список каналов для %q", raw)
			}
			return
		}

		parts := strings.Split(raw, "/")
		if len(parts) != len(refs) {
			t.Fatalf("каналов %d, а элементов %d в %q", len(refs), len(parts), raw)
		}
		for _, c := range []byte(raw) {
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') && c != ':' && c != '.' && c != '/' {
				t.Fatalf("принят символ %q в %q: верхний регистр и прочее обязаны отвергаться (FR-02)", c, raw)
			}
		}
		for i, p := range parts {
			m := fuzzElemRe.FindStringSubmatch(p)
			if m == nil {
				t.Fatalf("элемент %q принят вне грамматики", p)
			}
			back := refs[i].Private.Hex()
			if refs[i].HasPublic {
				back += ":" + refs[i].Public.Hex()
			}
			if m[3] != "" {
				back += "." + m[3]
			}
			if back != p {
				t.Fatalf("канал %d сериализуется в %q, а пришёл %q", i, back, p)
			}
			if refs[i].HasPublic != (m[2] != "") {
				t.Fatalf("HasPublic не совпадает с наличием публичной части в %q", p)
			}
			switch {
			case m[2] != "":
				if m[3] != fuzzSig(m[1]+":"+m[2]) {
					t.Fatalf("пара принята без верной подписи: %q", p)
				}
			case verify:
				if m[3] != fuzzSig(m[1]) {
					t.Fatalf("приватный канал принят при verify без верной подписи: %q", p)
				}
			}
		}
	})
}

// Идентификатор канала переживает круг «строка → ID → строка» и «ID → байты
// → ID» без потерь: принятая строка и есть каноническая форма.
func FuzzParseID(f *testing.F) {
	f.Add(labPriv)
	f.Add(strings.ToUpper(labPriv))
	f.Add("")

	f.Fuzz(func(t *testing.T, s string) {
		id, err := ParseID(s)
		if err != nil {
			return
		}
		if id.Hex() != s {
			t.Fatalf("круг строка → ID → строка: %q стал %q", s, id.Hex())
		}
		got, err := IDFromBytes(id.Bytes())
		if err != nil || got != id {
			t.Fatalf("круг ID → байты → ID не сошёлся для %q: %v", s, err)
		}
	})
}

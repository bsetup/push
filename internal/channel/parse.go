package channel

import (
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
)

// Грамматика элемента CHANNEL_ID — дословно регулярка оригинала
// (docs/compatibility.md §3.1): privateId[':' publicId]['.' signature].
var channelRe = regexp.MustCompile(`^([a-f0-9]{32})(?::([a-f0-9]{32}))?(?:\.([a-f0-9]{32,128}))?$`)

// ParseChannelID разбирает значение query-параметра CHANNEL_ID и проверяет
// подписи. verifySignature=false соответствует доверенным маршрутам (/pub/);
// подпись пары private:public проверяется всегда, вне зависимости от
// verifySignature (FR-06). Подпись одиночного приватного канала при
// verifySignature=false не проверяется, даже если прислана, — поведение
// оригинала воспроизводится, а не чинится. Любая ошибка отбрасывает весь
// список (FR-03); сами идентификаторы в текст ошибки не попадают — знание
// приватного id равно праву читать канал.
func (v *Verifier) ParseChannelID(raw string, verifySignature bool) ([]Ref, error) {
	if raw == "" {
		return nil, fmt.Errorf("%w: пустой список каналов", ErrWrongChannelID)
	}

	// Элементы перебираются по одному, без среза частей и без ёмкости по числу
	// разделителей: их число задаёт клиент, и строка из одних «/» на потолке
	// заголовков стоила бы десятков мегабайт ещё до отказа на первом элементе
	// (СК-121). Срез каналов растёт только принятыми элементами.
	var refs []Ref
	i := 0
	for part := range strings.SplitSeq(raw, "/") {
		m := channelRe.FindStringSubmatch(part)
		if m == nil {
			return nil, fmt.Errorf("%w: элемент %d не соответствует грамматике", ErrWrongChannelID, i+1)
		}
		privHex, pubHex, sigHex := m[1], m[2], m[3]

		switch {
		case pubHex != "":
			if sigHex == "" || !v.validHex([]byte(privHex+":"+pubHex), sigHex) {
				return nil, fmt.Errorf("%w: подпись пары private:public элемента %d не сошлась", ErrWrongChannelID, i+1)
			}
		case verifySignature:
			if sigHex == "" || !v.validHex([]byte(privHex), sigHex) {
				return nil, fmt.Errorf("%w: подпись приватного канала элемента %d не сошлась", ErrWrongChannelID, i+1)
			}
		}

		ref, err := newRef(privHex, pubHex)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrWrongChannelID, err)
		}
		refs = append(refs, ref)
		i++
	}
	return refs, nil
}

// Diagnostic отвечает, подписан ли хоть один канал списка диагностическим
// ключом (FR-53). Спрашивается на пути отказа, а не на каждом запросе:
// единственный эффект пометки — подавление записи в лог о превышении
// max_payload, и считать её заранее незачем.
//
// Грамматика здесь не проверяется: элемент, ей не соответствующий, просто
// пропускается — решение о самом отказе принимает разбор, а не пометка.
func (v *Verifier) Diagnostic(raw string) bool {
	if len(v.test) == 0 || raw == "" {
		return false
	}
	for part := range strings.SplitSeq(raw, "/") {
		m := channelRe.FindStringSubmatch(part)
		if m == nil || m[3] == "" {
			continue
		}
		signed := m[1]
		if m[2] != "" {
			signed = m[1] + ":" + m[2]
		}
		want, err := hex.DecodeString(m[3])
		if err != nil {
			continue
		}
		if v.testValid([]byte(signed), want) {
			return true
		}
	}
	return false
}

// newRef собирает Ref из hex-групп, уже прошедших грамматику; ошибка здесь
// недостижима, но глотать её молча нельзя (NFR-13).
func newRef(privHex, pubHex string) (Ref, error) {
	var (
		ref Ref
		err error
	)
	if ref.Private, err = ParseID(privHex); err != nil {
		return Ref{}, err
	}
	if pubHex != "" {
		if ref.Public, err = ParseID(pubHex); err != nil {
			return Ref{}, err
		}
		ref.HasPublic = true
	}
	return ref, nil
}

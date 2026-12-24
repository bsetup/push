package channel

import (
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
)

var channelRe = regexp.MustCompile(`^([a-f0-9]{32})(?::([a-f0-9]{32}))?(?:\.([a-f0-9]{32,128}))?$`)

// ParseChannelID всегда проверяет подпись пары, даже при verifySignature=false.
// При verifySignature=false подпись одиночного канала не проверяется (FR-06).
// Ошибки не раскрывают ID: знание приватного ID даёт право читать канал.
func (v *Verifier) ParseChannelID(raw string, verifySignature bool) ([]Ref, error) {
	if raw == "" {
		return nil, fmt.Errorf("%w: пустой список каналов", ErrWrongChannelID)
	}

	// Не выделяем память по числу разделителей: это число задаёт клиент.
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

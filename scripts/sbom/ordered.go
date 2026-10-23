package main

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// object — объект JSON с порядком ключей документа: encoding/json разбирает
// объект в map и при выводе сортирует ключи, а SBOM после нормализации обязан
// совпасть с выводом генератора во всём, кроме убранных хешей.
type object []member

type member struct {
	key   string
	value any
}

func (o object) get(key string) any {
	for _, m := range o {
		if m.key == key {
			return m.value
		}
	}
	return nil
}

func (o object) without(key string) object {
	kept := make(object, 0, len(o))
	for _, m := range o {
		if m.key != key {
			kept = append(kept, m)
		}
	}
	return kept
}

// MarshalJSON пишет объект компактно; отступы и экранирование HTML расставляет
// json.Encoder — так же, как генератору.
func (o object) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, m := range o {
		if i > 0 {
			b.WriteByte(',')
		}
		key, err := json.Marshal(m.key)
		if err != nil {
			return nil, err
		}
		value, err := json.Marshal(m.value)
		if err != nil {
			return nil, err
		}
		b.Write(key)
		b.WriteByte(':')
		b.Write(value)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// parse читает одно значение JSON: object, []any, string, json.Number, bool
// или nil.
func parse(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return tok, nil
	}
	switch delim {
	case '{':
		o := object{}
		for dec.More() {
			k, err := dec.Token()
			if err != nil {
				return nil, err
			}
			key, ok := k.(string)
			if !ok {
				return nil, fmt.Errorf("ключ объекта — не строка: %v", k)
			}
			v, err := parse(dec)
			if err != nil {
				return nil, err
			}
			o = append(o, member{key: key, value: v})
		}
		_, err := dec.Token() // }
		return o, err
	case '[':
		list := []any{}
		for dec.More() {
			v, err := parse(dec)
			if err != nil {
				return nil, err
			}
			list = append(list, v)
		}
		_, err := dec.Token() // ]
		return list, err
	}
	return nil, fmt.Errorf("неожиданный разделитель %v", delim)
}

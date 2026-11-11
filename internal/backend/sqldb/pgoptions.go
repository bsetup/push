package sqldb

import "strings"

// Параметры сессии PostgreSQL, которые оператор уже задал сам. Вынесено из
// connect.go по сущности: разбор строки options стартового пакета — своя
// грамматика.

// pgParamSet отвечает, задал ли оператор параметр сессии name: отдельным
// параметром строки подключения или строкой options (в адресе либо
// переменной PGOPTIONS — pgx кладёт её туда же). Умолчание драйвера в таком
// случае не ставится: PostgreSQL применяет отдельные параметры стартового
// пакета после options (process_startup_options), и умолчание молча
// перекрыло бы заданное оператором. Имена параметров PostgreSQL не различают
// регистра.
func pgParamSet(params map[string]string, name string) bool {
	for key := range params {
		if strings.EqualFold(key, name) {
			return true
		}
	}
	return pgOptionsSet(params["options"], name)
}

// pgOptionsSet отвечает, называет ли строка options параметр name. Формы те
// же, что у сервера: `-c имя=значение`, `-cимя=значение`, `--имя=значение`;
// дефис в имени равен подчёркиванию (ParseLongOption).
func pgOptionsSet(options, name string) bool {
	words := pgSplitOptions(options)
	for i := 0; i < len(words); i++ {
		var setting string
		switch w := words[i]; {
		case w == "-c" && i+1 < len(words):
			i++
			setting = words[i]
		case strings.HasPrefix(w, "--"):
			setting = w[2:]
		case strings.HasPrefix(w, "-c"):
			setting = w[2:]
		default:
			continue
		}
		key, _, _ := strings.Cut(setting, "=")
		if strings.EqualFold(strings.ReplaceAll(key, "-", "_"), name) {
			return true
		}
	}
	return false
}

// pgSplitOptions делит строку options на слова, как pg_split_opts: пробельный
// знак разделяет, «\» экранирует следующий знак.
func pgSplitOptions(s string) []string {
	var (
		words   []string
		b       strings.Builder
		word    bool
		escaped bool
	)
	for _, r := range s {
		switch {
		case escaped:
			b.WriteRune(r)
			escaped = false
		case r == '\\':
			escaped, word = true, true
		case r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\f' || r == '\v':
			if word {
				words = append(words, b.String())
				b.Reset()
				word = false
			}
		default:
			b.WriteRune(r)
			word = true
		}
	}
	if word {
		words = append(words, b.String())
	}
	return words
}

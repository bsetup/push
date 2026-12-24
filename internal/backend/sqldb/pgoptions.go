package sqldb

import "strings"

// Параметры пакета перекрывают options PostgreSQL, включая PGOPTIONS.
func pgParamSet(params map[string]string, name string) bool {
	for key := range params {
		if strings.EqualFold(key, name) {
			return true
		}
	}
	return pgOptionsSet(params["options"], name)
}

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

package redis

import (
	"context"

	goredis "github.com/redis/go-redis/v9"
)

// Скрипт партии исполняется одной попыткой go-redis (ADR-0059). Библиотека
// повторяет команду после обрыва, срока чтения, отказа подключения, LOADING и
// READONLY и отдаёт ошибку последней попытки. Первая попытка могла исполнить
// скрипт и потерять ответ, а следующие получить отказ подключения: classify
// приняла бы его за «команда не уходила», и ядро повторило бы записанную
// партию по одному, оставив в истории копию с новыми mid. С одной попыткой
// ошибка принадлежит единственной отправке, и classify верна. Чтения и прочие
// команды повторы сохраняют.
//
// У клиента Redis Cluster тот же NoRetry читает и цикл переадресации
// (ClusterClient.process, v9.23.0): MOVED, ASK, READONLY и закрытый пул он
// повторяет на другом узле — на прежнем скрипт не исполнялся, — а обрыв после
// отправки не повторяет (ADR-0082). При ASK скрипт идёт конвейером с ASKING,
// и конвейер с командой NoRetry go-redis тоже не повторяет.
//
// Отключение повтора держится на контракте go-redis, который библиотека
// объявляет, но не обещает стабильным: метод NoRetry интерфейса Cmder
// («команду не повторять после сбоя»). Если обновление go-redis его сломает,
// покраснеет TestCommitWithLostReplyIsUncertain.

// onceScripter исполняет EVAL и EVALSHA одной попыткой; Script.Run поверх
// него сохраняет переход EVALSHA → EVAL на NOSCRIPT — отказ, после которого
// скрипт не исполнялся.
type onceScripter struct{ goredis.UniversalClient }

func (o onceScripter) Eval(ctx context.Context, script string, keys []string, args ...any) *goredis.Cmd {
	return o.once(ctx, "eval", script, keys, args)
}

func (o onceScripter) EvalSha(ctx context.Context, sha1 string, keys []string, args ...any) *goredis.Cmd {
	return o.once(ctx, "evalsha", sha1, keys, args)
}

// once собирает команду тем же порядком аргументов, что go-redis
// (имя, скрипт или хеш, число ключей, ключи, аргументы), и исполняет её без
// повтора.
func (o onceScripter) once(ctx context.Context, name, payload string, keys []string, args []any) *goredis.Cmd {
	all := make([]any, 0, 3+len(keys)+len(args))
	all = append(all, name, payload, len(keys))
	for _, key := range keys {
		all = append(all, key)
	}
	all = append(all, args...)
	cmd := goredis.NewCmd(ctx, all...)
	if len(keys) > 0 {
		cmd.SetFirstKeyPos(3)
	}
	// Ошибка исполнения остаётся в самой команде.
	_ = o.Process(ctx, onceCmd{cmd})
	return cmd
}

// onceCmd — команда, которую go-redis не повторяет: разрешён лишь повтор до
// записи в сокет, когда команда точно не уходила.
type onceCmd struct{ *goredis.Cmd }

// NoRetry запрещает повтор после сбоя.
func (onceCmd) NoRetry() bool { return true }

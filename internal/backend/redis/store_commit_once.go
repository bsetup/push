package redis

import (
	"context"

	goredis "github.com/redis/go-redis/v9"
)

// Повтор после потерянного ответа может скрыть успешную запись и привести
// к дублированию партии (ADR-0059). NoRetry также запрещает повтор ASK
// конвейера go-redis; безопасные MOVED/ASK перенаправления сохраняются.

// onceScripter допускает EVAL после NOSCRIPT: скрипт ещё не исполнялся.
type onceScripter struct{ goredis.UniversalClient }

func (o onceScripter) Eval(ctx context.Context, script string, keys []string, args ...any) *goredis.Cmd {
	return o.once(ctx, "eval", script, keys, args)
}

func (o onceScripter) EvalSha(ctx context.Context, sha1 string, keys []string, args ...any) *goredis.Cmd {
	return o.once(ctx, "evalsha", sha1, keys, args)
}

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
	_ = o.Process(ctx, onceCmd{cmd})
	return cmd
}

// onceCmd разрешает повтор только до записи в сокет.
type onceCmd struct{ *goredis.Cmd }

func (onceCmd) NoRetry() bool { return true }

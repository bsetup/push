package redis

import goredis "github.com/redis/go-redis/v9"

// commitSource — партия Commit одним скриптом (ADR-0040): Redis исполняет EVAL
// целиком, не перемежая его другими командами, поэтому читатель видит партию
// целиком или не видит вовсе, а mid соседнего клиента выдаются после неё.
//
// Ошибка в середине скрипта не откатывает сделанное — у Redis нет отката.
// Поэтому всё, что может отказать по данным, проверяется до первой записи:
// типы ключей, состояние и предел счётчика. Отказ проверки — ответ с меткой
// BSPUSH-REFUSED: не записано ничего. Записи идут под pcall, и отказ после
// первой из них — ответ с меткой BSPUSH-PARTIAL. Первой пишется строка
// счётчика: mid, выданные партии, сгорают и никому больше не достаются, так
// что повтор сообщений по одному получит новые mid, бо́льшие сгоревших, и не
// столкнётся с недописанными строками.
//
// Последней пишется метка вызова: go-redis повторяет команду, если соединение
// оборвалось или чтение ответа не уложилось в свой срок (ReadTimeout короче
// op_timeout), и второй прогон скрипта выдал бы партии новые mid, оставив в
// истории копию первой. Метка возвращает повтору ответ первого прогона.
//
// KEYS[1] — счётчик арендатора, KEYS[2] — реестр тел, KEYS[3] — реестр
// индексов каналов, KEYS[4] — метка вызова, KEYS[5..] — индексы каналов
// партии без повторов. Ключи тел складываются в скрипте: их имя несёт mid,
// который здесь же и выдаётся.
//
// ARGV[1] — секунда mid (отрицательная — часы сервера, TIME), ARGV[2] — часы
// драйвера в секундах, ARGV[3] — срок индекса канала в мс, ARGV[4] и ARGV[5] —
// начало и конец ключа тела, ARGV[6] — размер партии, ARGV[7] — срок метки
// вызова в мс; дальше по каждому записываемому сообщению: номер в партии (с
// нуля), срок в секундах, тело, число индексов и их номера в KEYS.
//
// Отвечает парой {секунда, первое значение счётчика}. Числа Lua — double:
// счётчик точен до 2⁵³ ≈ 9·10¹⁵, и предел шестнадцати цифр (ADR-0020) за этой
// границей проверяется приближённо.
const commitSource = `
local done = redis.call('GET', KEYS[4])
if done then
	local at = string.find(done, ':', 1, true)
	return {tonumber(string.sub(done, 1, at - 1)), tonumber(string.sub(done, at + 1))}
end

local function refuse(why)
	return redis.error_reply('BSPUSH-REFUSED ' .. why)
end

local kind = redis.call('TYPE', KEYS[1]).ok
if kind ~= 'hash' and kind ~= 'none' then
	return refuse('ключ счётчика ' .. KEYS[1] .. ' — ' .. kind)
end
for i = 2, #KEYS do
	if i ~= 4 then
		kind = redis.call('TYPE', KEYS[i]).ok
		if kind ~= 'zset' and kind ~= 'none' then
			return refuse('ключ ' .. KEYS[i] .. ' — ' .. kind)
		end
	end
end

local now = tonumber(ARGV[1])
if now < 0 then
	now = tonumber(redis.call('TIME')[1])
end
local n = tonumber(ARGV[6])
local last = redis.call('HGET', KEYS[1], 's')
local count = redis.call('HGET', KEYS[1], 'n')
local sec, base
if not last and not count then
	-- Свежий счётчик — на секунду вперёд: Redis, очищенный в ту же секунду,
	-- что и последняя выдача, иначе выдал бы mid меньше уже разосланных
	-- курсоров (П5-06, FR-32).
	sec, base = now + 1, 0
else
	sec, base = tonumber(last), tonumber(count)
	if sec == nil or base == nil then
		return refuse('счётчик испорчен: s=' .. tostring(last) .. ', n=' .. tostring(count))
	end
	-- Перевод часов назад: секундная часть замирает на предыдущем
	-- максимуме, монотонность держит счётчик (ADR-0002).
	if now > sec then
		sec = now
	end
end
if base + n > 9999999999999999 then
	return refuse('счётчик исчерпан: ' .. string.format('%d + %d', base, n))
end

local driverNow = tonumber(ARGV[2])
local dirty = false
local function apply()
	redis.call('HSET', KEYS[1], 's', sec)
	dirty = true
	redis.call('HINCRBY', KEYS[1], 'n', n)
	local touched = {}
	local at = 8
	while at <= #ARGV do
		local mid = string.format('%010d%016d', sec, base + tonumber(ARGV[at]) + 1)
		local expiresAt = sec + tonumber(ARGV[at + 1])
		local body = ARGV[4] .. mid .. ARGV[5]
		redis.call('SET', body, ARGV[at + 2], 'EX', math.max(1, expiresAt - driverNow))
		redis.call('ZADD', KEYS[2], expiresAt, body)
		local k = tonumber(ARGV[at + 3])
		for j = 1, k do
			local idx = tonumber(ARGV[at + 3 + j])
			redis.call('ZADD', KEYS[idx], 0, mid)
			if not touched[idx] then
				-- Срок и запись в реестре — сразу за первой ссылкой: при
				-- обрыве посередине ни один записанный ключ не остаётся без
				-- уборщика и без сборщика мусора.
				touched[idx] = true
				redis.call('PEXPIRE', KEYS[idx], ARGV[3])
				redis.call('ZADD', KEYS[3], driverNow, KEYS[idx])
			end
		end
		at = at + 4 + k
		-- [шов теста: обрыв посреди записей]
	end
	redis.call('SET', KEYS[4], string.format('%d:%d', sec, base + 1), 'PX', ARGV[7])
end

local ok, err = pcall(apply)
if not ok then
	local why = type(err) == 'table' and err.err or tostring(err)
	if dirty then
		return redis.error_reply('BSPUSH-PARTIAL ' .. why)
	end
	return redis.error_reply('BSPUSH-REFUSED ' .. why)
end
return {sec, base + 1}
`

// newCommitScript — скрипт партии.
func newCommitScript() *goredis.Script { return goredis.NewScript(commitSource) }

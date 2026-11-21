package redis

import goredis "github.com/redis/go-redis/v9"

// commitSource — партия Commit одним скриптом (ADR-0040): Redis исполняет EVAL
// целиком, не перемежая его другими командами, поэтому читатель видит партию
// целиком или не видит её, а mid чужой партии в её диапазон не вклиниваются.
//
// Ошибка в середине скрипта не откатывает сделанное: у Redis нет отката.
// Поэтому всё, что может отказать по данным, проверяется до первой записи:
// типы ключей, состояние и предел счётчика. Отказ проверки — ответ с меткой
// BSPUSH-REFUSED: не записано ничего. Записи идут под pcall, и отказ после
// первой из них — ответ с меткой BSPUSH-PARTIAL. Первой пишется строка
// счётчика: mid, выданные партии, сгорают и никому больше не достаются, так
// что повтор сообщений по одному получит новые mid, бо́льшие сгоревших, и не
// столкнётся с недописанными строками.
//
// Последней пишется метка вызова: второй прогон того же вызова выдал бы
// партии новые mid, оставив в истории копию первой, а метка возвращает ему
// ответ первого прогона. Библиотека скрипт партии не повторяет (ADR-0059),
// и метка — вторая линия на случай, если повтор вернётся с обновлением
// go-redis.
//
// KEYS[1] — счётчик арендатора, KEYS[2] — реестр тел, KEYS[3] — реестр
// индексов каналов, KEYS[4] — метка вызова, KEYS[5..] — индексы каналов
// партии без повторов. Ключи тел складываются в скрипте: их имя несёт mid,
// который здесь же и выдаётся, поэтому в KEYS их нет. Все ключи, и
// объявленные, и тела, — в слоте арендатора (keys.go, ADR-0082).
//
// ARGV[1] — секунда mid (отрицательная — часы сервера, TIME), ARGV[2] — часы
// драйвера в секундах, ARGV[3] — срок индекса канала в мс, ARGV[4] — начало
// ключа тела, ARGV[5] — размер партии, ARGV[6] — срок метки вызова в мс,
// ARGV[7] — срок реестров сборщика мусора в мс; дальше по каждому
// записываемому сообщению: номер в партии (с нуля), срок в секундах, тело,
// число индексов и их номера в KEYS.
//
// Скрипт отвечает парой {секунда, первое значение счётчика шестнадцатью
// цифрами}. Числа Lua — double, точные лишь до 2⁵³ ≈ 9·10¹⁵, поэтому скрипт
// держит счётчик двумя половинами по восемь цифр: сложение половин и перенос
// точны, и предел шестнадцати цифр (ADR-0020) проверяется точно. Первое
// значение уходит строкой. Сам счётчик приращает HINCRBY целым на сервере.
// Счётчик не канонического целого вида («1.5», «1e3», «007») испорчен:
// tonumber принял бы такое значение, а HINCRBY отказал бы после записи
// секунды, поэтому отказ идёт до первой записи.
const commitSource = `
local done = redis.call('GET', KEYS[4])
if done then
	local at = string.find(done, ':', 1, true)
	return {tonumber(string.sub(done, 1, at - 1)), string.sub(done, at + 1)}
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
			-- Имя индекса несёт id канала, а отказ уходит в журнал: индекс
			-- назван номером в партии.
			if i > 4 then
				return refuse('индекс канала №' .. (i - 4) .. ' партии — ' .. kind)
			end
			return refuse('ключ ' .. KEYS[i] .. ' — ' .. kind)
		end
	end
end

-- canonical — целое в каноническом виде Redis: «0» или цифры без ведущего
-- нуля. Другого вида HINCRBY не примет.
local function canonical(v)
	return v == '0' or (v ~= false and string.match(v, '^[1-9]%d*$') ~= nil)
end

local now = tonumber(ARGV[1])
if now < 0 then
	now = tonumber(redis.call('TIME')[1])
end
local n = tonumber(ARGV[5])
local last = redis.call('HGET', KEYS[1], 's')
local count = redis.call('HGET', KEYS[1], 'n')
local sec, hi, lo
if not last and not count then
	-- Свежий счётчик — на секунду вперёд: Redis, очищенный в ту же секунду,
	-- что и последняя выдача, иначе выдал бы mid меньше уже разосланных
	-- курсоров (FR-32).
	sec, hi, lo = now + 1, 0, 0
else
	if not canonical(last) or not canonical(count) or #last > 10 or #count > 16 then
		return refuse('счётчик испорчен: s=' .. tostring(last) .. ', n=' .. tostring(count))
	end
	local digits = string.rep('0', 16 - #count) .. count
	sec, hi, lo = tonumber(last), tonumber(string.sub(digits, 1, 8)), tonumber(string.sub(digits, 9, 16))
	-- Перевод часов назад: секундная часть замирает на предыдущем
	-- максимуме, монотонность держит счётчик (ADR-0002).
	if now > sec then
		sec = now
	end
end

-- counterAt — счётчик + k шестнадцатью цифрами или nil за их пределом.
local function counterAt(k)
	local l = lo + k
	local h = hi + math.floor(l / 100000000)
	if h >= 100000000 then
		return nil
	end
	return string.format('%08d%08d', h, l % 100000000)
end
if n < 1 or n >= 100000000 or not counterAt(n) then
	return refuse('счётчик исчерпан: ' .. string.format('%08d%08d', hi, lo) .. ' + ' .. tostring(n))
end

local driverNow = tonumber(ARGV[2])
local dirty = false
local function apply()
	redis.call('HSET', KEYS[1], 's', sec)
	dirty = true
	redis.call('HINCRBY', KEYS[1], 'n', n)
	local touched = {}
	-- listed и indexed — у реестра тел и реестра индексов уже стоит срок.
	local listed, indexed = false, false
	local at = 8
	while at <= #ARGV do
		local mid = string.format('%010d', sec) .. counterAt(tonumber(ARGV[at]) + 1)
		local expiresAt = sec + tonumber(ARGV[at + 1])
		local body = ARGV[4] .. mid
		redis.call('SET', body, ARGV[at + 2], 'EX', math.max(1, expiresAt - driverNow))
		redis.call('ZADD', KEYS[2], expiresAt, body)
		if not listed then
			-- Срок реестра — сразу за первой записью в него, по той же
			-- причине, что у индексов ниже.
			listed = true
			redis.call('PEXPIRE', KEYS[2], ARGV[7])
		end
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
				if not indexed then
					indexed = true
					redis.call('PEXPIRE', KEYS[3], ARGV[7])
				end
			end
		end
		at = at + 4 + k
		-- [шов теста: обрыв посреди записей]
	end
	redis.call('SET', KEYS[4], string.format('%d:', sec) .. counterAt(1), 'PX', ARGV[6])
end

local ok, err = pcall(apply)
if not ok then
	local why = type(err) == 'table' and err.err or tostring(err)
	if dirty then
		return redis.error_reply('BSPUSH-PARTIAL ' .. why)
	end
	return redis.error_reply('BSPUSH-REFUSED ' .. why)
end
return {sec, counterAt(1)}
`

// newCommitScript — скрипт партии.
func newCommitScript() *goredis.Script { return goredis.NewScript(commitSource) }

package redisoutbox

import "github.com/redis/go-redis/v9"

var (
	enqueueScript = redis.NewScript(`
local existing = redis.call('GET', KEYS[1])
if existing then return {1, 0} end

local len = redis.call('LLEN', KEYS[4])
if tonumber(ARGV[5]) > 0 and len >= tonumber(ARGV[5]) then
  return {-1, 0}
end

local seq = redis.call('INCR', KEYS[2])
local r, e = pcall(redis.call, 'RPUSH', KEYS[4], seq .. '|' .. ARGV[1])
if not r then return redis.error_reply('outbox rpush: ' .. tostring(e)) end

r, e = pcall(redis.call, 'HSET', KEYS[3],
  'j', ARGV[2], 'shard', ARGV[3], 'seq', seq,
  'attempts', 0, 'epoch', ARGV[6], 'enqueued_at', ARGV[7])
if not r then
  redis.call('RPOP', KEYS[4])
  return redis.error_reply('outbox hset: ' .. tostring(e))
end
redis.call('PEXPIRE', KEYS[3], ARGV[4])

local added = false
local n = redis.call('LLEN', KEYS[4])
if n == 1 then
  r, e = pcall(redis.call, 'ZADD', KEYS[5], seq, ARGV[3])
  if not r then
    redis.call('DEL', KEYS[3])
    redis.call('RPOP', KEYS[4])
    return redis.error_reply('outbox zadd: ' .. tostring(e))
  end
  added = true
end

r, e = pcall(redis.call, 'SET', KEYS[1], '1', 'PX', ARGV[8])
if not r then
  redis.call('DEL', KEYS[3])
  redis.call('RPOP', KEYS[4])
  if added then redis.call('ZREM', KEYS[5], ARGV[3]) end
  return redis.error_reply('outbox dedup: ' .. tostring(e))
end
return {0, seq}
`)

	emptyShardScript = redis.NewScript(`
local head = redis.call('LINDEX', KEYS[1], 0)
if not head then
  redis.call('ZREM', KEYS[2], ARGV[1])
  return 0
end
local sep = string.find(head, '|', 1, true)
if sep then
  redis.call('ZADD', KEYS[2], tonumber(string.sub(head, 1, sep - 1)), ARGV[1])
end
return 1
`)

	requeueScript = redis.NewScript(`
local entries = redis.call('XRANGE', KEYS[1], ARGV[1], ARGV[1])
if #entries == 0 then return 0 end

local seq = redis.call('INCR', KEYS[3])
local entry = seq .. '|' .. ARGV[2]
local len = redis.call('LLEN', KEYS[5])
redis.call('RPUSH', KEYS[5], entry)
redis.call('HSET', KEYS[4],
  'j', ARGV[4], 'shard', ARGV[3], 'seq', seq,
  'attempts', 0, 'epoch', ARGV[7], 'enqueued_at', ARGV[8])
redis.call('PEXPIRE', KEYS[4], ARGV[5])
if len == 0 then
  redis.call('ZADD', KEYS[6], seq, ARGV[3])
end
redis.call('SET', KEYS[2], '1', 'PX', ARGV[6])
redis.call('XDEL', KEYS[1], ARGV[1])
return 1
`)

	claimTurnScript = redis.NewScript(`
local cur = redis.call('GET', KEYS[1])
if not cur then
  redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[3])
  return 1
end
if cur == ARGV[1] then
  redis.call('PEXPIRE', KEYS[1], ARGV[3])
  return 1
end

local p1 = string.find(cur, '|', 1, true)
local p2 = p1 and string.find(cur, '|', p1 + 1, true)
local curEpoch = 0
local curInstance = ''
if p1 and p2 then
  curInstance = string.sub(cur, 1, p1 - 1)
  curEpoch = tonumber(string.sub(cur, p1 + 1, p2 - 1)) or 0
end
-- Same process retrying the same account epoch may reclaim a turn whose
-- release failed during a Redis outage.
if curInstance == ARGV[4] and curEpoch == tonumber(ARGV[2]) then
  redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[3])
  return 1
end
if tonumber(ARGV[2]) > curEpoch then
  redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[3])
  return 2
end
return 0
`)

	renewTurnScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
  return redis.call('PEXPIRE', KEYS[1], ARGV[2])
end
return 0
`)

	releaseTurnScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
  return redis.call('DEL', KEYS[1])
end
return 0
`)

	finishHeadScript = redis.NewScript(`
if redis.call('GET', KEYS[4]) ~= ARGV[3] then
  return -1
end
local head = redis.call('LINDEX', KEYS[1], 0)
if not head then return 0 end
local sep = string.find(head, '|', 1, true)
if not sep or string.sub(head, sep + 1) ~= ARGV[1] then
  return 0
end

redis.call('LPOP', KEYS[1])
redis.call('DEL', KEYS[2])

local nxt = redis.call('LINDEX', KEYS[1], 0)
if not nxt then
  redis.call('ZREM', KEYS[3], ARGV[2])
else
  local nsep = string.find(nxt, '|', 1, true)
  if nsep then
    redis.call('ZADD', KEYS[3], tonumber(string.sub(nxt, 1, nsep - 1)), ARGV[2])
  end
end
return 1
`)

	recordFailureScript = redis.NewScript(`
if redis.call('GET', KEYS[2]) ~= ARGV[4] then
  return -1
end
if redis.call('EXISTS', KEYS[1]) == 1 then
  redis.call('HSET', KEYS[1], 'attempts', ARGV[1], 'err', ARGV[2], 'notbefore', ARGV[3])
  return 1
end
return 0
`)

	deadLetterScript = redis.NewScript(`
if redis.call('GET', KEYS[5]) ~= ARGV[9] then
  return -1
end
local head = redis.call('LINDEX', KEYS[1], 0)
if not head then return 0 end
local sep = string.find(head, '|', 1, true)
if not sep or string.sub(head, sep + 1) ~= ARGV[1] then
  return 0
end

local f = redis.call('HMGET', KEYS[2], 'j', 'seq', 'enqueued_at')
local json, seq, enqAt = f[1], f[2], f[3]

redis.call('LPOP', KEYS[1])
redis.call('DEL', KEYS[2])

local nxt = redis.call('LINDEX', KEYS[1], 0)
if not nxt then
  redis.call('ZREM', KEYS[3], ARGV[2])
else
  local nsep = string.find(nxt, '|', 1, true)
  if nsep then
    redis.call('ZADD', KEYS[3], tonumber(string.sub(nxt, 1, nsep - 1)), ARGV[2])
  end
end

redis.call('XADD', KEYS[4], '*',
  'dedup', ARGV[1], 'shard', ARGV[2], 'json', json or '',
  'error', ARGV[3], 'attempts', ARGV[4], 'seq', seq or '',
  'enqueued_at', enqAt or '', 'dead_at', ARGV[5],
  'epoch', ARGV[6], 'owner', ARGV[7])
if tonumber(ARGV[8]) > 0 then
  redis.call('XTRIM', KEYS[4], 'MAXLEN', '~', ARGV[8])
end
return 1
`)
)

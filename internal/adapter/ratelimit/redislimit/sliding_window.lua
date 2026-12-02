-- Sliding window counter, run atomically by Redis (same math as ratelimit.Evaluate).
--
-- KEYS[1]  hash with the counters of one client + policy: idx, prev, curr
-- ARGV[1]  limit
-- ARGV[2]  window in milliseconds
--
-- Returns {allowed (1|0), remaining, retry_after_ms, reset_ms}.
--
-- Time comes from Redis (TIME), not from the API instances, so clock skew
-- between instances cannot change the counting. The whole read-decide-write
-- runs as one script: concurrent requests from any number of instances can
-- never let more than `limit` through.

local limit = tonumber(ARGV[1])
local window = tonumber(ARGV[2])

local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
local idx = math.floor(now / window)
local elapsed = now - idx * window

local state = redis.call('HMGET', KEYS[1], 'idx', 'prev', 'curr')
local stored = tonumber(state[1])
local prev = tonumber(state[2]) or 0
local curr = tonumber(state[3]) or 0

if stored == nil then
  prev, curr = 0, 0
elseif idx == stored + 1 then -- moved into the next window
  prev, curr = curr, 0
elseif idx > stored + 1 then  -- idle for more than a window
  prev, curr = 0, 0
end

local estimate = prev * (window - elapsed) / window + curr
local allowed, remaining, retry, reset

if estimate + 1 <= limit then
  curr = curr + 1
  allowed, remaining, retry, reset = 1, math.floor(limit - (estimate + 1)), 0, window - elapsed
else
  local wait
  if curr + 1 <= limit and prev > 0 then
    wait = (window - elapsed) - (limit - 1 - curr) * window / prev
  else
    wait = (window - elapsed) + window * (1 - (limit - 1) / curr)
  end
  wait = math.max(1, math.ceil(wait))
  allowed, remaining, retry, reset = 0, 0, wait, wait
end

redis.call('HSET', KEYS[1], 'idx', idx, 'prev', prev, 'curr', curr)
redis.call('PEXPIRE', KEYS[1], window * 2)
return {allowed, remaining, retry, reset}

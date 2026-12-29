package redisstore

// Command selectors for casScript (ARGV[1]).
const (
	cmdCAS = "cas"
	cmdCAD = "cad"
)

// casScript implements compare-and-swap / compare-and-delete atomically
// server-side. Derived from github.com/kvtools/redis v1.2.0 (Apache-2.0),
// with the comparison changed from the KVPair "LastIndex" JSON field to the
// RAW STORED BYTES: the chassis stores raw values, which never carry
// LastIndex, so upstream's cjson compare was nil==nil — vacuously true — and
// the "atomic" swap raced. Byte equality against the previous value is the
// compare the chassis/kv wrapper actually needs (it re-reads and retries on
// ErrKeyModified), and it needs no cjson.
//
// Scripts execute atomically in redis, so get-compare-set here is race-free.
// The error strings are load-bearing: runScript maps them to
// store.ErrKeyNotFound / store.ErrKeyModified by substring match.
//
// KEYS/ARGV must be treated as READONLY: Upstash's Lua sandbox rejects
// mutation ("Attempt to modify a readonly table"), unlike real Redis. That is
// why the upstream table.remove(ARGV)/unpack dispatch was replaced with
// explicit fixed-arity indexing.
const casScript = `
if #KEYS > 0 then error('No Keys should be provided') end
if #ARGV <= 0 then error('ARGV should be provided') end

local command_name = assert(ARGV[1], 'Must provide a command')

local setex = function(key, val, ex)
    if ex == "0" then
        return redis.call('set', key, val)
    end
    return redis.call('set', key, val, 'ex', ex)
end

-- cas(key, old, new, ttlSec): swap to $new only if the stored bytes == $old.
local cas = function(key, old, new, ttl)
    local cur = redis.call('get', key)
    if cur == false then
        error("redis: key is not found")
    end
    if cur ~= old then
        error("redis: value has been changed")
    end
    setex(key, new, ttl)
    return "OK"
end

-- cad(key, old): delete only if the stored bytes == $old.
local cad = function(key, old)
    local cur = redis.call('get', key)
    if cur == false then
        error("redis: key is not found")
    end
    if cur ~= old then
        error("redis: value has been changed")
    end
    redis.call('del', key)
    return "OK"
end

if command_name == 'cas' then
    return cas(ARGV[2], ARGV[3], ARGV[4], ARGV[5])
end
if command_name == 'cad' then
    return cad(ARGV[2], ARGV[3])
end
error('Unknown command ' .. command_name)
`

// msetScript sets every KEYS[i] to ARGV[2i-1] with an expiry of ARGV[2i]
// seconds ("0" = persistent) — kv/mset's batch as ONE script. Redis runs a
// script without interleaving any other command, so no reader ever sees part
// of a batch. Redis does not roll back a script that errors midway, but these
// SETs cannot fail on their arguments (SET overwrites a key of any type, and
// the arity is checked before the first write), so a partial batch would take
// the server itself failing mid-script. KEYS/ARGV are only read, never
// modified — see casScript on Upstash's read-only sandbox.
const msetScript = `
if #ARGV ~= 2 * #KEYS then error('mset: want a value and a ttl per key') end
for i = 1, #KEYS do
    local ex = ARGV[2 * i]
    if ex == "0" then
        redis.call('set', KEYS[i], ARGV[2 * i - 1])
    else
        redis.call('set', KEYS[i], ARGV[2 * i - 1], 'ex', ex)
    end
end
return #KEYS
`

// hashAddScript sets ARGV[1] to ARGV[2] in the hash KEYS[1] if the field is
// absent, while KEYS[1] and the hashes after it hold fewer than ARGV[3]
// fields in all ("0" or less: no limit). It returns 1 when it set it, 0 when
// the field was there, -1 when full. If it set it, KEYS[1] then expires in
// ARGV[4] milliseconds (absent or "0": its expiry is left alone). The check
// and the write are one step: redis runs a script without interleaving.
// KEYS/ARGV are only read.
const hashAddScript = `
if redis.call('hexists', KEYS[1], ARGV[1]) == 1 then return 0 end
local max = tonumber(ARGV[3])
if max > 0 then
    local n = 0
    for i = 1, #KEYS do n = n + redis.call('hlen', KEYS[i]) end
    if n >= max then return -1 end
end
redis.call('hset', KEYS[1], ARGV[1], ARGV[2])
if ARGV[4] and ARGV[4] ~= "0" then redis.call('pexpire', KEYS[1], ARGV[4]) end
return 1
`

// hashMoveScript removes ARGV[1] from the hash KEYS[1] and sets ARGV[2] to
// ARGV[3] in the hash KEYS[2]: both, or neither when ARGV[1] is absent. It
// returns 1 when it moved, else 0.
const hashMoveScript = `
if redis.call('hdel', KEYS[1], ARGV[1]) == 0 then return 0 end
redis.call('hset', KEYS[2], ARGV[2], ARGV[3])
return 1
`

// hashIncrScript adds ARGV[2] to the integer in field ARGV[1] of the hash
// KEYS[1], which then expires in ARGV[3] milliseconds ("0": its expiry is left
// alone); ARGV[4] "1" sets that only on a hash with no expiry. HINCRBY raising an error ends the script before the expiry moves.
// The result is read back as a string: Lua numbers are doubles, and would
// round an integer past 2^53.
const hashIncrScript = `
redis.call('hincrby', KEYS[1], ARGV[1], ARGV[2])
if ARGV[3] ~= "0" and (ARGV[4] ~= "1" or redis.call('pttl', KEYS[1]) < 0) then
    redis.call('pexpire', KEYS[1], ARGV[3])
end
return redis.call('hget', KEYS[1], ARGV[1])
`

// hashAllScript returns the length of the hash KEYS[1] and, when that is at
// most ARGV[1], its fields and values, flat.
const hashAllScript = `
local n = redis.call('hlen', KEYS[1])
if n > tonumber(ARGV[1]) then return {n, {}} end
return {n, redis.call('hgetall', KEYS[1])}
`

// incrScript adds ARGV[1] to the integer that chassis/kv stored at KEYS[1] as
// {"v":N} or {"v":N,"exp":unix}, and stores the sum the same way, byte for
// byte as chassis/kv would, so a chassis without this script reads and swaps
// it as its own. ARGV[2] is now: a value whose exp is not after it counts as
// 0, as does no value. ARGV[3] is the new exp and ARGV[4] the native expiry in
// seconds ("0" for both: persistent). ARGV[5] "1" keeps the exp of a value that
// counts and has one, with what is left of it as the native expiry. It returns the sum as a string, or false,
// with nothing written, for a value of any other form or where the numbers
// pass 2^53, beyond which Lua's doubles would round them.
const incrScript = `
local limit = 9007199254740992
local by = tonumber(ARGV[1])
local n = 0
local exp, ex = ARGV[3], ARGV[4]
local cur = redis.call('get', KEYS[1])
if cur then
    local v, rest = string.match(cur, '^{"v":(%-?%d+)(.*)$')
    if not v then return false end
    local live = true
    if rest ~= '}' then
        local old = string.match(rest, '^,"exp":(%d+)}$')
        if not old then return false end
        local left = tonumber(old) - tonumber(ARGV[2])
        live = left > 0
        if live and ARGV[5] == "1" then exp, ex = old, string.format('%.0f', left) end
    end
    if live then n = tonumber(v) end
end
local sum = n + by
if math.abs(n) >= limit or math.abs(by) >= limit or math.abs(sum) >= limit then return false end
local s = string.format('%.0f', sum)
if exp == "0" then
    redis.call('set', KEYS[1], '{"v":' .. s .. '}')
else
    redis.call('set', KEYS[1], '{"v":' .. s .. ',"exp":' .. exp .. '}', 'ex', ex)
end
return s
`

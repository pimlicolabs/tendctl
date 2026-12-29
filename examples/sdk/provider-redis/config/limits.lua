#!lua name=limits

-- Counts a call for the key, and says whether the minute has any left.
redis.register_function("allow", function(keys, args)
  local calls = redis.call("INCR", keys[1])
  if calls == 1 then
    redis.call("EXPIRE", keys[1], 60)
  end
  return calls <= tonumber(args[1]) and 1 or 0
end)

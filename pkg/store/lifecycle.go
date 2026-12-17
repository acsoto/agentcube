/*
Copyright The Volcano Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package store

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/volcano-sh/agentcube/pkg/common/types"
)

// storeSandboxLua atomically inserts a new sandbox only when the session key
// does not yet exist, then updates session:expiry and optional owner index.
const storeSandboxLua = `
if redis.call("SETNX", KEYS[1], ARGV[2]) == 0 then
	return 0
end
redis.call("ZADD", KEYS[2], tonumber(ARGV[3]), ARGV[1])
if KEYS[3] and KEYS[3] ~= "" then
	redis.call("SADD", KEYS[3], ARGV[1])
end
return 1
`

// rebindCreatingSandboxLua atomically updates the bound node of a creating
// session when its current status is creating and its bound node matches.
const rebindCreatingSandboxLua = `
local raw = redis.call("GET", KEYS[1])
if not raw then
	return 0
end
local obj = cjson.decode(raw)
if obj["status"] ~= "creating" then
	return -1
end
if (obj["nodeName"] or "") ~= ARGV[1] or (obj["sandboxNodeUid"] or "") ~= ARGV[2] then
	return -1
end
obj["nodeName"] = ARGV[3]
obj["nodeIP"] = ARGV[4]
obj["sandboxNodeUid"] = ARGV[5]
redis.call("SET", KEYS[1], cjson.encode(obj))
return 1
`

// activateSandboxLua atomically transitions a creating session to running,
// verifies node ownership and creation deadline, persists the full sandbox
// record, sets formal expiry, and initializes idle_expiry.
const activateSandboxLua = `
local raw = redis.call("GET", KEYS[1])
if not raw then
	return 0
end
local obj = cjson.decode(raw)
if obj["status"] ~= "creating" then
	return -1
end
if ARGV[2] ~= "" and (obj["nodeName"] or "") ~= ARGV[2] then
	return -1
end
if ARGV[3] ~= "" and (obj["sandboxNodeUid"] or "") ~= ARGV[3] then
	return -1
end
local curScore = redis.call("ZSCORE", KEYS[2], ARGV[1])
if not curScore or tonumber(curScore) <= tonumber(ARGV[4]) then
	return -1
end
redis.call("SET", KEYS[1], ARGV[5])
redis.call("ZADD", KEYS[2], tonumber(ARGV[6]), ARGV[1])
redis.call("ZADD", KEYS[3], tonumber(ARGV[7]), ARGV[1])
return 1
`

// beginSandboxDeletionLua atomically marks a session as deleting, optionally
// re-verifying that either expiry or idle_expiry is at or before now. It
// removes the session from session:idle_expiry and updates session:expiry to
// the next backoff retry timestamp.
const beginSandboxDeletionLua = `
local raw = redis.call("GET", KEYS[1])
if not raw then
	return "NOT_FOUND"
end
local obj = cjson.decode(raw)
local nowScore = tonumber(ARGV[2])
if ARGV[4] == "1" then
	local expScore = redis.call("ZSCORE", KEYS[2], ARGV[1])
	local idleScore = redis.call("ZSCORE", KEYS[3], ARGV[1])
	local expired = (expScore and tonumber(expScore) <= nowScore) or false
	local idleExpired = (idleScore and tonumber(idleScore) <= nowScore) or false
	if not expired and not idleExpired then
		return "CONFLICT"
	end
end
obj["status"] = "deleting"
local updated = cjson.encode(obj)
redis.call("SET", KEYS[1], updated)
redis.call("ZREM", KEYS[3], ARGV[1])
redis.call("ZADD", KEYS[2], tonumber(ARGV[3]), ARGV[1])
return "OK:" .. updated
`

func parseBeginDeleteResult(res string) (*types.SandboxInfo, error) {
	switch {
	case res == "NOT_FOUND":
		return nil, ErrNotFound
	case res == "CONFLICT":
		return nil, ErrConflict
	case strings.HasPrefix(res, "OK:"):
		var sb types.SandboxInfo
		if err := json.Unmarshal([]byte(strings.TrimPrefix(res, "OK:")), &sb); err != nil {
			return nil, fmt.Errorf("BeginSandboxDeletion: unmarshal sandbox failed: %w", err)
		}
		return &sb, nil
	default:
		return nil, fmt.Errorf("BeginSandboxDeletion: unexpected script result %q", res)
	}
}

// deleteSandboxLua atomically deletes the session key and removes the sessionID
// from session:expiry, session:idle_expiry, and (if ownerId is present) owner:{id}:sessions.
const deleteSandboxLua = `
local raw = redis.call("GET", KEYS[1])
local ownerKey = nil
if raw then
	local ok, obj = pcall(cjson.decode, raw)
	if ok and obj and obj["ownerId"] and obj["ownerId"] ~= "" then
		ownerKey = "owner:" .. obj["ownerId"] .. ":sessions"
	end
end
redis.call("DEL", KEYS[1])
redis.call("ZREM", KEYS[2], ARGV[1])
redis.call("ZREM", KEYS[3], ARGV[1])
if ownerKey then
	redis.call("SREM", ownerKey, ARGV[1])
end
return 1
`

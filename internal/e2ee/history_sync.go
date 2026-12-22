package e2ee

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

type HistorySyncRequest struct {
	DeviceID   uuid.UUID  `json:"device_id"`
	Request    *string    `json:"request"`
	Target     *uuid.UUID `json:"target_device_id"`
	Ciphertext *string    `json:"ciphertext"`
}

type HistorySyncEvent struct {
	DeviceID   string `json:"device_id"`
	Request    string `json:"request"`
	Ciphertext string `json:"ciphertext,omitempty"`
}

type HistorySyncResponse struct {
	Pending  []HistorySyncEvent `json:"pending"`
	Delivery *HistorySyncEvent  `json:"delivery,omitempty"`
}

var ErrSyncConflict = errors.New("history sync request no longer pending")

// One hash per account. Each active device has one request field (UUID),
// deadline, optional source and ciphertext. Sweep stale slots even while a
// different device refreshes the hash. A source equal to the recipient marks
// a consumed reply so duplicate polls cannot reopen the same request.
var historySync = redis.NewScript(`
local key, me, request, target, body = KEYS[1], ARGV[1], ARGV[2], ARGV[3], ARGV[4]
local active, result = {}, {'', ''}
for i=5,#ARGV do active[ARGV[i]] = true end
local now = tonumber(redis.call('TIME')[1])
local function get(field) return redis.call('HGET', key, field) end
local function put(id, ...)
    redis.call('HSET', key, 'ttl:'..id, now+120, ...)
    redis.call('EXPIRE', key, 120)
end
for _,id in ipairs(redis.call('HKEYS', key)) do
    if #id == 36 then
        local source = get('from:'..id)
        if not active[id] or (source and not active[source]) or tonumber(get('ttl:'..id)) <= now then
            redis.call('HDEL', key, id, 'ttl:'..id, 'from:'..id, 'body:'..id)
        elseif not source and id ~= me and target == '' then
            table.insert(result, id)
            table.insert(result, get(id))
        end
    end
end
if target ~= '' then
    if get(target) ~= request or get('from:'..target) then return false end
    put(target, 'from:'..target, me, 'body:'..target, body)
elseif request ~= '' then
    local source = get('from:'..me)
    if not source or (source == me and get(me) ~= request) then
        redis.call('HDEL', key, 'from:'..me)
        put(me, me, request)
    elseif source ~= me and get(me) == request then
        result[1], result[2] = source, get('body:'..me)
        redis.call('HDEL', key, 'body:'..me)
        redis.call('HSET', key, 'from:'..me, me)
    end
end
return result
`)

// SyncHistory atomically announces, answers or consumes a request. Only
// recipient devices can use the ephemeral key to open the opaque package.
func (s *Service) SyncHistory(ctx context.Context, user uuid.UUID, in HistorySyncRequest) (HistorySyncResponse, error) {
	out := HistorySyncResponse{Pending: []HistorySyncEvent{}}
	if in.DeviceID == uuid.Nil || (in.Request != nil && (*in.Request == "" || len(*in.Request) > 2048)) ||
		(in.Target == nil) != (in.Ciphertext == nil) ||
		(in.Target != nil && (in.Request == nil || *in.Target == in.DeviceID)) ||
		(in.Ciphertext != nil && (*in.Ciphertext == "" || len(*in.Ciphertext) > 4202496)) {
		return out, &InvalidError{Reason: "invalid history sync fields"}
	}
	// A new browser must unlock a protected backup. Do not let the
	// automatic relay bypass that choice on an older tab.
	if r, ok := s.repo.(recoveryStore); ok {
		key, err := recoveryKey(ctx, r, user)
		if err != nil {
			return out, err
		}
		if key != "" {
			return out, ErrRecoveryExists
		}
	}
	if s.relay == nil {
		return out, ErrHistoryUnavailable
	}
	devices, err := s.ListOwnDevices(ctx, user)
	if err != nil {
		return out, err
	}
	args := []any{in.DeviceID.String(), "", "", ""}
	if in.Request != nil {
		args[1] = *in.Request
	}
	if in.Target != nil {
		args[2], args[3] = in.Target.String(), *in.Ciphertext
	}
	active := make(map[uuid.UUID]bool, len(devices))
	for _, device := range devices {
		active[device.ID] = true
		args = append(args, device.ID.String())
	}
	if !active[in.DeviceID] || (in.Target != nil && !active[*in.Target]) {
		return out, ErrDeviceNotFound
	}
	values, err := historySync.Run(ctx, s.relay, []string{"e2ee:sync:" + user.String()}, args...).StringSlice()
	if errors.Is(err, redis.Nil) {
		return out, ErrSyncConflict
	}
	if err != nil {
		return out, err
	}
	if values[0] != "" {
		out.Delivery = &HistorySyncEvent{DeviceID: values[0], Request: *in.Request, Ciphertext: values[1]}
	}
	for i := 2; i < len(values); i += 2 {
		out.Pending = append(out.Pending, HistorySyncEvent{DeviceID: values[i], Request: values[i+1]})
	}
	return out, nil
}

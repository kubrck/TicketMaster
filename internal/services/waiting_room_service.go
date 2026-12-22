package services

import (
	"context"
	"errors"
	"log"
	"time"

	"event-ticketing-system/internal/models"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

const (
	waitingRoomPassTTL = 5 * time.Minute
	// Someone in line who hasn't checked in for this long is gone. Browsers slow the timers of
	// hidden tabs down to one a minute, so it has to be longer than that.
	waitingRoomNoShow = 90 * time.Second
)

// WaitingRoomService limits how many people shop for a busy event at once. The others wait in a
// line, first come, first served, and whoever is let in gets a pass that reserving seats requires.
// It protects the servers and keeps the sale fair; the row locks in Postgres are what prevent
// double-booking, so when Redis is down everyone is let in.
type WaitingRoomService struct {
	redis    *redis.Client
	getEvent func(ctx context.Context, id uuid.UUID) (*models.Event, error)
	passTTL  time.Duration
	noShow   time.Duration
}

func NewWaitingRoomService(redisClient *redis.Client, getEvent func(context.Context, uuid.UUID) (*models.Event, error)) *WaitingRoomService {
	return &WaitingRoomService{redis: redisClient, getEvent: getEvent, passTTL: waitingRoomPassTTL, noShow: waitingRoomNoShow}
}

// The braces keep one event's keys on one Redis Cluster node, which a script needs.
func waitingRoomKey(eventID uuid.UUID, name string) string {
	return "waitingroom:{" + eventID.String() + "}:" + name
}

// CheckIn joins the line, or says "still here" for someone already in it, and lets them in when
// it is their turn. Browsers call it every few seconds.
func (s *WaitingRoomService) CheckIn(ctx context.Context, userID, eventID uuid.UUID) (*models.WaitingRoomStatus, error) {
	event, err := s.getEvent(ctx, eventID)
	if err != nil {
		return nil, err
	}
	if event.WaitingRoomSize == 0 {
		return &models.WaitingRoomStatus{Admitted: true}, nil
	}
	result, err := waitingRoomCheckInScript.Run(ctx, s.redis,
		[]string{
			waitingRoomKey(eventID, "line"), waitingRoomKey(eventID, "seen"),
			waitingRoomKey(eventID, "inside"), waitingRoomKey(eventID, "next"),
		},
		userID.String(), event.WaitingRoomSize, s.passTTL.Milliseconds(), s.noShow.Milliseconds(),
	).Int64Slice()
	if err != nil {
		log.Printf("Warning: waiting room unavailable, letting everyone in event_id=%s: %v", eventID, err)
		return &models.WaitingRoomStatus{Admitted: true}, nil
	}
	if result[0] > 0 {
		expiresAt := time.UnixMilli(result[0]).UTC()
		return &models.WaitingRoomStatus{Admitted: true, ExpiresAt: &expiresAt}, nil
	}
	return &models.WaitingRoomStatus{Position: int(result[1]), Length: int(result[2])}, nil
}

// MayReserve reports whether the user can reserve seats now: the event has no waiting room, or
// they hold a pass.
func (s *WaitingRoomService) MayReserve(ctx context.Context, userID, eventID uuid.UUID) bool {
	event, err := s.getEvent(ctx, eventID)
	if err != nil || event.WaitingRoomSize == 0 {
		return true // reserving reports an unknown event itself
	}
	expiry, err := s.redis.ZScore(ctx, waitingRoomKey(eventID, "inside"), userID.String()).Result()
	if errors.Is(err, redis.Nil) {
		return false
	}
	if err != nil {
		log.Printf("Warning: could not check waiting room pass event_id=%s: %v", eventID, err)
		return true
	}
	return time.Now().UnixMilli() < int64(expiry)
}

// EndPass makes room for the next in line, once the user has reserved.
func (s *WaitingRoomService) EndPass(ctx context.Context, userID, eventID uuid.UUID) {
	if err := s.redis.ZRem(ctx, waitingRoomKey(eventID, "inside"), userID.String()).Err(); err != nil {
		log.Printf("Warning: could not end waiting room pass, it will run out event_id=%s: %v", eventID, err)
	}
}

// Leave gives up the user's place in line, or their pass.
func (s *WaitingRoomService) Leave(ctx context.Context, userID, eventID uuid.UUID) error {
	_, err := s.redis.Pipelined(ctx, func(p redis.Pipeliner) error {
		for _, name := range []string{"line", "seen", "inside"} {
			p.ZRem(ctx, waitingRoomKey(eventID, name), userID.String())
		}
		return nil
	})
	return err
}

// waitingRoomCheckInScript returns {pass expiry in ms, 0, 0} for someone inside, or
// {0, position, line length}. Redis runs a script alone, so two people can't take the last place.
//
// Only the caller is ever let in, once at most as many people are ahead as there are free places.
// So a pass starts when its owner is there to use it, and someone who closed the page never gets one.
var waitingRoomCheckInScript = redis.NewScript(`
local line, seen, inside, next_number = KEYS[1], KEYS[2], KEYS[3], KEYS[4]
local user, size, pass_ms, no_show_ms = ARGV[1], tonumber(ARGV[2]), tonumber(ARGV[3]), tonumber(ARGV[4])
local t = redis.call("TIME") -- one clock for every server
local now = t[1] * 1000 + math.floor(t[2] / 1000)

redis.call("ZREMRANGEBYSCORE", inside, "-inf", now)
local expiry = redis.call("ZSCORE", inside, user)
if expiry then
	return {tonumber(expiry), 0, 0}
end

local gone = redis.call("ZRANGEBYSCORE", seen, "-inf", now - no_show_ms, "LIMIT", 0, 500)
for _, member in ipairs(gone) do
	redis.call("ZREM", line, member)
	redis.call("ZREM", seen, member)
end

if not redis.call("ZSCORE", line, user) then
	redis.call("ZADD", line, redis.call("INCR", next_number), user)
end
redis.call("ZADD", seen, now, user)
for _, key in ipairs(KEYS) do
	redis.call("EXPIRE", key, 3600)
end

local ahead = redis.call("ZRANK", line, user)
if ahead < size - redis.call("ZCARD", inside) then
	redis.call("ZREM", line, user)
	redis.call("ZREM", seen, user)
	redis.call("ZADD", inside, now + pass_ms, user)
	redis.call("EXPIRE", inside, 3600)
	return {now + pass_ms, 0, 0}
end
return {0, ahead + 1, redis.call("ZCARD", line)}
`)

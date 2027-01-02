#!/usr/bin/env bash
# End-to-end smoke test: ./scripts/smoke_test.sh [base_url]   (default http://localhost:8080)
# Needs DATABASE_URL (from .env) to promote a temporary admin (no API creates the first admin)
# and to remove everything the run created when it exits.
set -uo pipefail
BASE=${1:-http://localhost:8080}
cd "$(dirname "$0")/.." && set -a && . ./.env && set +a
# Fresh admin per run. Its password is public, so on exit it is deleted along with the run's
# venue (cascades to the event, seats and bookings) and test users, even if a check fails.
RUN="smoke$RANDOM$RANDOM"; ADMIN_EMAIL="$RUN-admin@example.com"; PASS=${DEMO_PASSWORD:-demo1234}
VENUE=""
cleanup() {
  [ -n "$VENUE" ] && [ "$VENUE" != null ] && psql "$DATABASE_URL" -qtAc "DELETE FROM venues WHERE id='$VENUE'" >/dev/null
  psql "$DATABASE_URL" -qtAc "DELETE FROM users WHERE email LIKE '$RUN-%@example.com'" >/dev/null
}
trap cleanup EXIT
fails=0
check() { if [ "$2" = "$3" ]; then echo "  PASS  $1"; else echo "  FAIL  $1 (expected $3, got $2)"; fails=$((fails+1)); fi; }
req() { curl -s -o /tmp/smoke_body -w '%{http_code}' -H 'Content-Type: application/json' "$@"; }
login() { req -X POST "$BASE/api/v1/auth/login" -d "{\"email\":\"$1\",\"password\":\"$PASS\"}" >/dev/null; jq -r .token /tmp/smoke_body; }
# Sign-up returns a token, so new users skip a separate login: the API allows 20 auth calls per IP per minute
# With Kafka on, reserve/purchase answer 202 with a job_id: wait for the job. Prints ok when the
# booking went through, and leaves its booking ID in /tmp/smoke_booking. Args: http code, token, body file.
settle() {
  if [ "$1" = 202 ]; then
    local job; job=$(jq -r .job_id "$3")
    for _ in $(seq 1 30); do
      curl -s -o /tmp/smoke_job -H "Authorization: Bearer $2" "$BASE/api/v1/bookings/job/$job"
      case $(jq -r .status /tmp/smoke_job) in
        completed) jq -r .booking_id /tmp/smoke_job > /tmp/smoke_booking; echo ok; return ;;
        failed|dead_lettered) echo failed; return ;;
      esac
      sleep 1
    done; echo timeout
  elif [[ $1 == 20[01] ]]; then jq -r '.id // .bookings[0].id' "$3" > /tmp/smoke_booking; echo ok
  else echo "http $1"; fi
}
signup() { req -X POST "$BASE/api/v1/auth/register" -d "{\"email\":\"$1\",\"password\":\"$PASS\",\"full_name\":\"$2\"}" >/dev/null; jq -r .token /tmp/smoke_body; }

echo "Target: $BASE"
check "health" "$(curl -s -o /dev/null -w '%{http_code}' "$BASE/health")" 200
# The browser calls the API cross-origin, so a login preflight must pass CORS.
check "CORS preflight" "$(curl -s -o /dev/null -w '%{http_code}' -X OPTIONS -H 'Origin: https://ticket-master-ruby.vercel.app' -H 'Access-Control-Request-Method: POST' -H 'Access-Control-Request-Headers: authorization, content-type, idempotency-key' "$BASE/api/v1/auth/login")" 204

signup "$ADMIN_EMAIL" "Demo Admin" >/dev/null
psql "$DATABASE_URL" -qtAc "UPDATE users SET role='admin' WHERE email='$ADMIN_EMAIL'" >/dev/null
ADMIN=$(login "$ADMIN_EMAIL")   # re-login so the JWT carries the admin role
check "admin login" "$([ "$ADMIN" != null ] && echo ok)" ok
AUTH=(-H "Authorization: Bearer $ADMIN")

check "create venue" "$(req "${AUTH[@]}" -X POST "$BASE/api/v1/venues" -d '{"name":"Smoke Arena","address":"1 Test St","capacity":100}')" 201
VENUE=$(jq -r .id /tmp/smoke_body)
check "create event" "$(req "${AUTH[@]}" -X POST "$BASE/api/v1/events" -d "{\"venue_id\":\"$VENUE\",\"title\":\"Smoke Test Concert\",\"event_date\":\"2027-06-01T19:00:00Z\",\"ticket_price\":49.99,\"total_seats\":20}")" 201
EVENT=$(jq -r .id /tmp/smoke_body)
check "event bigger than its venue refused" "$(req "${AUTH[@]}" -X POST "$BASE/api/v1/events" -d "{\"venue_id\":\"$VENUE\",\"title\":\"Too Big\",\"event_date\":\"2027-06-01T19:00:00Z\",\"ticket_price\":49.99,\"total_seats\":101}")" 400
check "no waitlist while seats are available" "$(req "${AUTH[@]}" -X POST "$BASE/api/v1/events/$EVENT/waitlist")" 409
check "list events (public)" "$(req "$BASE/api/v1/events")" 200
check "legacy /api alias still works" "$(req "$BASE/api/events")" 200
check "event seats (public)" "$(req "$BASE/api/v1/events/$EVENT/seats")" 200
SEAT=$(jq -r '(.seats // .)[0].seat_number' /tmp/smoke_body)

U1="$RUN-user1@example.com"; U2="$RUN-user2@example.com"
T1=$(signup "$U1" "User One"); T2=$(signup "$U2" "User Two")
code=$(req -X POST "$BASE/api/v1/auth/google" -d '{"credential":"forged.google.token"}')
check "Google sign-in rejects a forged token" "$([[ $code == 40[14] ]] && echo ok || echo "http $code")" ok   # 404 = Google sign-in off
check "weak password refused" "$(req -X POST "$BASE/api/v1/auth/register" -d "{\"email\":\"$RUN-weak@example.com\",\"password\":\"1234567\",\"full_name\":\"Weak\"}")" 400

# 10 users race for the same seat: exactly one must win
for i in $(seq 1 10); do RACER[$i]=$(signup "$RUN-race$i@example.com" "Racer $i"); done
for i in $(seq 1 10); do
  curl -s -o /tmp/smoke_race_$i -w '%{http_code}' -H "Authorization: Bearer ${RACER[$i]}" -H 'Content-Type: application/json' \
    -X POST "$BASE/api/v1/bookings/reserve" -d "{\"event_id\":\"$EVENT\",\"seat_numbers\":[\"$SEAT\"]}" > /tmp/smoke_race_code_$i &
done; wait
echo "  INFO  booking mode: $(grep -qx 202 /tmp/smoke_race_code_* && echo 'async via Kafka (202)' || echo 'synchronous (201)')"
wins=0; for i in $(seq 1 10); do
  [ "$(settle "$(cat /tmp/smoke_race_code_$i)" "${RACER[$i]}" /tmp/smoke_race_$i)" = ok ] && wins=$((wins+1))
done
check "concurrent reserve: exactly 1 winner of 10" "$wins" 1

sleep 1.1   # the shared seat map copy lives for 1 s and may still show the seat just won as free
SEAT2=$(req "$BASE/api/v1/events/$EVENT/seats" >/dev/null; jq -r '[(.seats // .)[] | select(.status=="available")][0].seat_number' /tmp/smoke_body)
code=$(req -H "Authorization: Bearer $T1" -X POST "$BASE/api/v1/bookings/reserve" -d "{\"event_id\":\"$EVENT\",\"seat_numbers\":[\"$SEAT2\"]}")
check "user1 reserves $SEAT2" "$(settle "$code" "$T1" /tmp/smoke_body)" ok
BOOKING=$(cat /tmp/smoke_booking)
code=$(req -H "Authorization: Bearer $T2" -X POST "$BASE/api/v1/bookings/reserve" -d "{\"event_id\":\"$EVENT\",\"seat_numbers\":[\"$SEAT2\"]}")
check "user2 blocked from same seat" "$([ "$(settle "$code" "$T2" /tmp/smoke_body)" != ok ] && echo ok)" ok

KEY="smoke-$RANDOM-$RANDOM"
check "start payment" "$(req -H "Authorization: Bearer $T1" -X POST "$BASE/api/v1/bookings/$BOOKING/payment")" 200
if [ "$(jq -r '.simulated // false' /tmp/smoke_body)" = true ]; then
  echo "  INFO  payments: simulated (no Razorpay keys)"
else
  # With Razorpay keys a purchase is only recorded once Razorpay says the order is paid, and a script
  # can't pay through the checkout: check the refusals, then mark the booking paid in the database
  # (what the order.paid webhook leads to) so the replay and delete checks below still run.
  echo "  INFO  payments: Razorpay test mode (order $(jq -r .order_id /tmp/smoke_body))"
  code=$(req -H "Authorization: Bearer $T1" -H "Idempotency-Key: $KEY-unpaid" -X POST "$BASE/api/v1/bookings/purchase" -d "{\"booking_id\":\"$BOOKING\"}")
  check "purchase before paying is refused" "$([ "$(settle "$code" "$T1" /tmp/smoke_body)" != ok ] && echo ok)" ok
  check "webhook refuses an unsigned call" "$(req -X POST "$BASE/api/v1/webhooks/razorpay" -d '{}')" 400
  psql "$DATABASE_URL" -qtAc "UPDATE bookings SET status='purchased', purchased_at=now() WHERE id='$BOOKING';
    UPDATE seats SET status='sold' WHERE id=(SELECT seat_id FROM bookings WHERE id='$BOOKING')" >/dev/null
fi
pcode=$(req -H "Authorization: Bearer $T1" -H "Idempotency-Key: $KEY" -X POST "$BASE/api/v1/bookings/purchase" -d "{\"booking_id\":\"$BOOKING\"}")
first=$(cat /tmp/smoke_body)
check "purchase" "$([ "$pcode" = 200 ] && echo ok || settle "$pcode" "$T1" /tmp/smoke_body)" ok
check "retried purchase (same key) replays" "$(req -H "Authorization: Bearer $T1" -H "Idempotency-Key: $KEY" -X POST "$BASE/api/v1/bookings/purchase" -d "{\"booking_id\":\"$BOOKING\"}")" "$pcode"
check "replay returns identical response" "$([ "$first" = "$(cat /tmp/smoke_body)" ] && echo same)" same
check "my-bookings" "$(req -H "Authorization: Bearer $T1" "$BASE/api/v1/bookings/my-bookings")" 200
check "booking is purchased" "$(jq -r '[.[] | select(.id=="'"$BOOKING"'")][0].status' /tmp/smoke_body)" purchased
check "non-admin cannot create venue" "$(req -H "Authorization: Bearer $T1" -X POST "$BASE/api/v1/venues" -d '{"name":"x","address":"x","capacity":1}')" 403
code=$(req -H "Authorization: Bearer $T2" -H "Idempotency-Key: $KEY" -X POST "$BASE/api/v1/bookings/purchase" -d "{\"booking_id\":\"$BOOKING\"}")
check "another user's same key is not replayed" "$([ "$code" != 200 ] && ! grep -q "$BOOKING" /tmp/smoke_body && echo ok)" ok
check "more than 10 seats at once refused" "$(req -H "Authorization: Bearer $T2" -X POST "$BASE/api/v1/bookings/reserve" -d "{\"event_id\":\"$EVENT\",\"seat_numbers\":[$(seq -s, -f '"R2-S%g"' 1 11)]}")" 400

# Several seats are held together or not at all; SEAT2 is already sold
# (the shared seat map copy lives for 1 s; the buyer's own read skips it and any replica)
held() { sleep 1.1; req -H "Authorization: Bearer $T2" "$BASE/api/v1/events/$EVENT/seats" >/dev/null; jq '[(.seats // .)[] | select(.seat_number=="R2-S1" or .seat_number=="R2-S2") | select(.status=="reserved")] | length' /tmp/smoke_body; }
code=$(req -H "Authorization: Bearer $T2" -X POST "$BASE/api/v1/bookings/reserve" -d "{\"event_id\":\"$EVENT\",\"seat_numbers\":[\"R2-S1\",\"$SEAT2\"]}")
check "two seats, one taken: refused" "$([ "$(settle "$code" "$T2" /tmp/smoke_body)" != ok ] && echo ok)" ok
check "and neither is held" "$(held)" 0
code=$(req -H "Authorization: Bearer $T2" -X POST "$BASE/api/v1/bookings/reserve" -d "{\"event_id\":\"$EVENT\",\"seat_numbers\":[\"R2-S1\",\"R2-S2\"]}")
check "two free seats reserved together" "$(settle "$code" "$T2" /tmp/smoke_body)" ok
check "and both are held" "$(held)" 2

# A waiting room for one: user2 waits until user1 has reserved
room() { req -H "Authorization: Bearer $1" -X POST "$BASE/api/v1/events/$EVENT/waiting-room" >/dev/null; jq -c "$2" /tmp/smoke_body; }
check "non-admin cannot set the waiting room" "$(req -H "Authorization: Bearer $T1" -X PUT "$BASE/api/v1/events/$EVENT/waiting-room" -d '{"size":1}')" 403
check "admin turns the waiting room on" "$(req "${AUTH[@]}" -X PUT "$BASE/api/v1/events/$EVENT/waiting-room" -d '{"size":1}')" 200
check "user1 is let in" "$(room "$T1" .admitted)" true
check "user2 waits in line" "$(room "$T2" '[.admitted,.position,.length]')" "[false,1,1]"
check "user2 can't reserve before their turn" "$(req -H "Authorization: Bearer $T2" -X POST "$BASE/api/v1/bookings/reserve" -d "{\"event_id\":\"$EVENT\",\"seat_numbers\":[\"R2-S10\"]}")" 403
code=$(req -H "Authorization: Bearer $T1" -X POST "$BASE/api/v1/bookings/reserve" -d "{\"event_id\":\"$EVENT\",\"seat_numbers\":[\"R2-S10\"]}")
check "user1 reserves" "$(settle "$code" "$T1" /tmp/smoke_body)" ok
check "user2 is let in" "$(room "$T2" .admitted)" true
check "admin turns the waiting room off" "$(req "${AUTH[@]}" -X PUT "$BASE/api/v1/events/$EVENT/waiting-room" -d '{"size":0}')" 200

# The AI's words change every time, so only the door is checked. 503 = no Gemini key, or its free limit is used up
CHAT='{"messages":[{"role":"user","text":"What shows are coming up?"}]}'
check "assistant needs a login" "$(req -X POST "$BASE/api/v1/assistant/chat" -d "$CHAT")" 401
code=$(req -H "Authorization: Bearer $T1" -X POST "$BASE/api/v1/assistant/chat" -d "$CHAT")
echo "  INFO  assistant: $([ "$code" = 200 ] && echo on || echo "off or busy ($code)")"
check "assistant answers, or says it can't" "$([[ $code == 200 || $code == 503 ]] && echo ok || echo "http $code")" ok

check "non-admin cannot delete event" "$(req -H "Authorization: Bearer $T1" -X DELETE "$BASE/api/v1/events/$EVENT")" 403
check "delete event with a sale is refused" "$(req "${AUTH[@]}" -X DELETE "$BASE/api/v1/events/$EVENT")" 409
check "forced delete removes it" "$(req "${AUTH[@]}" -X DELETE "$BASE/api/v1/events/$EVENT?force=true")" 204
check "deleted event is gone" "$(req "$BASE/api/v1/events/$EVENT")" 404

echo; [ $fails -eq 0 ] && echo "ALL PASSED" || echo "$fails FAILED"; exit $fails

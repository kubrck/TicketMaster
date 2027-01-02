# TicketMaster: Complete Walkthrough

*Updated 2027-01-02, with the booking assistant (§5.12) and the My Tickets fix (§13.25): Kafka (Aiven), the Neon read replica, Razorpay payments, Google sign-in, the waitlist and the waiting room are all live. It covers how the system works end to end, for a user and for an admin, the code that matters, what was fixed and why, and what's still open.*

---

## Contents
1. [Live demo, links and accounts](#1-live-demo-links-and-accounts)
2. [Architecture](#2-architecture)
3. [Server startup](#3-server-startup)
4. [The request pipeline (every API call)](#4-the-request-pipeline-every-api-call)
5. [User journey](#5-user-journey)
6. [Admin journey](#6-admin-journey)
7. [Background work: expiry and cleanup](#7-background-work-expiry-and-cleanup)
8. [The Kafka path (live on Aiven)](#8-the-kafka-path-live-on-aiven)
9. [Data model and Redis keys](#9-data-model-and-redis-keys)
10. [Frontend structure](#10-frontend-structure)
11. [Deployment and operations](#11-deployment-and-operations)
12. [Testing](#12-testing)
13. [What was fixed and why](#13-what-was-fixed-and-why)
14. [Still open: honest gaps](#14-still-open-honest-gaps)
15. [Interview cheat sheet](#15-interview-cheat-sheet)

---

## 1. Live demo, links and accounts

| What | Link |
|---|---|
| Live site | https://ticket-master-ruby.vercel.app |
| Admin page | https://ticket-master-ruby.vercel.app/admin |
| Backend API | https://ticketmaster-l6oa.onrender.com |
| Swagger docs | https://ticketmaster-l6oa.onrender.com/docs |
| Health check (open this to wake the server) | https://ticketmaster-l6oa.onrender.com/health |
| Prometheus metrics | https://ticketmaster-l6oa.onrender.com/metrics |
| GitHub | https://github.com/kubrck/TicketMaster |
| Render (backend, logs, env vars) | https://dashboard.render.com |
| Vercel (frontend) | https://vercel.com/dashboard |
| Neon (Postgres, SQL editor) | https://console.neon.tech/app/projects/sweet-heart-24409273 |
| Upstash (Redis data browser) | https://console.upstash.com |
| Aiven (Kafka, free tier) | https://console.aiven.io |
| Razorpay (payments, **test mode**) | https://dashboard.razorpay.com |
| Google Cloud (OAuth client for Google sign-in) | https://console.cloud.google.com/auth/clients |

| Account | Role | Password |
|---|---|---|
| `admin@example.com` | **admin** (the only one) | In your private `summary.md` (kept out of this public repo) |
| `johndoe@example.com` | user | In your private `summary.md` |
| Any Google account | user | **Sign in with Google** on the login or sign-up page (§5.2) |

> The old 6-digit password was guessed on Nov 16 and used to create an offensive event and venue (since deleted). Both accounts got a new, longer password on Nov 30, and login is now rate-limited (§13.9). Tokens issued before the change stay valid until they expire (at most 24 h).

**Database contents** (cleaned up 2026-11-30, then used for testing): `admin@example.com`, `johndoe@example.com` and a few accounts created by Google sign-in; 2 events (Midnight Jazz Session ₹35, Acoustic Sunday Brunch ₹20). The smoke test deletes everything it creates.

**Before the demo:**
- Open `/health` about a minute early. Render's free server sleeps after 15 minutes idle, and API calls fail (time out) while it wakes up.
- Power on the Aiven Kafka service if it's off (it powers off after about 24 h idle). Bookings still work while it's off: they fall back to synchronous processing after 3 s (§8).
- To pay in the demo (Razorpay test mode, no real money): **Pay → Netbanking → any bank → Success** in the test bank window.

---

## 2. Architecture

```
                 ┌──────────────── Vercel ────────────────┐
 Browser ──────► │ React app (static files only)          │
   │             └────────────────────────────────────────┘
   │
   │  /api/v1/* (HTTPS, CORS) and WebSocket, both direct   ┌──── Render, Docker, Singapore ────┐
   └──────────────────────────────────────────────────► │ Go server (Gin)                    │
                                                        │ middleware → handlers → services   │
                                                        │ → repositories  + background jobs  │
                                                        └──────┬──────────────────┬──────────┘
                                                               ▼                  ▼
                                                    Neon PostgreSQL        Upstash Redis
                                                    primary + read         (cache, rate limits,
                                                    replica, Singapore     idempotency, expiry
                                                                           queue, pub/sub)
                                                    Aiven Kafka (free, Mumbai): booking and purchase
                                                    commands, booking events, one dead-letter topic

 Browser ──► Razorpay Checkout (payment popup)     Razorpay ──order.paid webhook──► Go server
 Browser ──► Google Identity Services (sign-in)    Go server ──► Razorpay API (is the order paid?)
```

- **Code layers:** `internal/handlers` (HTTP) → `internal/services` (business rules) → `internal/repository` (SQL) → `internal/database`.
- **Vercel only serves the page.** The browser calls the API on Render directly (`https://ticketmaster-l6oa.onrender.com/api/v1`, allowed by CORS) and opens the WebSocket there too. Auth is a bearer token, not a cookie, so allowing any origin is safe. (It used to go through a Vercel `/api` rewrite; see §13.10 for why that stopped.)
- **The core runs in Singapore** (Render, Neon `ap-southeast-1`, Upstash `ap-southeast-1`), because each booking makes several database and Redis calls and the distance between them matters. Aiven's free Kafka is in Mumbai; it only carries async commands and events, so the extra hop is off the request path.

---

## 3. Server startup

[`cmd/server/main.go`](cmd/server/main.go)

1. **Load config** from environment variables (`DATABASE_URL`, `REDIS_URL`, `JWT_SECRET`, limits, and so on).
2. **Connect to Postgres**, with a pool of up to 25 connections, and the read replica from `DB_READ_URL` (a Neon read replica in the demo; without it, or while it can't be reached, reads use the primary).
3. **Run migrations** when `RUN_MIGRATIONS_ON_START=true`, creating the 6 tables if they're missing. A lock in Postgres makes two servers take turns; it belongs to the migration's transaction, so it is free as soon as the migration ends (§13.21). The Docker startup command also runs `./migrate` first, which is harmless because every statement uses `IF NOT EXISTS`.
4. **Connect to Redis.** Start the **WebSocket hub** and its Redis pub/sub listener, so updates reach clients on any server instance.
5. **Start background jobs:**
   - the **expiry worker** (Redis queue, checks every 10 s)
   - the **cleanup job** (database scan every minute, as a safety net)
6. **Check for Kafka** (on in the demo). If configured, create missing topics, then start the booking and purchase workers, the queue monitor and the booking-event consumer; booking changes go out through `KafkaEventPublisher`. Otherwise, log *"bookings are processed synchronously"* and use `HubEventPublisher`, which sends booking changes straight to WebSocket clients.
7. **Serve HTTP.** On SIGTERM, stop accepting requests and let in-flight ones finish (graceful shutdown).

---

## 4. The request pipeline (every API call)

[`internal/routes/routes.go`](internal/routes/routes.go)

```
gin.Recovery     → a panic becomes a 500 instead of crashing the server
Body cap         → request bodies over 1 MB are refused, so one upload can't exhaust memory
RequestID        → each request gets an ID, printed in every log line (request_id=…)
AccessLog        → method, path, status, latency
SimpleRateLimit  → 1000 requests/min per client IP (Redis)
                   login/register/Google sign-in: 20/min per IP · WebSocket connects: 30/min per IP
                   booking assistant: 5/min and 50/day per IP
RequireAuth      → protected routes only: verify the JWT
RequireAdmin     → admin routes only: role must be "admin"
```

**How the client IP is determined:**
- **The old way, which could be bypassed:** Gin trusted the `X-Forwarded-For` header, which the client controls, so sending a different value gave a fresh rate limit.
- **Now:**
  ```go
  // Render runs behind Cloudflare, which sets CF-Connecting-IP to the real client IP
  // and overwrites any client-sent value.
  router.TrustedPlatform = gin.PlatformCloudflare
  ```
- **Verified live:** requests with a fake `X-Forwarded-For` are now counted against the real IP.
- **Per visitor:** the browser calls Render directly, so each visitor is counted under their own IP.

**The rate limit** is a Lua script that runs atomically inside Redis:
```lua
local count = redis.call("INCR", key)              -- key = ratelimit:simple:<client ip>
if count == 1 then redis.call("EXPIRE", key, ttl) end
if count > max_requests then return 0 end           -- 0 → HTTP 429
return 1
```

**Routes:**

| Access | Routes |
|---|---|
| **Public** | `POST /api/v1/auth/register`, `POST /api/v1/auth/login`, `POST /api/v1/auth/google`, `GET /api/v1/events`, `GET /api/v1/events/:id`, `GET /api/v1/events/:id/seats`, `GET /api/v1/ws`, `/health`, `/metrics`, `/docs`; `POST /api/v1/webhooks/razorpay` (no login: authenticated by Razorpay's signature) |
| **Logged in** | `GET /api/v1/auth/me`, `POST /api/v1/bookings/reserve`, `POST /api/v1/bookings/:id/payment`, `POST /api/v1/bookings/purchase`, `GET /api/v1/bookings/my-bookings`, `GET /api/v1/bookings/:id`, `DELETE /api/v1/bookings/:id`, `GET /api/v1/bookings/job/:job_id`, `GET`, `POST` and `DELETE /api/v1/events/:id/waitlist`, `POST` and `DELETE /api/v1/events/:id/waiting-room`, `POST /api/v1/assistant/chat` |
| **Admin** | `POST /api/v1/venues`, `GET /api/v1/venues`, `GET /api/v1/venues/:id`, `POST /api/v1/events`, **`DELETE /api/v1/events/:id`**, `PUT /api/v1/events/:id/waiting-room`, `GET /api/v1/admin/users`, `POST /api/v1/admin/users/:id/promote` and `/demote`, `GET /api/v1/admin/queue-metrics` |

**Versioning:** every endpoint lives under **`/api/v1`**. The old unversioned `/api/...` paths still work as a **deprecated alias**: same handlers, same rate-limit budgets, and responses carry `Deprecation: true` and `Link: </api/v1>; rel="successor-version"`. A breaking change would go in `/api/v2` while `/api/v1` keeps serving existing clients; once traffic to the old version stops, it's removed.

---

## 5. User journey

### 5.1 Opening the site
- **Vercel serves the React app.** `AuthContext` looks for a saved `token` in `localStorage` and verifies it with `GET /api/v1/auth/me`. If the token is invalid or expired, the saved login is cleared.
- **All API calls go through one axios client** ([`frontend/src/services/api.ts`](frontend/src/services/api.ts)):
  - it adds `Authorization: Bearer <token>`
  - a **401** logs the user out and redirects to `/login`
  - errors carry the server's message and the **HTTP status**, so the UI can react to a specific code like 409

### 5.2 Registering and logging in
- **Register:** check the email isn't taken, hash the password with **bcrypt** (cost 10), and save the user with `role = 'user'`. Registration can never create an admin.
- **Login:** look up the email and compare against the hash. It returns the **same error** whether the email or the password is wrong, so attackers can't tell which emails exist.
- **Both return a JWT** (HS256, signed with `JWT_SECRET`, valid 24 h):
```go
claims := &Claims{UserID: userID, Email: email, Role: role,
    RegisteredClaims: jwt.RegisteredClaims{ExpiresAt: now + 24h, Issuer: "event-ticketing-system"}}
token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
```
- **The role is inside the token,** so a newly promoted admin must log in again.
- **Login takes about 0.5 s** on Render's 0.1 CPU, because bcrypt is deliberately slow to make password guessing expensive.
- **Brute-force limit:** login, register and Google sign-in share a budget of **20 attempts per IP per minute** (429 after that). Passwords must be **8 to 72 characters** (bcrypt ignores anything past 72 bytes).

**Sign in with Google** ([`google_verifier.go`](internal/services/google_verifier.go), [`auth_service.go`](internal/services/auth_service.go)):
- **The browser gets an ID token from Google** (Google's own button, [`GoogleSignInButton.tsx`](frontend/src/components/GoogleSignInButton.tsx)) and sends it to `POST /api/v1/auth/google`.
- **The server checks the token itself** instead of trusting the browser: RS256 signature against Google's published certificates (cached for an hour, refetched when Google rotates keys), audience = our OAuth client ID, issuer = `accounts.google.com`, not expired.
- **Then it picks the account:**
  - a Google account seen before (matched on `google_id`, the token's stable `sub`) signs straight in, even if its email changed;
  - otherwise the email must be **verified by Google**. If an account with that email exists, it's linked, but only when Google vouches for the address's current owner (a `@gmail.com` address, or a Workspace account with the `hd` claim); any other address could have changed hands since its Google account was made, so that gets 409 *"log in with its password"*. If no account has the email, a new `user` account is created **without a password** (an empty hash, which bcrypt never matches, so password login can't get in);
  - an account already linked to a *different* Google account is refused (409).
- **It returns the same JWT as a password login,** so the rest of the app doesn't care how you signed in.
- **Off unless configured:** without `GOOGLE_CLIENT_ID` (backend) and `VITE_GOOGLE_CLIENT_ID` (frontend), the endpoint returns 404 and the button isn't shown.

### 5.3 Browsing
| Call | Data source | Notes |
|---|---|---|
| `GET /api/v1/events` | Postgres | Not cached; sorted by date |
| `GET /api/v1/events/:id` | **Redis** `event:<id>` (1 h), else Postgres | The cache is cleared on every booking change |
| `GET /api/v1/events/:id/seats` | Postgres | Every seat plus counts: available, reserved, sold |

- **"Seats left" (`available_seats`) is computed on every read:**
  ```sql
  (SELECT count(*) FROM seats s WHERE s.event_id = events.id AND s.status = 'available') AS available_seats
  ```
  It used to be a counter updated on every booking, which locked the event row (see §13.1). The column still exists in the table but is no longer used.
- **Seats are numbered 10 per row:** `R1-S1 … R1-S10, R2-S1, …`.

### 5.4 Live seat map (WebSocket)
- **One full load, then only the changes.** The page loads the seat map once, opens a WebSocket and subscribes to the event. Each message names one seat and its new status, and only that seat is updated. (Until Dec 31 every message made every viewer load the whole map again, so 1000 viewers meant 1000 loads per booking.)
```ts
ws.onmessage = ({ data }) => {
  const message = JSON.parse(data);
  if (message.type !== 'seat_update') return;
  seatChanges.current.set(message.data.seat_id, { status: message.data.status, at: Date.now() });
  queryClient.setQueryData(['seats', id], (map) => map && applySeatChanges(map, seatChanges.current));
};
```
- **Full loads come from Redis,** which keeps each event's map for 1 second (`seatmap:<event>`), then from the replica. The copy isn't cleared when a seat changes; it just runs out.
- **You always see your own change** (read-your-own-writes). Holding, buying or cancelling leaves a 30 s marker in Redis for that user and event. The seat map route is public, but reads the login token if there is one (`OptionalAuth`); with a marker, that user's map comes from the primary and skips the shared copy. Until Dec 31 the route didn't read the token, so the marker was never used; `TestSeatMapShowsOwnChange` proves it now, with a replica that lags.
- **A loaded map can be older than a message already received,** so the changes of the last 5 seconds are applied on top of every load ([`seatMap.ts`](frontend/src/services/seatMap.ts)).
- **Missed messages are repaired** by loading the map again 2 s after each (re)connect and every 30 s. The 30 s timer is separate from TanStack Query's `refetchInterval`, which restarts on every update and so would never fire on a busy event.
- **If the connection drops** (for example, the server went to sleep), it reconnects by itself after 1 s, 2 s, 4 s and so on up to 30 s.
- **On the server, every booking change** (reserve, purchase, cancel, expire) calls `publishEvent`. With Kafka on (the demo), `KafkaEventPublisher` writes it to `booking-events`, and the booking-event consumer clears the cache and broadcasts it. With Kafka off, `HubEventPublisher` broadcasts directly:
```go
status, _ := seatStatusForBookingEvent(eventType) // reserved→"reserved", purchased→"sold", cancelled/expired→"available"
p.hub.BroadcastSeatUpdate(booking.EventID, booking.SeatID, status)
```
- **The hub sends to local subscribers** and publishes to the Redis channel `websocket:seat_updates`, so other instances forward it to their clients.
- **Kafka is the only sender when it is on,** and events are keyed by event ID, so changes to one event arrive in order. The booking workers used to broadcast as well, about a second away from the Kafka copy.
- **Measured live: 126 ms** from reservation to update (before Kafka was turned on). Locally with Kafka: about 60 ms, down from about 1.07 s, once the Kafka writers stopped waiting a full second to fill a batch (`BatchTimeout`).
- **`/api/v1/ws` is public,** because browsers can't send auth headers on WebSockets, and seat status is already public through `/events/:id/seats`.

### 5.5 Reserving seats: `POST /api/v1/bookings/reserve`
The body is the event and a list of 1 to 10 seats, so one seat is just a list of one: `{"event_id": "…", "seat_numbers": ["R1-S1", "R1-S2"]}`.

**Step 1, admission control** ([`rate_limiter.go`](internal/middleware/rate_limiter.go)). Redis counters per **event** (5000 per 60 s) and per **user** (10 per 60 s). Over either limit, the request gets **429** *"This event is receiving high demand"*. This protects the database during a ticket drop. If Redis is down, in-memory counters are used instead.
> These are **fixed-window counters** (Redis `INCR` with an expiry), not sliding windows.

If the event has a waiting room (§5.10), the request also needs a pass here, or it gets **403**. Both checks run before anything reaches Kafka or Postgres.

**Step 2, one Postgres transaction** ([`booking_repository.go`](internal/repository/booking_repository.go)):
```sql
BEGIN;
-- a) read the price. KEY SHARE: reservations never block each other, only a delete of the event
SELECT ticket_price FROM events WHERE id = $1 FOR KEY SHARE;   -- no row → 404

-- b) ticket limit: lock this buyer + event, then count their seats for it
SELECT pg_advisory_xact_lock(hashtextextended($user || $1, 0));   -- this buyer's parallel requests go one at a time
SELECT count(*) FROM bookings WHERE user_id = $user AND event_id = $1
  AND status IN ('reserved', 'purchased');          -- 10 already → ErrTicketLimitReached → 409

-- c) for each seat in the list: lock THIS seat; NOWAIT = "if someone else holds it, fail now, don't wait"
SELECT ... FROM seats WHERE event_id = $1 AND seat_number = $2 FOR UPDATE NOWAIT;
--    lock busy                 → ErrSeatAlreadyBooked → 409
--    status != 'available'     → ErrSeatNotAvailable  → 409
--    no such seat              → ErrSeatNotFound      → 404

-- d) hold it and create its booking
UPDATE seats SET status = 'reserved', reserved_at = now(), reserved_until = now() + 10 min WHERE id = …;
INSERT INTO bookings (…, status = 'reserved', total_amount = price, expires_at = now() + 10 min);
COMMIT;      -- any error → ROLLBACK, so nothing is half-done
```

**Step 3, after commit:**
- add the booking to the expiry queue (`ZADD reservation:expiry <expiry time> <booking id>`)
- mark "read your own writes" for this user (only matters with a read replica)
- clear the event cache
- publish, so every live seat map shows the seat as held
- respond **201** with the bookings, one per seat

**With Kafka on (the demo),** the handler doesn't run this itself: it puts the whole list in **one** job and answers **202** with a `job_id`, a worker runs the same steps, and the frontend polls the job (§8). If Kafka can't take the command within 3 s, the handler runs it synchronously and answers 201.

**Why double-booking is impossible:** only one transaction can hold the seat's row lock; the status check happens while holding it; and the booking and seat change commit together or not at all. As a last line of defence, a partial unique index (`idx_bookings_one_active_per_seat`) makes Postgres itself refuse a second active booking for a seat. Bookings for **different seats** of the same event no longer block each other (§13.1).

**Several seats at once.** Pick up to 10 seats on the map; the same transaction holds all of them or none. The bookings share a `group_id`, and from then on the group is one order: one Razorpay payment for the full amount, and purchase, cancel and expiry always apply to all of it. If a late payment arrives and even one seat is gone, none are given and the whole payment is refunded. That is also why the list is one Kafka job: one job per seat could hold some and not others. Several seats used to have their own endpoint (§13.24).

### 5.6 My Tickets: `GET /api/v1/bookings/my-bookings`
- **One SQL join** returns each booking with its event title, date, seat number and venue. It reads from the primary, so a seat you just held is always there (§13.25).
- **Held bookings** show a *"min left to pay"* countdown, updated every 30 s, plus **Pay** and **Cancel** buttons.
- **Purchased bookings** show **Confirmed**; cancelled and expired ones are listed under past bookings.

### 5.7 Paying: `POST /api/v1/bookings/:id/payment`, then `POST /api/v1/bookings/purchase`
Payments go through **Razorpay** in **test mode** (Stripe doesn't onboard Indian accounts), and prices are in rupees. Without Razorpay keys, the same flow runs with a simulated payment.

**1. Pay button → `POST /api/v1/bookings/:id/payment`** ([`booking_service.go`](internal/services/booking_service.go) `StartPayment`):
- the booking must be yours and still `reserved`;
- the hold is **extended by 5 minutes**, so it can't run out while you're in the payment window;
- a **Razorpay order** is created for the price in paise (`POST /v1/orders`, for all seats reserved together, with the booking, user and event IDs in its `notes`), or the booking's existing order is reused. Its ID is stored in `bookings.payment_intent_id`;
- the response gives the browser the order ID and the public key ID. Without keys it returns `{"simulated": true}`.

**2. The browser opens Razorpay Checkout** ([`services/razorpay.ts`](frontend/src/services/razorpay.ts)). Card, UPI or netbanking details go straight from the browser to Razorpay; our server never sees them. The site's Content-Security-Policy allows exactly Razorpay's script, frame and API hosts.

**3. Payment done → `POST /api/v1/bookings/purchase`** with an `Idempotency-Key` of `purchase-<booking id>-<random>`: one key per payment attempt, so a double submit replays the first answer but a new attempt isn't blocked by an old failure. With Kafka on, this answers 202 and the page waits for the job.

**4. The idempotency middleware** ([`idempotency.go`](internal/middleware/idempotency.go)). Keys are **scoped to the logged-in user**:
```go
userID, _ := c.Get("user_id")
cacheKey := fmt.Sprintf("idempotency:%v:%s", userID, idempotencyKey)
lockKey  := fmt.Sprintf("idempotency:lock:%v:%s", userID, idempotencyKey)
```
- **Saved response found:** **replay it**; the handler never runs.
- **Otherwise:** take the lock with `SETNX` (30 s). A concurrent duplicate gets **409** *"already in progress"*.
- **Success (2xx):** save the response for 24 h, then release the lock.
- **Refused (4xx):** nothing happened, so release the lock; the client can fix the cause and reuse the key.
- **Server error (5xx):** the outcome is unknown, so keep the lock until it expires.
- **Same key, different body:** **422**, instead of replaying an answer to another request.
- **Why the per-user scoping matters:** before it, another user sending the same key would have been served *your* saved response. The smoke test checks this.

**5. The server asks Razorpay, not the browser, whether it's paid** (`completePaidBooking`, [`payment_service.go`](internal/services/payment_service.go)):
- already `purchased` → return it unchanged;
- no order on the booking → **409**;
- `GET /v1/orders/:id`: `paid` counts as paid, unless the payment was refunded (Razorpay keeps calling a refunded order "paid"); if a payment is only *authorized*, the server captures it; anything else → **402** *"payment has not been completed"*. So a forged "success" from the browser can't buy a seat.

**6. The `CompletePaidPurchase` transaction** ([`booking_repository.go`](internal/repository/booking_repository.go)):
- `purchased` → no-op (a retried webhook or double submit is harmless);
- `reserved`, even if the hold just ran out but wasn't released yet → booking `purchased`, seat `sold`;
- already `expired`/`cancelled` (a **late payment**) → lock the seat: if it's still free, the customer gets it; if someone else holds or bought it, **the payment is refunded automatically** through Razorpay and the API answers **409**.

**7. Remove it from the expiry queue, clear the cache, publish** (the seat turns **sold** everywhere), and return **200**.

**The webhook: `POST /api/v1/webhooks/razorpay`.** If the browser closes right after paying, step 3 never happens. Razorpay calls this webhook with `order.paid`:
- the body must carry a valid `X-Razorpay-Signature` (HMAC-SHA256 of the raw body with `RAZORPAY_WEBHOOK_SECRET`, compared in constant time), otherwise **400**;
- the booking and user come from the order's `notes`, and the same purchase job runs (idempotency key `razorpay-<order id>`), through Kafka or directly;
- it answers 500 only for errors worth retrying, so Razorpay redelivers those and nothing else.

**Simulated mode (no Razorpay keys):** the hold is extended by 2 minutes, `payment_intent_id` becomes `sim_<booking id>`, and `CompletePurchase` marks it purchased. This is what local development and the Go tests use.

### 5.8 Cancelling: `DELETE /api/v1/bookings/:id`
Only **your own `reserved`** bookings can be cancelled; purchased tickets can't. If its Razorpay order turns out to be paid already, the purchase is completed instead and the cancel is refused. Otherwise, in one transaction, the booking becomes `cancelled` and the seat becomes `available`. Then the booking leaves the expiry queue, the cache is cleared, and the change is published so live maps show the seat free.

If people are on the waitlist, the seat goes to them instead (§5.9).

### 5.9 The waitlist: `POST /api/v1/events/:id/waitlist`
When no seat is available but some are held and not paid for, the event page offers **Join the waitlist** and shows your place in line. When a hold is cancelled or runs out ([`releaseGroup`](internal/repository/booking_repository.go), [`waitlist_repository.go`](internal/repository/waitlist_repository.go)), one transaction does all of this:
```sql
BEGIN;
SELECT ticket_price FROM events WHERE id = $1 FOR NO KEY UPDATE;   -- joins and releases take turns
-- the old booking → expired or cancelled, its seat → available
DELETE FROM waitlist_entries WHERE place = (SELECT min(place) …) RETURNING user_id;   -- first in line
-- the seat → reserved, plus a normal booking for them with 10 minutes to pay
COMMIT;
```
- **Nobody can jump the line:** the seat is never visible as available in between, and if the server dies halfway, nothing happened and the cleanup job tries again.
- **An offer is a normal booking,** so paying, expiring and late-payment refunds need no new code. If it isn't paid, expiry runs the same transaction and the next person gets it.
- **Why the event lock:** without it, someone could join at the moment the last hold ends and wait forever next to a seat that is on sale. Reservations take a weaker lock (`KEY SHARE`), so they never wait for it.
- **Why Postgres, not Redis:** freeing the seat and giving it to someone must happen together or not at all.
- **Rules:** one seat per person in line, any seat, and you can't join while holding unpaid seats (or letting them run out could hand you the same seat again). Once every seat is paid for, joining is refused, because paid tickets can't be cancelled.
- The offer appears live on the event page and in My Tickets. There is no email yet.

### 5.10 The waiting room: `POST /api/v1/events/:id/waiting-room`
The waitlist is for when the **seats** run out. The waiting room is for when too many **people** arrive at once: only N of them choose seats at a time, and the rest see their place in line instead of the seat map. An admin sets N per event on the admin page; 0 (the default) turns it off.

[`waiting_room_service.go`](internal/services/waiting_room_service.go) keeps four Redis keys per event: `line` (sorted set, ordered by arrival number), `seen` (when each person last checked in), `inside` (who has a pass, and until when) and `next` (the arrival counter). The page checks in every 3 seconds, and one Lua script does everything at once:
```
drop passes that ran out  →  already inside? answer with the pass
drop people not seen for 90 s  →  join the line if not in it yet
people ahead of me < free places?  →  move me inside, with a pass for 5 minutes
otherwise answer with my position
```
- **Never more than N inside:** Redis runs a script alone, so two people can't take the last place. Tested with 200 people arriving at once.
- **Nobody is let in while away:** you are only ever let in by your own check-in, so a pass starts when you're there to use it, and someone who closed the page never gets one. The price: their place can stand empty for up to 90 seconds.
- **The server enforces it:** `/reserve` needs a pass. The pass is a Redis entry for the logged-in user, not a token, so it can't be copied or shared. Paying needs no pass.
- **Reserving ends the pass,** so the next person gets in without waiting out the 5 minutes. When a pass runs out unused, you go to the end of the line.
- **The page shows the time left:** a countdown that stays visible over the seat map and turns red in the last minute. If people are waiting when it ends, the page puts you back in line and says why; if nobody is, you get a new pass and keep your selected seats. The countdown only displays the server's deadline, so changing it in the browser gains nothing.
- **If Redis is down, everyone is let in.** The waiting room protects the servers and keeps the sale fair; Postgres is what prevents double-booking.
- **Why Redis, not Kafka:** a Kafka topic can't answer "what's my position?", and people can't leave the middle of it. A sorted set answers both in O(log n).
- **Why polling, not WebSocket:** the check-in is also how the server knows you are still there.

**Demo:** set the waiting room to 5 on the admin page, run `JWT_SECRET=... go run ./loadtest/crowd -event <id> -people 60`, then open the event: you are behind the crowd, and your number counts down.

### 5.11 State machines
```
Seat:     available ──reserve──► reserved ──purchase──► sold
              ▲                     │
              └───cancel / expire───┘

Booking:  reserved ──► purchased | cancelled | expired
          expired/cancelled ──late payment, seat still free──► purchased
                            ──late payment, seat taken──────► refunded, stays expired
```

### 5.12 The booking assistant: `POST /api/v1/assistant/chat`
Ask in plain words, in English or Hinglish: "3 seats together near the front for the blues show", or "how long do I have to pay?". The chat opens from a button in the header.

1. **The page sends the last 10 messages.** The server stores no chat.
2. **Gemini decides which lookup it needs.** It has three: `find_events`, `find_seats` and `my_bookings`. At most 4 calls to the AI per question, and 12 seconds in all.
3. **Our code runs the lookup** and sends the result back. [`seat_finder.go`](internal/services/seat_finder.go) finds seats side by side; the AI never works out seats, prices or minutes left.
4. **The seat cards are built from the lookup, not from the AI's text,** so a card can't show a made-up seat.
5. **The fan clicks Hold seats.** That is the normal `/bookings/reserve` call, with the same locks and limits. For an event with a waiting room, the card says **Join the line** instead.

- **Why it is safe to let an AI in:** every lookup only reads, and the user comes from the login token. A trick question can't book, pay or show someone else's tickets, because no lookup does that.
- **If the AI is slow, down or out of free calls,** the chat says so and links to the events page. The answer is always 503, never 401, because a 401 would log the fan out.
- **Privacy:** the messages and the lookup results (events, the fan's own bookings) go to Google, whose free tier may use them to improve its products. Name and email are not sent. The panel says this above the message box.
- **Code:** [`assistant_service.go`](internal/services/assistant_service.go) (rules, lookups), [`gemini.go`](internal/services/gemini.go) (the API call), `Assistant.tsx` (the panel).

---

## 6. Admin journey

### 6.1 Becoming an admin
- **Registration always creates `role='user'`,** by design. The first admin is set directly in the database:
  ```sql
  UPDATE users SET role = 'admin' WHERE email = '…';
  ```
- **After that, an admin can promote others** with `POST /api/v1/admin/users/:id/promote` (or `/demote`). The person must log in again, because the role is in the JWT.

### 6.2 Two layers of protection
| Layer | Where | Purpose |
|---|---|---|
| **UI** | `<ProtectedRoute requireAdmin>` and the header's **Admin** link (only when `user.role === 'admin'`) | Convenience: hides what you can't use |
| **Server** | `RequireAdmin()` middleware | **Security:** everyone else gets **403** |
```go
role, exists := c.Get("user_role")      // set by RequireAuth from the verified JWT
if !exists || role != "admin" {
    c.JSON(403, gin.H{"error": "admin access required"}); c.Abort(); return
}
```
**Interview line: "The UI hides it; the server enforces it."** A regular user calling `POST /api/v1/events` or `DELETE /api/v1/events/:id` directly gets 403. The smoke test checks both.

### 6.3 The admin page (`/admin`)
[`AdminPage.tsx`](frontend/src/pages/AdminPage.tsx) has three sections.

**1. Venue:** `POST /api/v1/venues` with name, address and capacity. The new venue is selected automatically in the event form.

**2. Event:** `POST /api/v1/events` with venue, title, description, date and time (sent as UTC), price and number of seats.
- **The UI caps seats** at the venue's capacity, and at most 500 to keep the free database small.
- **The server inserts the event and all its seats in one transaction, with one SQL statement:**
  ```sql
  INSERT INTO seats (event_id, seat_number, status)
  SELECT $1, 'R' || ((n - 1) / 10 + 1) || '-S' || ((n - 1) % 10 + 1), 'available'
  FROM generate_series(1, $2) AS n;
  ```
  So an event can never exist without its seats, and 500 seats take one round trip instead of 500 (§13.2).

**3. Events:** a list of every event, each with its **waiting room** size (§5.10) and a **Delete** button.
- Click **Delete**, then **Confirm delete**. It's inline, with no browser pop-up.
- `DELETE /api/v1/events/:id` has a guard so one click can't wipe customers' purchases:
  ```sql
  DELETE FROM events e WHERE e.id = $1
    AND ($2 /* force */ OR NOT EXISTS (
         SELECT 1 FROM bookings b WHERE b.event_id = e.id AND b.status = 'purchased'));
  ```
  - **No tickets sold:** deleted (**204**), along with its seats and bookings.
  - **Tickets sold:** **409** *"2 tickets already sold; deleting removes those purchases"*. The row then shows **Delete anyway**, which sends `?force=true`.
  - **Unknown ID:** 404. **Malformed ID:** 400. **Non-admin:** 403.

### 6.4 Other admin abilities
These are available in Swagger at `/docs`:
- list users, promote and demote
- list venues
- `GET /api/v1/admin/queue-metrics` (Kafka queue lengths and dead-letter counts)

Admins can also browse and book like any user.

---

## 7. Background work: expiry and cleanup

A held seat that isn't paid for within **10 minutes** is released by two mechanisms: one fast, one as a safety net.

1. **Expiry worker** ([`batch_release_worker.go`](internal/services/batch_release_worker.go), every 10 s):
   - **Due bookings are claimed atomically:** a Lua script moves them from the sorted set `reservation:expiry` to `reservation:expiry:inflight`. That's a **lease**, so two workers never take the same booking.
   - **Crash recovery:** if a worker crashes, its leased items go stale and are put back in the queue.
   - **Partitioned work:** bookings are split into partitions by ID (`EXPIRY_RELEASE_*` settings), so several instances can share the work. The demo runs 1 worker to save Upstash commands.
2. **Cleanup job** ([`cleanup_worker.go`](internal/services/cleanup_worker.go), every minute): finds `reserved` bookings past `expires_at`, in case Redis lost something. If the database keeps failing, it backs off, waiting up to 15 minutes between attempts.

**Before releasing a hold that has a Razorpay order,** the server asks Razorpay whether it was paid. If it was (the customer paid at the last second), the purchase is completed instead of releasing the seat.

**Both use the same release transaction as cancel:**
- the booking becomes `expired` and the seat `available`
- it's guarded by `expires_at <= now()`, so a booking paid at the last second can't be released
- the change is published, so live seat maps update

---

## 8. The Kafka path (live on Aiven)

The demo runs it on Aiven's free Kafka. With `KAFKA_BROKERS` set:
1. **`/reserve` and `/purchase` return 202 Accepted** with a `job_id` immediately.
2. **The command is written to a Kafka topic** (`booking-commands` / `purchase-commands`).
3. **A worker consumes it and runs the same service code** (`ReserveSeats` / `PurchaseBooking`). It writes the result to Redis as `job:status:<id>` (kept 24 h).
   - **Permanent "no"s** (seat taken, ticket limit, expired booking) mark the job `failed` immediately.
   - **Temporary errors** (seat lock busy, database hiccup) are retried up to `QUEUE_MAX_RETRIES` times, then the job moves to a **dead-letter topic** (`*-dlq` by default; the demo points all three at one `dead-letters` topic).
   - **Messages are keyed by event ID,** so one event's bookings stay in order on one partition.
   - **Offsets are committed after every message, and the worker skips jobs that already finished,** so a crash replays at most one message (at-least-once delivery). A replay can't double-book, but it can report the wrong result in one rare case (§14, #17).
4. **The frontend polls** `GET /api/v1/bookings/job/:id` until the job is done (`waitForJobCompletion`).
5. **Booking events** go to `booking-events`. The consumer group `booking-event-consumers` clears the cache and sends the WebSocket updates. Malformed events go to the dead-letter topic.
6. **A queue monitor** logs alerts when queue lengths or dead-letter counts pass their thresholds.

**Managed Kafka (live since Dec 11):** the client supports SASL (PLAIN, SCRAM-SHA-256/512) over TLS with a custom CA, and the demo uses Aiven's free plan with SCRAM-SHA-512 (5 topics, 2 partitions: `booking-commands`, `purchase-commands`, `booking-events`, and one shared `dead-letters`). The app creates the topics on startup. Setup is in the README; the smoke test prints *booking mode: async via Kafka (202)* when it's on. If the broker can't be reached, `/reserve` and `/purchase` fall back to synchronous processing after 3 s. Aiven powers a free service off after about 24 h without traffic, and without the fallback bookings would fail. **It runs locally:** `docker compose up -d --build` starts Postgres, Redis, Kafka (the official `apache/kafka` image) and the API on `localhost:8080`, all self-contained. It doesn't read `.env`, so it never touches Neon or Upstash. `docker compose down -v` removes it.

---

## 9. Data model and Redis keys

### Postgres
[`internal/database/migrations.sql`](internal/database/migrations.sql)
```
users ─┬─< bookings >─┬─ seats >── events >── venues
       └─(created_by)─┴────────────────┘
Delete a venue → its events → their seats and bookings (ON DELETE CASCADE)
Delete a user  → their bookings
```
| Table | Key columns |
|---|---|
| `users` | `email` (unique), `password_hash` (bcrypt; empty for Google-only accounts, which never matches), `full_name`, `role` (`user` / `admin`), `google_id` (unique, set by Google sign-in) |
| `venues` | `name`, `address`, `capacity` |
| `events` | `venue_id`, `title`, `description`, `event_date`, `ticket_price`, `total_seats`, `waiting_room_size` (0 = off), `created_by` (`available_seats` is computed on read; the stored column is no longer used) |
| `seats` | `event_id`, `seat_number` (unique per event), `status` (`available` / `reserved` / `sold`), `reserved_until` |
| `waitlist_entries` | `place` (the order), `event_id`, `user_id`; one row per person waiting, deleted when they are offered a seat |
| `bookings` | `group_id` (seats reserved together), `from_waitlist`, `user_id`, `event_id`, `seat_id`, `status` (`reserved` / `purchased` / `cancelled` / `expired`), `total_amount`, `expires_at`, `purchased_at`, `payment_intent_id` (Razorpay order ID, or `sim_<id>` when simulated) |

### Redis
| Key | Purpose | Lifetime |
|---|---|---|
| `event:<id>` | Event cache | 1 h; cleared on any booking change |
| `seatmap:<id>` | Seat map shared by everyone watching the event | 1 s |
| `ratelimit:simple:<ip>` | 1000 requests/min per IP | 1 min |
| `ratelimit:auth:<ip>`, `ratelimit:ws:<ip>` | 20 logins/sign-ups, 30 WebSocket connects per IP per min | 1 min |
| `ratelimit:assistant-minute:<ip>`, `ratelimit:assistant-day:<ip>` | 5 assistant messages/min and 50/day per IP | 1 min, 24 h |
| admission counters (per event, per user) | Reservation admission control | 60 s |
| `waitingroom:{<event>}:line`, `:seen`, `:inside`, `:next` | Waiting room: the line, last check-ins, passes, arrival counter | 1 h after the last check-in |
| `idempotency:<user>:<key>` | Saved purchase response | 24 h |
| `idempotency:lock:<user>:<key>` | In-progress lock | 30 s |
| `reservation:expiry`, `reservation:expiry:inflight` | Expiry queue and leases (sorted sets) | Until released |
| seat-read-primary markers | Read-your-writes with a replica | 30 s |
| `job:status:<id>` | Kafka job results | 24 h |
| channel `websocket:seat_updates` | WebSocket fan-out across instances | n/a |

---

## 10. Frontend structure

- **Stack:** Vite, React 19, TypeScript, TanStack Query (data fetching and caching), axios, React Router, CSS Modules.
- **Look:** the "box office" design, with light and dark modes (toggle in the header).

| Piece | Role |
|---|---|
| `context/AuthContext.tsx` | Login state, token storage, login/register/Google sign-in/logout |
| `components/GoogleSignInButton.tsx` | Loads Google Identity Services and renders Google's button; hidden without `VITE_GOOGLE_CLIENT_ID` |
| `components/Assistant.tsx` | The booking assistant's chat and seat cards (§5.12), opened from the header |
| `components/ProtectedRoute.tsx` | Redirects to `/login` if logged out; `requireAdmin` sends non-admins home |
| `components/layout/Header.tsx` | Navigation; the **Admin** link only for admins; theme toggle |
| `pages/HomePage.tsx` | Hero, "next up" ticket, on-sale list |
| `pages/EventsPage.tsx` | All events with search |
| `pages/EventDetailPage.tsx` | Seat map, live WebSocket, reserve |
| `pages/MyBookingsPage.tsx` | Held and purchased tickets, pay (Razorpay Checkout), cancel, countdown |
| `pages/AdminPage.tsx` | Create venue and event, list and delete events |
| `services/*.ts` | API calls (`api.ts` axios client, `WS_URL`); `razorpay.ts` loads Razorpay Checkout and opens it for an order |
| `vercel.json` | Security headers (the CSP allows only the API, Razorpay and Google sign-in hosts) and sends every path to `index.html`; its old `/api/*` rewrite to Render is unused (§13.10) |

**Local dev:** `cd frontend && npm run dev`. Vite proxies `/api` (including the WebSocket) to `localhost:8080`. Set `API_PROXY_TARGET=https://ticketmaster-l6oa.onrender.com` to use the live API instead.

---

## 11. Deployment and operations

- **Backend:** a push to `main` makes **Render** rebuild the Docker image (a Go build stage, then a small Alpine image running as a non-root user), run migrations, and start the server, which takes about 1.5–5 min.
- **Frontend:** a push to `main` makes **Vercel** rebuild the React app in about 30 s.
- **Secrets:** they live in Render's environment variables and the local `.env`, which is git-ignored. `.dockerignore` keeps `.env` out of the image.
- **Environment variables added in December** (all in `.env.example`):
  - Render: `DB_READ_URL` (replica); `KAFKA_BROKERS`, `KAFKA_SASL_MECHANISM`, `KAFKA_USERNAME`, `KAFKA_PASSWORD`, `KAFKA_TLS`, `KAFKA_CA_CERT`, the topic settings; `RAZORPAY_KEY_ID`, `RAZORPAY_KEY_SECRET`, `RAZORPAY_WEBHOOK_SECRET`; `GOOGLE_CLIENT_ID`.
  - Render, for the assistant: `GEMINI_API_KEY` from Google AI Studio, with billing left off.
  - Vercel: `VITE_GOOGLE_CLIENT_ID`. It's built into the page, so changing it needs a new deploy.
  - Razorpay dashboard (test mode): a webhook to `https://ticketmaster-l6oa.onrender.com/api/v1/webhooks/razorpay` for `order.paid`, with the same secret as `RAZORPAY_WEBHOOK_SECRET`.
  - Google Cloud: an OAuth web client whose authorized JavaScript origins are the Vercel site and `http://localhost:5173`.
- **Observability:**
  - `/health`: health check
  - `/metrics`: Prometheus metrics, including queue metrics
  - structured access logs with `request_id`
  - Swagger at `/docs`

### Free-tier limits
| Service | Limit | What it means here |
|---|---|---|
| Render | 0.1 CPU, 512 MB, 750 h/month, **sleeps after 15 min** | About 120–200 API requests/s measured; wake it before the demo |
| Neon | 100 CU-hours/month, 1 GB, sleeps after 5 min | Awake whenever Render is awake |
| Upstash | 500K commands/month, 250 MB, 10 GB bandwidth | About 2 commands per API call; the expiry worker uses about 360–720 per hour while awake |
| Vercel | 100 GB transfer, non-commercial use | Not a concern |
| Neon read replica | Shares the project's compute hours | Sleeps with the primary |
| Aiven Kafka (Free-0) | 5 topics, 2 partitions, **powers off after ~24 h idle** | Power it on before a demo; bookings fall back to synchronous meanwhile |
| Razorpay | Test mode | Free; no real money moves |
| Google sign-in | Free | While the OAuth app is in "Testing", only listed test users can sign in |
| Gemini (3.5 Flash-Lite) | 15 calls/min and 500/day, shared by all visitors | A question takes 2–3 calls: about 5 questions a minute |

**Never use an uptime pinger** to keep Render awake. Running all month, it would use up Neon's compute hours by about day 16 and push past Upstash's command limit.

---

## 12. Testing

| Test | What it proves | Run it |
|---|---|---|
| `scripts/smoke_test.sh` | **42 end-to-end checks (44 with Razorpay keys)**: health, **CORS preflight**, **the legacy `/api` alias**, admin, venue and event creation, **a forged Google token refused**, **weak password refused**, 10 users racing for 1 seat (1 wins), seat blocking, start payment, **with Razorpay: an unpaid purchase refused and an unsigned webhook refused** (it then marks the booking paid in the database, as the webhook would, since a script can't pay through the checkout), purchase, idempotent replay, **another user's same key isn't replayed**, my-bookings, 403s for non-admins, **more than 10 seats at once refused**, **two seats held together, or neither if one is taken**, **a waiting room for one (the second person waits, can't reserve, then gets in)**, **the assistant needs a login, and answers or says it can't**, **delete refused with a sale (409), then forced (204)**. Works with Kafka on (follows the 202 jobs) or off, and prints which mode ran. Deletes everything it created. Uses 16 of the 20 auth calls per minute, so wait a minute between runs. | `./scripts/smoke_test.sh [base_url]` |
| `TestReserveSeatConcurrentBuyers` | **50 goroutines race for one seat** against real Postgres. Checks exactly 1 winner, 49 clean rejections, 1 active booking, the right seats held and free, **1 seat left** (computed count), and exactly 1 live update. Passes under `-race`. | below |
| `TestReserveSeatTicketLimit` | **One buyer fires 12 reservations at once**: exactly 10 succeed and 2 get the ticket-limit error. It caught a real bug in the first version (below). | below |
| `TestDeleteEventProtectsSoldTickets` | An event with a sold ticket is refused without `force`, the purchase survives, the forced delete removes everything, and a second delete gets "not found" | below |
| `waitlist_test.go` | **The line is respected**: 10 seats released at once with 15 people waiting, 10 joining late and 10 trying to grab the seats directly; the first 10 get exactly one each. Also: joining as the last hold ends, and **two events offering seats to the same people without a deadlock** | below |
| `waiting_room_test.go` | **Never more inside than allowed**: 200 people arrive at once at a room for 10, and everyone gets a turn. Also: strict order, each way a place frees up, and everyone let in when Redis is down | `TEST_REDIS_URL=redis://localhost:6379 go test ./internal/services -run WaitingRoom` |
| `booking_atomicity_test.go` | **Reserving several seats is all-or-nothing** (no rows and no live-map updates after a failure), **a delete waits for a purchase in progress** and is then refused, the database refuses a second active booking per seat, and a paid booking whose seat is gone is refunded once (fake store and gateway, no database needed) | below |
| `TestSeatMapCache` | The seat map is answered from the copy, the copy lasts at most a second, and a read-your-writes request skips it | `TEST_DATABASE_URL=… TEST_REDIS_URL=… go test ./internal/services -run SeatMapCache` |
| `TestSeatMapShowsOwnChange` | **With a lagging replica, a buyer sees their own hold at once**, through the real routes; My Tickets shows it too; visitors without a login, or with a bad token, still get the public map | `TEST_DATABASE_URL=… TEST_REDIS_URL=… go test ./internal/routes` |
| `TestAssistant` | **The assistant through the real routes, with a stand-in AI**: finds seats and holds none, is never told about other people's tickets, stops after 4 calls, and every failure is a clean 503 | `TEST_DATABASE_URL=… TEST_REDIS_URL=… go test ./internal/routes -run Assistant` |
| `TestAssistantEval` | **25 questions to the real AI**: plain, vague, Hinglish, follow-ups and tricks. Checks each answer, that every seat offered is free, that nothing was made up, and that no booking changed. Jan 2: **25 of 25 understood, 0 unsafe**, typically 1.6 s, slowest 2.6 s | See the README; only runs with `ASSISTANT_EVAL=1` |
| `TestFindSeatsTogether` | Seats side by side: gaps, row ends, S10 after S9, groups bigger than a row | `go test ./internal/services -run FindSeats` |
| `seatMap.test.ts` | A change just heard wins over an older seat map; after a few seconds the server's answer wins again | `cd frontend && npm test` |
| `TestReadsFallBackToPrimary` | Reads keep working when the replica dies under a running server or never answers at startup, and return to it once it is back | `TEST_DATABASE_URL=… go test ./internal/database` |
| `TestMigrationReleasesLock` | The migration lock is free once a migration ends, so a new version of the server doesn't wait for the old one at startup | `TEST_DATABASE_URL=… go test ./internal/database` |
| `TestIdempotencyKey` | Replay, 422 for a reused key with another body, retry allowed after a 4xx, blocked after a 5xx | `TEST_REDIS_URL=redis://localhost:6379 go test ./internal/middleware` |
| Payments tests | A fake Razorpay server: paid and unpaid orders, an authorized payment captured once, bad keys, refunds made once and skipped when already refunded; the webhook refuses missing, wrong or tampered signatures; `TestCompletePaidPurchase` (real Postgres) covers paying after the hold ran out, with the seat still free or taken | `go test ./internal/...` |
| Google sign-in tests | `TestGoogleVerifier`: a valid token passes; wrong audience, wrong issuer, expired, unknown key, forged signature and garbage are refused. `TestGoogleLogin` (real Postgres): create, sign in again after an email change, unverified email refused, link to a password account (password still works), a second Google account refused | `go test ./internal/services -run Google` |
| Kafka client config tests | Plaintext, SCRAM, bad mechanism, bad CA, CA with escaped newlines | `go test ./internal/config` |
| WebSocket load test (local script, not in the repo) | **60,000 concurrent WebSocket clients on one server instance** (Dec 2, 8-core laptop, no Kafka): all 60,000 connected in 10.6 s, every seat update reached **all 60,000** in 5 of 5 rounds (p50 164–309 ms, p99 under 440 ms), 0 dropped, about **20 KB per connection** (1.2 GB peak), 0 errors. Each simulated client gets its own IP (`CF-Connecting-IP`) so the 30-per-IP connect limit doesn't stop it, and they're spread over 4 loopback addresses, because one address only allows about 28K connections to one port. | Ran locally; script kept private |

```bash
set -a && . ./.env && set +a
TEST_DATABASE_URL="$DATABASE_URL" go test ./internal/services -count=1 -race -v
```
The Go tests create and delete their own data, and skip when `TEST_DATABASE_URL` isn't set.

---

## 13. What was fixed and why

These make good interview stories: what you found, why it mattered, and what you changed.

### 13.1 Event-row hotspot (commit `acabad3`)
- **Found:** while writing the concurrency test, every reservation began with `UPDATE events SET available_seats = available_seats - 1`. That **locks the event row until commit**, so all bookings for one event ran **one at a time**, even for different seats. During a hot ticket drop, that's the throughput ceiling.
- **Fix:** booking transactions no longer touch the event row; "seats left" is computed from the seats table when read. Reservations for different seats now proceed in parallel, and only the same seat conflicts.
- **Trade-off:** each event read does a `COUNT(*)` over that event's seats, using the `(event_id, seat_number)` index. That's fine here. At very large scale, you'd add a partial index on available seats, a Redis counter, or sharded counters.

### 13.2 Event creation wasn't atomic (commit `acabad3`)
- **Before:** the event insert and the seat inserts ran in separate transactions, one statement per seat. If seat creation failed, you'd get an event with no seats, and 500 seats meant 500 round trips.
- **After:** one transaction with one `generate_series` INSERT.

### 13.3 Idempotency gaps (commit `acabad3`)
- **The frontend never sent an `Idempotency-Key`,** so only API clients were protected. It then sent `purchase-<booking id>`; since the Razorpay work it sends one key per payment attempt (§5.7).
- **Keys were global, not per user,** so anyone sending the same key would get the first user's saved response. They're now `idempotency:<user>:<key>`, and the smoke test checks that another user can't get your saved response.

### 13.4 Rate limit could be bypassed (commit `acabad3`)
- **Before:** Gin trusted `X-Forwarded-For`, so changing it gave a fresh limit. Confirmed: 1200 requests got zero 429s.
- **After:** the IP comes from Cloudflare's `CF-Connecting-IP`. Verified live: a fake `X-Forwarded-For` no longer changes the rate-limit key.

### 13.5 NULL description caused a 500 (commit `acabad3`)
Any event row with a NULL `description`, for example one inserted by SQL, made `/events` and `/events/:id` fail. Reads now use `COALESCE(description, '')`.

### 13.6 Live seat maps (commit `12b78ae`), plus reconnect (`acabad3`)
- **Before:** WebSocket updates were only sent from the Kafka workers, so with Kafka off nothing was sent. `/ws` also required a login header that browsers can't send.
- **Now:** `HubEventPublisher` broadcasts every change, `/ws` is public, the page subscribes, and it reconnects with backoff.

### 13.7 Admin features (commits `458967a`, `03a4aa9`)
The admin page for venues and events, and event deletion with the sold-ticket guard.

### 13.8 Smaller fixes
- **Swagger was empty (commit `47f2233`):** `/swagger/doc.json` returned 500 because nothing imported the `docs` package, and the spec pointed "Try it out" at `localhost:8080`. Both fixed, and all 23 endpoints are documented, including `DELETE /events/{id}` and the `/ws` protocol.
- **The repo couldn't build when cloned:** `.gitignore` rules had excluded `cmd/server/` and `frontend/index.html`.
- **Read-only Redis URL:** the first Upstash URL was the read-only one, so writes silently failed.
- **Smoke test clutter and leftover admins:** it now uses a temporary admin and deletes everything it created.
- **Weak demo admin:** `demo-admin@example.com` (`demo1234`, public in the repo) was demoted, then deleted in the Nov 30 cleanup.
- **Database cleanup (Nov 30):** 89 test users, 8 test events (with their seats and bookings) and 7 test venues removed. The events went through the admin `DELETE` endpoint, so their Redis cache was cleared too.

### 13.9 Security hardening (Nov 30)
- **Passwords:** both accounts moved off `123456`; new sign-ups need 8 to 72 characters.
- **Brute force:** login and register had **no rate limit at all**. Now 20 per IP per minute, which also stops floods of slow bcrypt hashes from pinning the 0.1 CPU.
- **Seat hoarding:** bulk-reserve took **500 seats per call** with no admission control, so one free account could hold a whole show and re-hold it every 10 minutes. Now one account can hold or buy **at most 10 seats per event** (enforced inside the reservation transaction, on every path), bulk-reserve takes at most 10 seats, and it goes through the same admission control as single reserves.
  - **The bug the test caught:** the first version locked the buyer and counted in *one* SQL statement. Postgres takes a statement's snapshot *before* it waits for the lock, so all 12 parallel requests counted 0 and all succeeded. Splitting it into lock, then count (a new statement with a fresh snapshot), fixed it: 10 succeed and 2 are refused, every run.
- **Memory abuse:** request bodies are capped at 1 MB; WebSocket frames over 1 KB close the connection; a connection can subscribe to at most 50 events; WebSocket connects are limited to 30 per IP per minute.
- **Database growth:** an event can have at most 10,000 seats (one row each, on a 1 GB free database).
- **Leaked internals:** venue and bulk-reserve errors used to echo raw database errors to the client; they now return a generic message and log the details.
- **Browser hardening (Vercel):** a Content-Security-Policy (scripts only from the site itself plus the one inline theme script, pinned by hash; connections only to the API and its WebSocket), `frame-ancestors 'none'` and `X-Frame-Options: DENY` against clickjacking, and `nosniff`. HSTS was already on.
- **Dependency:** `go-redis` 9.3.0 → 9.7.3 for CVE-2025-29923 (replies could be matched to the wrong command).
- **Checked and already fine:** tokens are rejected if forged with the default secret or with `alg: none` (tested live); the JWT secret is 64 characters; SQL is parameterised everywhere; bookings check ownership; registration can't create admins; no secrets are in the git history.

### 13.10 Site down: Cloudflare challenged the Vercel proxy (Nov 30)
- **Symptom:** login, and every other API call from the site, returned **429**. Calls straight to Render worked.
- **Cause:** the 429 wasn't ours (the body was HTML, not our JSON). Its header said `cf-mitigated: challenge`: Render's Cloudflare had started showing a bot challenge to requests coming from Vercel's servers, and a server-side rewrite can't solve one.
- **Fix:** the browser now calls the API on Render directly. The backend sends CORS headers (any origin is fine because auth is a bearer token, not a cookie), and the CSP allows the Render host. Side benefit: each visitor now gets their own rate-limit bucket instead of sharing Vercel's IP.
- **Lesson:** a proxy you don't control is a dependency; check whose error page you're looking at before debugging your own code.

### 13.11 API versioning (Dec 2)
- All routes moved under `/api/v1`; the frontend, Swagger and the smoke test use it.
- `/api` stays as a deprecated alias (`Deprecation` and `Link` headers), so nothing that used the old paths broke. Both prefixes are registered from one loop over the same handlers and middleware, and the rate-limit and idempotency keys don't include the path, so a client can't double its budget by switching prefixes.

### 13.12 Kafka bugs found by running it locally (Dec 3)
Running the Kafka path end to end in Docker (reserve, purchase, 10 buyers racing, then a hard crash) found four bugs. None of them affected the live site, which ran without Kafka at the time.
- **Half the partitions were never read.** `routes.go` created a second queue, and creating a queue joins the consumer group. Kafka gave that idle member 3 of the 6 partitions, so bookings for any event hashed there sat unprocessed forever. **Fix:** one queue per process, created in `main.go` and passed to the routes.
- **Every failure was retried, then dead-lettered.** A normal "seat already taken" was retried 3 times and landed in the DLQ, which is meant for jobs that broke. **Fix:** permanent errors mark the job `failed`; only temporary ones retry (`isPermanentBookingError`, with a unit test).
- **The queue-depth metric only went up,** because failed messages never decremented it. Fixed by the same change: once the outcome is recorded, the message counts as handled.
- **A crash replayed old jobs.** Offsets were only committed when a consumer-group generation ended, and that commit also skipped one message if nothing had been read. After a `SIGKILL`, the last round's successful jobs were re-run and flipped to `failed`; a released seat could even have been reserved again. **Fix:** commit after every message, and skip jobs whose status is already final (idempotent consumer). Verified: after a crash, statuses are unchanged and nothing is reprocessed.
- **The local Docker setup itself:** `docker-compose.yml` loaded `.env` (the live Neon and Upstash URLs win over `DB_HOST`/`REDIS_HOST`), and its Bitnami Kafka image is no longer published. It's now self-contained and uses `apache/kafka:3.7.0`.

### 13.13 Kafka and the read replica went live (Dec 11)
- **Kafka:** Aiven's free plan needs SASL over TLS, which the client didn't support. Added SASL (PLAIN, SCRAM-SHA-256/512) and TLS with a custom CA, built once from config and used by producers, consumers, the admin client that creates topics, and the dead-letter writers. Tested first against a local SASL broker, then against Aiven, then in production: the smoke test runs in *async via Kafka (202)* mode.
- **Fallback:** if Kafka can't take a command within 3 s (for example, Aiven powered the free service off), `/reserve` and `/purchase` process it synchronously instead of failing.
- **Smoke test:** it assumed 201/200 answers, so it failed as soon as Kafka was on. It now follows each 202 job to its result.
- **Read replica:** a Neon read replica on the direct (not pooled) host, set as `DB_READ_URL`. The existing read routing started using it; checked by seeing the live app's seat query on the replica.

### 13.14 Payments with Razorpay (Dec 11)
- **Why Razorpay:** Stripe doesn't onboard accounts from India. Stripe was removed and prices are shown in rupees.
- **Design:** the server never trusts the browser's "paid". It asks Razorpay for the order's status before recording a purchase, and the signed `order.paid` webhook covers a browser that closes after paying. A payment that lands after the hold ran out keeps the seat if it's still free and is refunded automatically if not. Razorpay orders can't be cancelled, so that late-payment path is the only safe answer.
- **Bug: My Tickets didn't wait for Kafka.** With Kafka on, purchase answers 202, but the page treated that as done and refreshed before the job ran. It now waits for the job's result.
- **Bug: the payment window never opened in production.** The CSP only allowed the site's own scripts, so the browser blocked Razorpay's `checkout.js` ("Could not load the payment window"). It worked locally because the dev server sends no CSP. Fixed by allowing exactly Razorpay's script, frame, API and image hosts, and checked by serving a production build locally with the production header.
- **Smoke test:** with real keys, an unpaid purchase is refused, so the test now detects the payment mode (§12).

### 13.15 Sign in with Google (Dec 11)
- The server verifies Google's ID token itself (signature against Google's certificates, audience, issuer, expiry) and issues its usual JWT, with no new Go dependency: `golang-jwt` was already there.
- **Account takeover was the risk to design against:** linking by email only happens when Google says the email is verified and is authoritative for it (Gmail, or Workspace with `hd`; added after a security review, following Google's guidance), accounts are then matched by Google's stable `sub` rather than the email, and an account linked to one Google account can't be claimed by another. Google-only accounts get an empty password hash, which bcrypt never matches.
- The CSP allows Google's sign-in hosts, and the button only appears when a client ID is configured.

### 13.16 API and transaction review (Dec 22)
- **Bulk reserve wasn't atomic.** It ran one transaction per seat and cancelled the winners if one failed. Other buyers briefly saw those seats as taken, and live maps kept showing them as held because the rollback was never published. **Fix:** one transaction for all seats, published only after commit. Single reserve uses the same code path.
- **Deleting an event could erase a ticket bought at the same moment.** **Fix:** the delete locks the event and its bookings, waits for purchases in progress, then counts the sales. Reservations lock the event first too, so the two can't deadlock.
- **An unknown seat number answered 500** (and was retried, then dead-lettered, through Kafka). Now 404, and permanent.
- **One error, one status.** Four separate error mappings disagreed (an unknown event was 404 on reserve but 400 on bulk reserve). One table now decides: state conflicts are 409, someone else's booking is 404 everywhere, and unexpected errors are logged but never shown.
- **Any logged-in user could read any job's status** if they knew its ID. Jobs now carry their owner.
- **SOLID:** `BookingService` depends on two small interfaces (`BookingStore`, `PaymentGateway`) instead of concrete types, so the refund path is unit-tested with fakes. Handlers no longer import the repository layer. Unused repository methods that changed seats or bookings outside a transaction were deleted.
- **A refunded customer could get the seat for free.** After a late payment was refunded, Razorpay still reports the order as "paid", so asking again once the seat was free recorded a purchase with no money behind it. **Fix:** the payment itself must be captured and not refunded.
- **Events could be larger than their venue.** Only the admin form limited the seats; the API now refuses it (400).
- **Buying several tickets:** seats reserved together share a `group_id` and are paid, cancelled and expired as one (§5.5).
- **Smaller fixes:** empty lists are `[]` instead of `null`, a database error on `GET /venues/:id` is 500 instead of 404, and two simultaneous sign-ups with one email give 409 instead of 500. Swagger is generated from the code again.

### 13.17 Waitlist (Dec 22)
- Added the waitlist (§5.9). The README used to list a "virtual waiting room" that was never wired up; it now describes the waitlist.
- **A deadlock its test caught:** the ticket limit used to lock the buyer's `users` row. Two events offering seats to the same waiting people in opposite order each held one row and waited for the other. **Fix:** an advisory lock per buyer *and* event.

### 13.18 Waiting room (Dec 22)
- Added the waiting room (§5.10), and removed an unused middleware of that name, which was only a rate limit per IP.

### 13.19 Live seat map: too many reloads, and late messages (Dec 31, commit `1b6ec86`)
- **Every change made every viewer load the whole map again:** 1,000 viewers meant 1,000 loads per booking. **Fix:** load the map once, then update only the seat named in each message. Full loads share a copy that Redis keeps for 1 second (§5.4).
- **Every change was sent twice, about a second apart.** The booking worker broadcast it, and so did the Kafka event consumer. Once the page trusted each message, a late copy could have shown an old status. **Fix:** with Kafka on, only the event consumer sends updates.
- **Kafka added a second to every booking.** The Go client waits up to 1 s to fill a batch before sending, and each message here travels alone. **Fix:** `BatchTimeout` of 10 ms. Measured locally: holding a seat went from **1,064 ms to 47 ms**, and buying from 1,079 ms to 118 ms.
- **Old events could be replayed to live maps.** Without a saved position, the event consumer started at the oldest message. It now starts at the newest.
- **The 30-second safety reload would never have run on a busy event,** because TanStack Query's `refetchInterval` starts again after every update. It has its own timer now.

### 13.20 Read-your-own-writes never ran (Dec 31, commit `93007cb`)
- **Problem:** a buyer could hold a seat, load the map again and see it as free while the replica was behind. The code to prevent that existed, and these docs said it worked, but the seat map route is public and never read the login, so it never knew whose map it was.
- **Fix:** the route reads the token when there is one (`OptionalAuth`). For 30 s after your own change, your map comes from the primary.
- **Lesson:** each part looked right on its own. The new test goes through the real routes, with a database connection frozen in the past as the lagging replica, and it failed before the fix.

### 13.21 A deploy stuck on "No open ports detected" (Dec 31, commit `d28e0c2`)
- **Problem:** Render started the new version, which connected to Postgres and then went silent. It was waiting for the migration lock, which the old server still held long after its own migration.
- **Cause:** `pg_advisory_lock` belongs to the *connection*, and the unlock ran after the transaction had ended, so it failed silently. The lock went back into the connection pool and stayed until that connection was replaced, up to about 5 minutes later. So a deploy only got stuck if the old server had started recently.
- **Fix:** `pg_advisory_xact_lock`, which Postgres releases when the transaction ends, whether it commits or fails. Reproduced first with two local servers: the second one hung before the fix and was ready in 0.12 s after it.
- **Impact:** the old version kept serving, so there was no downtime. In the deploy that shipped the fix, all 27 health checks passed.

### 13.22 Smaller problems (Dec)
- **429 errors that weren't ours:** the API's limits weren't the cause. Render's Cloudflare layer was challenging one internet connection after many requests from it, and stopped after about 80 s without traffic. Before blaming the rate limiter, check whether the 429 is HTML with a `cf-mitigated` header (Cloudflare) or our JSON.
- **People inside the waiting room could miss their deadline** (commit `7337e9e`). The page only said "Reserve by 7:05 PM". It now has a countdown, a warning in the last minute, and a message that says why you are back in line (§5.10).

### 13.23 A dead replica took the pages down (Dec 31, commit `82a2a13`)
- **Found by breaking things on purpose:** Redis, Kafka and the replica were each stopped under a running local server. Without Redis or Kafka, bookings still worked. Without the replica, the event list, seat maps and My Tickets all answered 500, because the switch to the primary was only made once, at startup. A replica that accepted connections but never answered also kept the server from starting at all.
- **Fix:** the read pool's connections go to the replica or, if it can't be reached within 5 s, to the primary ([`read_fallback.go`](internal/database/read_fallback.go)). It is in one place, so no query had to change. Connections are replaced every 5 minutes, which is also how reads return to a replica that is back.
- **Tested:** the replica was killed under a running server, and 30 requests sent at once right afterwards all succeeded.
- **Limit:** a replica that freezes in the middle of a query still holds that query up, because queries have no time limit of their own.

### 13.24 Two endpoints for one job
- **Problem:** `/reserve` took one seat and `/bulk-reserve` took a list. They shared a transaction but behaved differently: one seat went through Kafka, several skipped it, and the replies had different shapes. A rush of people buying pairs would have hit the database directly.
- **Fix:** `/reserve` takes a list, and the whole list is one Kafka job. `/bulk-reserve` is gone.
- **Cost:** a booking for several seats now waits for a worker like any other, and the page asks for the result once a second, so it can take about a second longer.
- **For the switch:** the old one-seat format still works, both in requests and in jobs already queued. A page opened before the update gets a 404 when it books several seats, until it is reloaded.

### 13.25 My Tickets could miss a hold you just made (Jan 2)
- **Problem:** My Tickets read from the replica, which can be a moment behind. That was a known gap, and the assistant made it matter: its card says "Pay in My tickets" right after a hold.
- **Fix:** that one query reads from the primary. It is one person's own rows, so the load is small. Seat maps and event pages still use the replica.
- **Tested** through the real routes with a lagging replica; the test failed before the fix.

### 13.26 The assistant quoted a rule instead of looking (Jan 2)
- **Found by using it, not by the test:** asked "how long do I have to pay?" in the middle of a chat, it answered "10 minutes" from its rules instead of checking the minutes left. All 25 test questions had missed this, because that one was only asked at the start of a chat.
- **Fix:** its rules now say to look up the real hold first, and the test asks the question mid-chat.

### 13.27 Shows that were over could still be booked (Jan 2)
- **Found by using the live site:** the events page listed a December show as on sale, while the assistant said "we don't have" it. Checking why showed the real problem: nothing in the booking code looked at the date.
- **Fix:** the reservation transaction now refuses an event that has started (409). The events page lists upcoming shows only, an old link says "This event is over", and the assistant says when a show was instead of claiming it doesn't exist.
- **Still possible:** in the first minutes after a show starts, a hold that runs out is still offered to the waitlist.

---

## 14. Still open: honest gaps

| # | Gap | Notes |
|---|---|---|
| 1 | **Say "60K concurrent WebSocket connections", not "50K+ concurrent requests"** | **60K concurrent WebSocket connections is measured** (§12): one instance, on a laptop. HTTP throughput is only measured on Render's free plan (about 120–200 API requests per second). Nothing has measured "50K concurrent requests", and the README no longer claims it. |
| 2 | **Payments are in test mode** | Going live needs Razorpay account activation (KYC) and live keys. There's no admin refund screen; refunds only happen automatically for late payments. |
| 3 | **Events are published after the commit, not with it** | If the process dies between the two, the booking is safe but its cache clear and live update are lost. Fix: a transactional outbox. |
| 4 | **The assistant runs on a free AI plan** | All visitors share 15 AI calls a minute and 500 a day, so a few busy people can use it up; the chat then says it can't answer. Going over 50 messages a day also keeps an IP out until 24 h after its last try (see 19). Fix: a paid plan with a spending cap, and limits per account. |
| 5 | **Tokens can't be revoked** | JWTs live 24 h in `localStorage`; a logout or password change doesn't end old sessions. Rotating `JWT_SECRET` on Render logs everyone out. |
| 6 | **The ticket limit is per account** | Sign-up needs no email verification, so a determined scalper can make more accounts (slowed by the 20/min sign-up limit). Google sign-in only accepts verified emails, but anyone can make Google accounts. Real fixes: phone verification, CAPTCHA, a queue. |
| 7 | **Free tier can be flooded** | Any 0.1-CPU server can be overwhelmed by enough traffic; the limits raise the cost, they don't make it immune. |
| 8 | **Deleting an event never refunds** | A forced delete erases paid bookings without refunding them, and a payment that arrives after its event was deleted is kept. Fix: cancel events (refund, then mark cancelled) instead of deleting them. |
| 9 | **List endpoints aren't paginated** | Events, venues, users and my-bookings return everything. Fine at this size; cursor pagination changes the response, so it needs the frontend too. |
| 10 | **Cold start** | The first requests after 15 idle minutes time out (10 s) while Render wakes up. A frontend retry for GET requests would hide it. |
| 11 | **Venues can't be deleted from the UI** | API or SQL only. |
| 12 | **The stored `available_seats` column is stale** | Harmless, since it's no longer read; a migration could drop it. |
| 13 | **Razorpay's bank window can close itself on a tiling window manager** | Seen on Hyprland in every browser: the test bank popup closes a fraction of a second after opening, unless it's floating. Fine on Windows and other desktops; on Hyprland use a floating workspace. |
| 14 | **Local hold countdown is off on a non-UTC machine** | `bookings.expires_at` is `timestamp without time zone` and Go writes local time, so on an IST laptop My Tickets shows about 5 h 30 min too long. Production runs in UTC, so it's correct there. Fix: `timestamptz`. |
| 15 | **Waitlist offers are only shown on the site** | Someone who isn't looking misses their 10 minutes and the seat moves on. Fix: email or push. |
| 16 | **The waiting room is first come, first served, per account** | Someone with ten accounts gets ten places (see 6). Big ticket sites also shuffle everyone who arrived before the sale opened, so a fast connection is no advantage. The seat map API itself stays public: only reserving is blocked without a pass. |
| 17 | **A crash at the wrong moment can report a held seat as "failed"** | If a Kafka worker dies after the booking commits but before it saves the job's result, the replay finds the seat taken, by the same buyer, and reports a failure. The seat is safe and shows in My Tickets. Fix: recognise the buyer's own booking on replay. |
| 18 | **A hold can be extended without limit** | Every click on Pay guarantees 5 more minutes, so someone could keep a seat without paying. Fix: a maximum total time, such as 20 minutes. |
| 19 | **Retrying while rate-limited keeps you limited** | A refused request restarts the 60 s window, so someone who keeps clicking stays blocked. Fix: leave the window's end alone on refusal. |
| 20 | **The waiting room polls** | Everyone in line checks in every 3 s, so 5,000 people make about 1,700 requests per second, far more than the free server's 120–200. Fix: check in less often further back in the line. |
| 21 | **The assistant's score is a small sample** | 25 questions, written by the developer, on made-up events. Real fans will ask things it gets wrong. That is why it can only look things up. |
| 22 | **Old waitlist rows are never cleaned up** | Rows for events that sold out or have passed stay until the event is deleted. Harmless; a daily job would do. |

---

## 15. Interview cheat sheet

**"How do you prevent double-booking?"**
One transaction per reservation: lock the seat row with `SELECT … FOR UPDATE NOWAIT`, check its status while holding the lock, mark it reserved and insert the booking, then commit. `NOWAIT` makes losers fail immediately with 409 instead of queuing. Proven by a Go test: 50 concurrent buyers, exactly 1 wins.

**"How do you prevent duplicate charges?"**
Two layers. First, an idempotency middleware: the client sends a key, the first successful response is stored in Redis for 24 h and replayed on retries, a `SETNX` lock handles concurrent duplicates, and keys are scoped per user. Second, the database: `CompletePurchase` locks the booking row and returns it unchanged if it's already purchased. The key covers a repeated *request*; each click on Pay makes a new key, and there it's the single Razorpay order per booking that protects the customer.

**"What happens if someone holds a seat and leaves?"**
Holds last 10 minutes. A Redis sorted-set queue with leases releases them within about 10 s of expiry, and a database scan every minute catches anything Redis missed. Releases are guarded by `expires_at <= now()`, so a last-second payment wins.

**"Where's the bottleneck?"**
It *was* the event-row counter that serialized every booking for an event; I found it while writing the concurrency test and removed it. Now it's the single 0.1-CPU instance (bcrypt-heavy logins most of all), then Postgres connections. Kafka already absorbs booking spikes (202 Accepted, workers drain the queue) and a read replica serves seat maps and event pages. Next: more instances (the server is stateless, and WebSocket fan-out uses Redis pub/sub) and more partitions.

**"How does real-time work across multiple servers?"**
Each instance runs a WebSocket hub. A booking change is broadcast to local subscribers and published to a Redis channel; every other instance receives it and forwards it to its own clients. Redis is needed even with Kafka, because in a consumer group each event reaches only one instance. The live site runs one instance; this is what allows more.

**"How do you keep the seat map fast and correct?"**
The page loads it once and then changes only the seat named in each WebSocket message. Full loads come from a copy Redis keeps for 1 second, then from the replica. The map is only a guide: reserving checks the primary under a row lock. After your own change, your reads go to the primary, so you always see your own seat.

**"Tell me about a production problem you solved."**
A deploy hung with no open port. The new server was waiting for a migration lock that the old one still held: I used a session-level advisory lock, and the unlock ran after the transaction had ended, so it failed silently and the lock stayed with a pooled connection. I reproduced it with two local servers, switched to a transaction-level lock that Postgres releases itself, and added a test (§13.21).

**"Tell me about a performance problem."**
Every booking through Kafka took over a second. The client library waits up to a second to fill a batch, and my messages travel alone. Setting that to 10 ms took holding a seat from 1,064 ms to 47 ms, measured locally (§13.19).

**"Why is the WebSocket public?"**
Browsers can't set auth headers on WebSocket connections, and it only streams seat status, which is already public through the REST API. Nothing sensitive goes over it.

**"What stops one person from grabbing every seat?"**
A limit of 10 tickets per account per event, enforced inside the reservation transaction: lock that buyer and event (an advisory lock), count their active seats, then reserve. The lock and the count must be separate statements, because Postgres takes a statement's snapshot before it waits for the lock; my concurrency test caught exactly that. Admission control also caps each user at 10 reserve calls per minute. Next steps would be verified accounts and a queue.

**"What happens when 10,000 people open the same event at once?"**
The event's waiting room lets in N at a time; everyone else is in a first come, first served line in Redis and sees their position. One Lua script admits people, so it can never let in too many. Reserving without a pass gets 403 before it reaches Kafka or Postgres. If Redis fails, everyone gets in: the sale gets slower, but the row locks still prevent double-booking.

**"How do you stop password guessing?"**
bcrypt makes each guess slow, login returns the same error for a wrong email or a wrong password, and login/register are limited to 20 per IP per minute in Redis. The browser calls the API directly, so that limit is per visitor.

**"How do you version the API?"**
URL versioning: everything is under `/api/v1`. The unversioned `/api` still works but marks responses `Deprecation: true` with a `Link` to `/api/v1`, so old clients get a migration window instead of breaking. A breaking change would go in `/api/v2` alongside v1. I chose the URL over a header because it's visible in logs and easy to route and cache.

**"What happens if a Kafka worker crashes mid-job?"**
Delivery is at-least-once: the offset is committed after each message, so a crash replays at most the one in flight. The worker checks the job's status in Redis and skips jobs that already finished. The database is the final safety net, because the seat row lock means a replayed reservation can't double-book. I found this by actually killing the worker locally: before the fix, a crash re-ran a whole batch and flipped successful jobs to "failed".

**"How do payments work, and what if the browser lies?"**
Razorpay in test mode. Clicking Pay creates a Razorpay order and extends the hold by 5 minutes; card or UPI details go from the browser straight to Razorpay. Afterwards the server asks Razorpay whether the order is paid before it records anything, so a faked "success" gets 402. A signed `order.paid` webhook covers a closed tab. If the payment lands after the hold expired, the customer keeps the seat if it's free; if someone else took it, the payment is refunded automatically.

**"How does Google sign-in work, and can it take over accounts?"**
The browser gets an ID token from Google; the server verifies its signature against Google's keys plus the audience, issuer and expiry, then issues our normal JWT. It only links to an existing account when Google says the email is verified and owns it (Gmail, or Workspace with the `hd` claim), because other verified addresses can change hands; after that it matches on Google's stable user ID, and an account already linked to one Google account can't be claimed by another.

**"How is admin access enforced?"**
The role is inside the signed JWT. The UI hides admin pages, but the server's `RequireAdmin` middleware is what enforces it; calling admin endpoints directly as a user returns 403.

**"How did you add AI, and can it go wrong?"**
A booking assistant. The AI understands the question and picks one of three read-only lookups; my code runs it and builds the seat card. It can't book, pay or see other people's tickets, because no lookup does that, so the worst a trick question gets is a wrong sentence. Holding a seat still takes the fan's own click and goes through the same row lock. I scored it on 25 questions, including Hinglish and tricks: 25 understood, no made-up seats. Using it by hand still found a mistake the test had missed (§13.26).

**"What would you do next?"**
Measure real load with k6 through Kafka; Razorpay live mode with an admin refund screen; Redis-based seat holds for extreme spikes; frontend retries for cold starts; revocable sessions and audit logs for admin actions.

### Resume bullets (accurate as of now)
> • Built a ticketing backend in Go with an async booking pipeline on Kafka (202 Accepted, retries, dead-letter topics, SASL/TLS to managed Aiven Kafka) and a synchronous fallback; deployed live on Render, Vercel, Neon (with a read replica) and Upstash.
> • Integrated Razorpay payments (server-side payment verification, HMAC-signed webhooks, automatic refunds for late payments) and Google sign-in (server-side ID-token verification, verified-email-only account linking).
> • Prevented double-booking and duplicate charges with PostgreSQL row-level locks (`SELECT … FOR UPDATE NOWAIT`) and per-user Redis idempotency keys, proven by a concurrent integration test (50 simultaneous buyers, exactly 1 wins); removed an event-row lock hotspot that serialized all bookings per event.
> • Delivered real-time seat maps via WebSocket broadcasts with Redis pub/sub fan-out across instances, load-tested to 60K concurrent connections on a single instance (every update delivered to all 60K, p99 < 440 ms, ~20 KB per connection); smoothed ticket-drop spikes with Redis per-event and per-user admission control and caching, and moved seat-map and event reads to a live PostgreSQL read replica, with read-your-writes routing for a user's own seat changes.

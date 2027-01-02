# Scalable Event Booking API

A high-concurrency event ticketing system built with Go, PostgreSQL, and Redis.

- **Concurrency Control**: Database transactions with optimistic/pessimistic locking
- **Waitlist**: a held seat that comes back goes to the first person in line, in the same transaction
- **Caching**: Redis-based caching for event details
- **Booking Lifecycle**: Reserve → Purchase → Release with automatic timeout

## Tech Stack

- **Backend**: Go (Golang)
- **Database**: PostgreSQL
- **Cache/Queue**: Redis

## Features

### Core Features

- User authentication with JWT, plus Sign in with Google
- Role-based access control (Admin/User)
- Event and venue management
- Seat booking with concurrency control
- Booking lifecycle: Reserve (10min) → Purchase → Release
- Payments through Razorpay (test mode; simulated when no keys are set), prices in INR

### Advanced Features

- **Asynchronous Processing**: Kafka command consumers absorb booking spikes (HTTP 202 + job status), with a synchronous fallback when Kafka is unreachable
- **Domain Event Consumers**: Kafka booking event consumers update cache and broadcast seat changes across instances
- **Idempotency**: Prevents duplicate charges with idempotency keys (critical for financial systems)
- **Real-Time Updates**: WebSocket server for live seat availability updates
- **Database Scaling**: Read replica support for horizontal read scaling
- **Event-Aware Admission Control**: Per-event and per-user admission limits smooth hot ticket drops before they hit workers
- Database transactions with row-level locking
- Redis caching for event data
- Rate limiting for high-traffic scenarios
- **Waiting room** for busy events: an admin sets how many people may choose seats at once, and the rest wait in a first come, first served line in Redis with their live position. Try it with a simulated crowd: `JWT_SECRET=... go run ./loadtest/crowd -event <id> -people 200`
- Waitlist for full events: first come, first served, 10 minutes to pay, then the next person
- **Booking assistant**: ask in plain words for events, seats together or your own bookings. The AI can only look things up; seats are held by your click

### Quick Start with Docker

The easiest way to run the application is using Docker:

```bash
# Build and start all services
make up

# Run database migrations (first time only)
make migrate

# View logs
make logs
```

The API will be available at `http://localhost:8080`.

**Available Make commands:**

- `make up` - Start all services
- `make down` - Stop all services
- `make migrate` - Run database migrations
- `make logs` - View logs
- `make clean` - Remove containers and volumes
- `make shell-db` - Open psql shell
- `make help` - Show all commands

### Manual Installation

If you prefer running without Docker:

1. Clone the repository
2. Install dependencies:

```bash
go mod download
```

1. Set up environment variables:

```bash
cp .env.example .env
# Edit .env with your database and Redis credentials
```

1. Start PostgreSQL and Redis locally

2. Run database migrations:

```bash
go run cmd/migrate/main.go
```

1. Start the server:

```bash
go run cmd/server/main.go
```

## Concurrency Control

The system uses PostgreSQL's `SELECT FOR UPDATE` with `NOWAIT` to prevent double-booking. When a user reserves a seat, the row is locked until the transaction completes, ensuring atomicity.

**Asynchronous Booking Processing**: Uses Kafka command topics as a message queue to handle traffic spikes. API returns HTTP 202 (Accepted) immediately while background workers process requests.

**Booking Event Consumers**: Consumes `booking-events` with consumer group `booking-event-consumers`, routes invalid events to `KAFKA_BOOKING_EVENTS_DLQ_TOPIC`, invalidates event cache, and broadcasts seat updates.

**Idempotency for Payments**: Middleware prevents duplicate charges when network requests fail. Uses idempotency keys stored in Redis with 24-hour TTL.

**Real-Time Seat Availability**: Clients load the seat map once (cached in Redis for a second), then a WebSocket pushes each seat that changes and only that seat is updated. The map is loaded again after a reconnect and every 30 seconds, in case a message was missed.

**Database Read Replicas**: Set `DB_READ_URL` to send read queries (event pages, seat maps) to a replica; writes and My Tickets always use the primary. Right after a user's own seat change, their seat reads go to the primary (read-your-writes). Without `DB_READ_URL`, or while the replica can't be reached, everything uses the primary.

**Event-Aware Admission Control**: Reservation requests are admitted by event ID using Redis-backed fixed windows. Configure with `BOOKING_ADMISSION_WINDOW_SEC`, `BOOKING_ADMISSION_EVENT_LIMIT`, and `BOOKING_ADMISSION_CLIENT_LIMIT`.

## Managed Kafka on Aiven's free tier

Aiven's free Kafka allows 5 topics with 2 partitions each, and powers the service off after about 24 hours without traffic. To fit, point the three dead-letter topics at one topic (4 topics in total) and use 2 partitions:

```bash
KAFKA_BROKERS=<service-uri host:port from the SASL row of Connection information>
KAFKA_SASL_MECHANISM=scram-sha-512
KAFKA_USERNAME=avnadmin
KAFKA_PASSWORD=<password>
KAFKA_CA_CERT=<contents of ca.pem>
KAFKA_TOPIC_PARTITIONS=2
KAFKA_BOOKING_DLQ_TOPIC=dead-letters
KAFKA_PURCHASE_DLQ_TOPIC=dead-letters
KAFKA_BOOKING_EVENTS_DLQ_TOPIC=dead-letters
QUEUE_MONITOR_INTERVAL_SEC=300   # the monitor reads Redis on every tick; keeps a free Redis plan's command budget
```

Select SASL under Connection information and use the port it shows (on the free plan it is the same port as the client-certificate connection). The app creates missing topics on startup. If the log shows `Warning: ensure Kafka topics`, create `booking-events`, `booking-commands`, `purchase-commands` and `dead-letters` (2 partitions each) in the Aiven console. If Kafka can't be reached, reserve and purchase fall back to synchronous processing after 3 seconds (201 instead of 202), so a powered-off broker doesn't take bookings down.

## Payments with Razorpay

Without keys, purchases are simulated. To take payments (test mode is free and moves no real money):

1. In the Razorpay dashboard (Test mode), create API keys and set them on the server:
   ```bash
   RAZORPAY_KEY_ID=rzp_test_...
   RAZORPAY_KEY_SECRET=<key secret>
   ```
2. Under Webhooks, add `https://<api host>/api/v1/webhooks/razorpay` with the event `order.paid` and a secret you choose, and set that secret as `RAZORPAY_WEBHOOK_SECRET`.
3. The frontend's CSP (`frontend/vercel.json`) already allows Razorpay Checkout.

Flow: **Pay** calls `POST /api/v1/bookings/:id/payment`, which creates a Razorpay order and extends the hold by 5 minutes; the browser opens Razorpay Checkout; then `POST /api/v1/bookings/purchase` records the purchase only after the server confirms with Razorpay that the order is paid (402 otherwise). The signed `order.paid` webhook records it even if the browser closes. A payment that arrives after the hold expired keeps the seat if it's still free; otherwise it's refunded automatically. To test a payment: **Netbanking → any bank → Success**.

## Sign in with Google

1. In Google Cloud Console, create an OAuth client of type **Web application** and add your site (and `http://localhost:5173` for development) under **Authorized JavaScript origins**. No redirect URI is needed.
2. Set the client ID on both sides:
   ```bash
   GOOGLE_CLIENT_ID=<id>.apps.googleusercontent.com        # backend
   VITE_GOOGLE_CLIENT_ID=<same id>                          # frontend (build time)
   ```
3. While the OAuth app is in Testing, add test users under **Audience**, or publish it.

The backend verifies Google's ID token (signature, audience, issuer, expiry) at `POST /api/v1/auth/google` and returns the usual JWT. It links an existing account only when Google is authoritative for the email (a verified `@gmail.com` address or a Workspace account with the `hd` claim), and creates password-less accounts for new emails. Without a client ID, the endpoint returns 404 and the button is hidden.

## Booking assistant

1. Create a key in [Google AI Studio](https://aistudio.google.com/api-keys) and set it on the server as `GEMINI_API_KEY`. The free tier needs no billing. Without a key the chat says it can't answer, and the rest of the site is unaffected.
2. Google may use free-tier chats to improve its products. The chat panel says so.

Flow: `POST /api/v1/assistant/chat` sends the question to Gemini, which can ask for three read-only lookups: events, free seats side by side, and the signed-in user's own bookings. The server runs them and builds the seat cards itself, so a card never shows a seat the AI made up. **Hold seats** on a card is the normal `/bookings/reserve` call. Limits: 5 messages a minute and 50 a day per IP.

To score it on 25 questions with the real AI (about 5 minutes; needs an empty, migrated database):

```bash
ASSISTANT_EVAL=1 GEMINI_API_KEY=... TEST_DATABASE_URL=postgres://... go test ./internal/services -run AssistantEval -v
```

## Railway Deployment with Kafka

The Docker image is Railway-ready and listens on the `PORT` variable. It also supports Railway-style service URLs:

- `DATABASE_URL` or `POSTGRES_URL` for PostgreSQL
- `REDIS_URL` for Redis
- `KAFKA_URL` for private Railway Kafka access, with `KAFKA_BROKERS` still supported for local Docker

Recommended Railway variables:

```bash
RUN_MIGRATIONS_ON_START=true
DATABASE_URL=${{Postgres.DATABASE_URL}}
REDIS_URL=${{Redis.REDIS_URL}}
KAFKA_URL=${{Kafka.KAFKA_URL}}
KAFKA_TOPIC_PARTITIONS=6
KAFKA_TOPIC_REPLICATION_FACTOR=1
KAFKA_REQUIRED_ACKS=leader
```

The service creates missing Kafka topics on startup for command, event, and DLQ topics. For Railway's single-broker Kafka templates, keep `KAFKA_TOPIC_REPLICATION_FACTOR=1`.

If Railway logs show `relation "bookings" does not exist`, migrations did not run against the configured database. Set `RUN_MIGRATIONS_ON_START=true` and redeploy. The app also auto-runs migrations when Railway system variables are present unless `RUN_MIGRATIONS_ON_START=false` is set.

If logs show `Kafka command queue not configured`, the app did not receive a Kafka broker variable. Add `KAFKA_URL=${{Kafka.KAFKA_URL}}` to the API service variables; use `KAFKA_PUBLIC_URL` only for external clients, not app-to-Kafka traffic inside Railway.

If Railway reports a healthcheck failure, inspect the deployment logs before the first `Server starting on :$PORT` line. A fatal migration or database connection error exits the process before `/health` can respond. The healthcheck path should remain `/health`.

If Kafka consumers repeatedly log `EOF`, the broker is closing the connection. Common Railway causes are using a public TCP proxy URL from inside Railway, a Kafka service still restarting, or incorrect advertised listeners. Use the template's private `KAFKA_URL` value for the API service and confirm the Kafka service advertises `PLAINTEXT://${{KAFKA_URL}}`.

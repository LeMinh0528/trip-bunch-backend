# TripBunch backend

Go modular monolith. Design: `docs/architecture/BACKEND.md`; API contract: `api/openapi.yaml`.

## State

- Real: money (`internal/platform/money`, `internal/expense/split.go`, `internal/settlement/settle.go`) with the shared vectors in `testdata/vectors/`; config, middleware chain, error envelope; `/healthz`, `/readyz`, `/.well-known/*`, `/i/{token}`.
- Real `/v1`: auth (upgrade → `409 IDENTITY_IN_USE` when the Google identity is taken; no guest-data transfer), `/me` read, trips (incl. end / reopen), members (incl. merge placeholder), join, fx, itinerary, expenses + stats, balances / settlement plan / mark-paid, history, chat (text: `PUT /chat`, `GET/POST /messages`), `/changes` and realtime `/v1/ws`.
- Still `501`: `PATCH`/`DELETE /me`, data export, PDF report (`/report.pdf`, `/reports/{id}`).
- River (ADR-003): every process migrates River's tables (`river_job`, … in `public`) at startup; `APP_MODE=all` (default) or `worker` also runs the workers (History). Domain events go on the outbox with `events.Publish` in the writer's transaction (`internal/platform/events`). No periodic jobs yet (change_log 30-day cleanup, guest 90-day cleanup, auto `planning → ongoing`).
- Not built yet: sqlc queries, oapi-codegen.
- DB tests: `TEST_DATABASE_URL="postgres://tripbunch:tripbunch@localhost:5432/tripbunch?sslmode=disable" go test ./...` (rows are cleaned up).

## First run

```sh
cd backend
go mod tidy                  # creates go.sum (needed by the Dockerfile too)
go test ./...                # money vectors read ../testdata/vectors from the repo root
cp .env.example .env.local
docker compose --profile local up --build   # server + postgres (schema.sql loaded on first start) + minio
curl localhost:8080/healthz
```

Run the server on the host instead: `docker compose up -d postgres`, then `set -a; . ./.env.local; set +a; go run ./cmd/server`.

- Schema change: edit `schema.sql`, then `docker compose down -v && docker compose up -d postgres` (the init script runs only on an empty volume).
- MinIO console: http://localhost:9001 (minioadmin/minioadmin); create the `S3_BUCKET` bucket there.
- Alpha (ADR-017), next to local: `cp .env.alpha.example .env.alpha`, then `docker compose -p tripbunch-alpha --env-file .env.alpha --profile tunnel up -d --build`. Step by step: `docs/operations/SETUP_LOCAL_ALPHA.md`.
- Prod: `docker compose --profile tunnel up -d --build` with `.env` (chmod 600) on the box, `S3_ENDPOINT` empty (BACKEND §15.2). Step by step: `docs/operations/SETUP_PROD.md`.

# TripBunch backend

Go modular monolith. Design: `docs/architecture/BACKEND.md`; API contract: `api/openapi.yaml`.

## State

- Real: money (`internal/platform/money`, `internal/expense/split.go`, `internal/settlement/settle.go`) with the shared vectors in `testdata/vectors/`; config, middleware chain, error envelope; `/healthz`, `/readyz`, `/.well-known/*`, `/i/{token}`.
- Placeholder: every `/v1` route is wired to its domain service and returns `501 NOT_IMPLEMENTED`. Auth only checks that a bearer token is present; it does not verify it yet.
- Not built yet: River worker, sqlc queries, oapi-codegen, rate limit, realtime `/v1/ws`.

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
- Prod: `docker compose --profile tunnel up -d` with `.env` (chmod 600) on the box, `S3_ENDPOINT` empty (BACKEND §15.2).

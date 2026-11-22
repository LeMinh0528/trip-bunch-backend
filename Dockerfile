# Multi-stage build, linux/amd64 only (Lightsail has no ARM, ADR-016). Build context: backend/.
# Needs go.sum: run `go mod tidy` once before the first build.
FROM --platform=linux/amd64 golang:1.23-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o /out/server ./cmd/server

FROM --platform=linux/amd64 debian:bookworm-slim
# ca-certificates: TLS to Google JWKS and S3. Add postgresql-client (pg_dump 17) with the backup job (BACKEND §15.3).
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates \
 && rm -rf /var/lib/apt/lists/*
COPY --from=build /out/server /usr/local/bin/server
USER nobody
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/server"]

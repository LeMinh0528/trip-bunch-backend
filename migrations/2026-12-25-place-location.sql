-- Bản đồ chuyến đi: toạ độ của place (schema.sql đã có; file này cho DB đang chạy: alpha, prod).
-- Chạy một lần: psql "$DATABASE_URL" -f migrations/2026-12-25-place-location.sql
ALTER TABLE itinerary.places
    ADD COLUMN IF NOT EXISTS lat double precision CHECK (lat BETWEEN -90 AND 90),
    ADD COLUMN IF NOT EXISTS lng double precision CHECK (lng BETWEEN -180 AND 180),
    ADD CONSTRAINT places_lat_lng_both CHECK ((lat IS NULL) = (lng IS NULL));

-- Bản đồ chuyến đi: ghim đặt tay (`location.manual`) để đổi địa chỉ không ghi đè (schema.sql đã có; file này cho DB đang chạy).
-- Chạy một lần: psql "$DATABASE_URL" -f migrations/2026-12-26-place-location-manual.sql
-- Place đã có vị trí từ trước: không biết là tìm hay đặt tay → coi là đặt tay (an toàn, không ghi đè ghim).
ALTER TABLE itinerary.places ADD COLUMN IF NOT EXISTS location_manual boolean NOT NULL DEFAULT false;
UPDATE itinerary.places SET location_manual = true WHERE lat IS NOT NULL AND NOT location_manual;

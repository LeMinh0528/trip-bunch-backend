-- Thẻ Chuẩn bị (SCR-036): schema.sql đã có; file này cho DB đang chạy (alpha, prod).
-- Chạy một lần: psql "$DATABASE_URL" -f migrations/2026-12-25-trip-prep.sql
CREATE SCHEMA IF NOT EXISTS prep;

-- Việc cần làm + đồ mang chung, mỗi mục tối đa 1 người nhận. Sửa offline được:
-- tạo idempotent theo id client; sửa / tick / người nhận ghi sau thắng. Người nhận đã rời trip đọc ra null.
CREATE TABLE IF NOT EXISTS prep.prep_items (
    id                   uuid        PRIMARY KEY,                 -- client sinh (UUIDv7)
    trip_id              uuid        NOT NULL REFERENCES trip.trips (id) ON DELETE CASCADE,
    kind                 text        NOT NULL CHECK (kind IN ('task', 'item')),
    title                varchar(80) NOT NULL CHECK (length(btrim(title)) > 0),
    note                 varchar(300),
    assignee_member_id   uuid        REFERENCES trip.trip_members (id),
    due_date             date        CHECK (due_date IS NULL OR kind = 'task'),
    done_at              timestamptz,
    done_by_member_id    uuid        REFERENCES trip.trip_members (id),
    created_by_member_id uuid        NOT NULL REFERENCES trip.trip_members (id),
    created_at           timestamptz NOT NULL DEFAULT now(),
    updated_at           timestamptz NOT NULL DEFAULT now(),
    deleted_at           timestamptz,
    version              int         NOT NULL DEFAULT 1
);
CREATE INDEX IF NOT EXISTS prep_items_trip_idx ON prep.prep_items (trip_id) WHERE deleted_at IS NULL;

-- Lịch sử: thêm nhóm 'prep' (tên constraint mặc định của Postgres cho CHECK cột category).
ALTER TABLE history.history_entries DROP CONSTRAINT IF EXISTS history_entries_category_check;
ALTER TABLE history.history_entries ADD CONSTRAINT history_entries_category_check
    CHECK (category IN ('expense', 'settlement', 'trip', 'member', 'itinerary', 'wishlist', 'prep'));

-- TripBunch 1.0.0 — schema PostgreSQL 17. Nguồn: docs/architecture/SERVER_DATA_MODEL.md §1, §2, §3, §5, §6, §9, §12; BACKEND.md §4.2.
-- Chưa phát hành: đổi schema thì sửa thẳng file này, không viết migration. sqlc đọc file này.
-- Chạy lại cả file trên DB dev/test sẽ xoá và tạo lại toàn bộ (DROP … CASCADE ở đầu).
-- Phạm vi 1.0.0 (PDS §5): User (gồm yêu cầu xuất dữ liệu), Trip (trip + thành viên + tham gia + tỉ giá + lịch sử trạng thái),
-- Itinerary (ngày, place gồm Wishlist, "Muốn đi"; không check-in), Expense, Settlement, History, Platform (change_log).
-- PDF tổng kết không có bảng: trạng thái nằm ở River job trip_report (BACKEND.md §9). Không có bảng của phần "Sau 1.0.0":
-- cài đặt thông báo, push token, nhắc trước chuyến đi, check-in. Chat chỉ bản text (CHAT.md, SERVER_DATA_MODEL.md §11).
-- Quy ước (Data Contracts §1): id = UUID v7 (client sinh được); tiền = bigint minor unit + char(3);
-- tỉ giá numeric(18,8); thời gian timestamptz UTC; bảng sửa được offline có version + deleted_at.
-- Enum viết bằng text + CHECK để thêm giá trị không cần ALTER TYPE.
-- FK chéo schema chỉ cho trip_id và member_id (Data Contracts §1.1); user_id không có FK chéo.

DROP SCHEMA IF EXISTS platform CASCADE;
DROP SCHEMA IF EXISTS prep CASCADE;
DROP SCHEMA IF EXISTS chat CASCADE;
DROP SCHEMA IF EXISTS history CASCADE;
DROP SCHEMA IF EXISTS settlement CASCADE;
DROP SCHEMA IF EXISTS expense CASCADE;
DROP SCHEMA IF EXISTS itinerary CASCADE;
DROP SCHEMA IF EXISTS trip CASCADE;
DROP SCHEMA IF EXISTS "user" CASCADE;

CREATE EXTENSION IF NOT EXISTS citext;

CREATE SCHEMA "user";
CREATE SCHEMA trip;
CREATE SCHEMA itinerary;
CREATE SCHEMA expense;
CREATE SCHEMA settlement;
CREATE SCHEMA history;
CREATE SCHEMA chat;
CREATE SCHEMA prep;
CREATE SCHEMA platform;

-- ───────────────────────── User ─────────────────────────

CREATE TABLE "user".users (
    id               uuid PRIMARY KEY,
    email            citext,                                   -- từ Google; null với guest và sau khi xoá
    is_guest         boolean     NOT NULL DEFAULT false,
    display_name     varchar(50) NOT NULL CHECK (length(btrim(display_name)) > 0),
    locale           varchar(5)  NOT NULL DEFAULT 'vi' CHECK (locale IN ('vi', 'en')),
    default_currency char(3)     NOT NULL DEFAULT 'VND' CHECK (default_currency ~ '^[A-Z]{3}$'),
    last_active_at   timestamptz NOT NULL DEFAULT now(),       -- dọn guest (FR-USER-15)
    created_at       timestamptz NOT NULL DEFAULT now(),
    updated_at       timestamptz NOT NULL DEFAULT now(),
    deleted_at       timestamptz,
    version          int         NOT NULL DEFAULT 1
);
CREATE INDEX users_guest_cleanup_idx ON "user".users (last_active_at) WHERE is_guest AND deleted_at IS NULL;

CREATE TABLE "user".auth_identities (
    provider         text        NOT NULL CHECK (provider IN ('google', 'device')),  -- device = guest
    provider_subject text        NOT NULL,
    user_id          uuid        NOT NULL REFERENCES "user".users (id),
    created_at       timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (provider, provider_subject)
);
CREATE INDEX auth_identities_user_idx ON "user".auth_identities (user_id);

CREATE TABLE "user".sessions (
    id                 uuid PRIMARY KEY,
    user_id            uuid        NOT NULL REFERENCES "user".users (id),
    device_id          text        NOT NULL,
    refresh_token_hash bytea       NOT NULL UNIQUE,
    family_id          uuid        NOT NULL,                   -- rotate; dùng lại token cũ → thu hồi cả family (FR-USER-02)
    expires_at         timestamptz NOT NULL,
    revoked_at         timestamptz,
    last_used_at       timestamptz NOT NULL DEFAULT now(),
    created_at         timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX sessions_user_active_idx ON "user".sessions (user_id) WHERE revoked_at IS NULL;
CREATE INDEX sessions_family_idx ON "user".sessions (family_id);

-- Bản xuất dữ liệu cá nhân gần nhất (FR-USER-10), mỗi user 1 dòng; GET /me/export đọc dòng này.
-- Yêu cầu mới khi đang processing → giữ nguyên, không tạo job thứ 2. File giữ 7 ngày; quá hạn → status expired.
CREATE TABLE "user".data_exports (
    user_id      uuid        PRIMARY KEY REFERENCES "user".users (id),
    status       text        NOT NULL CHECK (status IN ('processing', 'ready', 'expired')),
    object_key   text,                                         -- key trên S3 khi ready
    requested_at timestamptz NOT NULL DEFAULT now(),
    ready_at     timestamptz,
    expires_at   timestamptz,                                  -- = ready_at + 7 ngày
    CHECK (status <> 'ready' OR (object_key IS NOT NULL AND ready_at IS NOT NULL AND expires_at IS NOT NULL))
);

-- ───────────────────────── Trip ─────────────────────────

CREATE TABLE trip.trips (
    id                   uuid PRIMARY KEY,
    title                varchar(100)  NOT NULL CHECK (length(btrim(title)) > 0),
    description          varchar(2000) NOT NULL CHECK (length(btrim(description)) > 0),   -- "Lời nhắn", bắt buộc
    icon                 varchar(32)   NOT NULL DEFAULT 'plane' CHECK (icon IN (
                             'plane', 'car', 'motorbike', 'bus', 'train', 'ship', 'bicycle', 'cable_car',
                             'beach', 'island', 'mountain', 'snow', 'forest', 'lake', 'desert', 'countryside',
                             'city', 'temple', 'castle', 'amusement_park', 'camping', 'hiking', 'backpack', 'food',
                             'coffee', 'shopping', 'diving', 'fishing', 'ski', 'golf', 'spa', 'camera',
                             'party', 'birthday', 'honeymoon', 'family', 'business', 'graduation', 'lunar_new_year', 'christmas')),  -- 40 icon (FR-TRIP-01, 2026-11-21)
    color                text          NOT NULL CHECK (color IN (
                             'red', 'orange', 'amber', 'yellow', 'lime', 'green', 'emerald', 'teal', 'cyan', 'sky',
                             'blue', 'indigo', 'violet', 'purple', 'fuchsia', 'pink', 'rose', 'brown', 'slate', 'graphite')),  -- 20 màu
    start_date           date,                                 -- null = chưa có ngày (FR-TRIP-02)
    end_date             date,
    destination_name     varchar(100),
    timezone             text          NOT NULL,               -- IANA; service kiểm tra hợp lệ
    base_currency        char(3)       NOT NULL CHECK (base_currency ~ '^[A-Z]{3}$'),
    status               text          NOT NULL DEFAULT 'planning'
                             CHECK (status IN ('planning', 'ongoing', 'settling', 'settled')),
    created_at           timestamptz   NOT NULL DEFAULT now(),
    updated_at           timestamptz   NOT NULL DEFAULT now(),
    archived_at          timestamptz,
    deleted_at           timestamptz,
    version              int           NOT NULL DEFAULT 1,
    change_seq           bigint        NOT NULL DEFAULT 0,     -- seq cuối đã cấp cho platform.change_log (FR-SYNC-21)
    chat_enabled         boolean       NOT NULL DEFAULT false, -- Owner bật / tắt chat nhóm (FR-CHAT-13, CHAT.md R1)
    -- end ≥ start, có end thì phải có start. Không giới hạn số ngày (bỏ mọi giới hạn 2026-11-19, sẽ xem lại).
    CHECK (end_date IS NULL OR (start_date IS NOT NULL AND end_date >= start_date))
);

CREATE TABLE trip.trip_members (
    id                      uuid PRIMARY KEY,                  -- = member_id; mọi domain tham chiếu cột này
    trip_id                 uuid        NOT NULL REFERENCES trip.trips (id),
    user_id                 uuid,                              -- null ⇒ placeholder
    display_name            varchar(50) CHECK (display_name IS NULL OR length(btrim(display_name)) > 0),
                                                               -- placeholder: tên bắt buộc; member thật: biệt danh (FR-MEM-09)
    role                    text        NOT NULL CHECK (role IN ('owner', 'participant')),
    favorited_at            timestamptz,                       -- FR-TRIP-18
    joined_at               timestamptz NOT NULL DEFAULT now(),
    left_at                 timestamptz,
    claimed_at              timestamptz,
    merged_into_member_id   uuid REFERENCES trip.trip_members (id),
    created_at              timestamptz NOT NULL DEFAULT now(),
    updated_at              timestamptz NOT NULL DEFAULT now(),
    version                 int         NOT NULL DEFAULT 1,
    CHECK (user_id IS NOT NULL OR display_name IS NOT NULL),   -- placeholder phải có tên
    CHECK (user_id IS NOT NULL OR role = 'participant')        -- placeholder không thể là owner
);
CREATE UNIQUE INDEX trip_members_user_active_uq ON trip.trip_members (trip_id, user_id) WHERE left_at IS NULL;
CREATE UNIQUE INDEX trip_members_one_owner_uq ON trip.trip_members (trip_id) WHERE role = 'owner' AND left_at IS NULL;
-- Tên placeholder duy nhất giữa các placeholder, không phân biệt hoa thường (FR-MEM-04).
-- Trùng với tên Owner / member thật thì service kiểm (tên tài khoản nằm ở schema user, index không với tới).
CREATE UNIQUE INDEX trip_members_placeholder_name_uq ON trip.trip_members (trip_id, lower(display_name))
    WHERE user_id IS NULL AND left_at IS NULL AND merged_into_member_id IS NULL;
CREATE INDEX trip_members_user_idx ON trip.trip_members (user_id) WHERE left_at IS NULL;

CREATE TABLE trip.trip_join_links (
    trip_id              uuid PRIMARY KEY REFERENCES trip.trips (id) ON DELETE CASCADE,
    token                text        NOT NULL UNIQUE CHECK (token ~ '^[A-Za-z0-9_-]{22}$'),
                                                               -- 128 bit base64url, 22 ký tự; lưu nguyên để GET join-link trả URL bất cứ lúc nào.
                                                               -- 1 link cố định / trip, không hết hạn, không đặt lại (FR-MEM-01)
    created_by_member_id uuid        NOT NULL REFERENCES trip.trip_members (id),
    created_at           timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE trip.join_requests (
    id                   uuid PRIMARY KEY,
    trip_id              uuid        NOT NULL REFERENCES trip.trips (id),
    user_id              uuid        NOT NULL,
    claim_member_id      uuid REFERENCES trip.trip_members (id),  -- chọn placeholder…
    display_name         varchar(50),                              -- …hoặc tên mới
    status               text        NOT NULL DEFAULT 'pending'
                             CHECK (status IN ('pending', 'approved', 'rejected', 'cancelled')),
    reject_reason        text CHECK (reject_reason IN ('owner', 'placeholder_taken')),
    approved_role        text CHECK (approved_role IN ('participant')),
    decided_by_member_id uuid REFERENCES trip.trip_members (id),
    created_at           timestamptz NOT NULL DEFAULT now(),
    decided_at           timestamptz,
    CHECK ((claim_member_id IS NULL) <> (display_name IS NULL))   -- đúng một trong hai
);
CREATE UNIQUE INDEX join_requests_pending_uq ON trip.join_requests (trip_id, user_id) WHERE status = 'pending';
CREATE INDEX join_requests_trip_status_idx ON trip.join_requests (trip_id, status);

CREATE TABLE trip.trip_fx_rates (
    trip_id              uuid          NOT NULL REFERENCES trip.trips (id),
    currency             char(3)       NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
    rate_to_base         numeric(18,8) NOT NULL CHECK (rate_to_base > 0),   -- 1 currency = rate base
    updated_by_member_id uuid          NOT NULL REFERENCES trip.trip_members (id),
    updated_at           timestamptz   NOT NULL DEFAULT now(),
    PRIMARY KEY (trip_id, currency)
);

-- Tỉ giá tham khảo dùng chung mọi trip (FR-TRIP-19); job ghi đè 1 lần/ngày, lỗi tải → giữ bản cũ.
CREATE TABLE trip.fx_reference_rates (
    currency   char(3)        PRIMARY KEY CHECK (currency ~ '^[A-Z]{3}$'),
    per_usd    numeric(24,10) NOT NULL CHECK (per_usd > 0),       -- số đơn vị currency cho 1 USD
    as_of      date           NOT NULL,
    source     text           NOT NULL,
    fetched_at timestamptz    NOT NULL DEFAULT now()
);

-- Mỗi lần chuyển trạng thái trip (AC-TRIP-01). actor null = hệ thống (job tự chuyển planning → ongoing).
CREATE TABLE trip.trip_status_history (
    id              bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    trip_id         uuid        NOT NULL REFERENCES trip.trips (id) ON DELETE CASCADE,
    from_status     text        NOT NULL CHECK (from_status IN ('planning', 'ongoing', 'settling', 'settled')),
    to_status       text        NOT NULL CHECK (to_status IN ('planning', 'ongoing', 'settling', 'settled')),
    actor_member_id uuid        REFERENCES trip.trip_members (id),
    at              timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX trip_status_history_trip_idx ON trip.trip_status_history (trip_id, at);

-- ───────────────────────── Itinerary ─────────────────────────

-- Ngày của trip (FR-MAP-01): sinh khi trip.trip.created / dates_changed (đồng bộ). Đổi ngày theo thứ tự (2026-11-26): Ngày i giữ id / note / place,
-- date := start_date + (i − 1); dài hơn → thêm ngày trống ở cuối, ngắn hơn → bỏ ngày cuối; bỏ start_date → xoá hết. UNIQUE deferrable để dời ngày trong 1 transaction.
CREATE TABLE itinerary.trip_days (
    id         uuid PRIMARY KEY,
    trip_id    uuid          NOT NULL REFERENCES trip.trips (id),
    date       date          NOT NULL,
    note       varchar(2000),
    created_at timestamptz   NOT NULL DEFAULT now(),
    updated_at timestamptz   NOT NULL DEFAULT now(),
    version    int           NOT NULL DEFAULT 1,
    UNIQUE (trip_id, date) DEFERRABLE INITIALLY DEFERRED
);

-- Place trong một ngày hoặc Wishlist (day_id null), gồm mục ngân sách (kind = budget_item, FR-MAP-22).
-- Cột unplanned (check-in ngoài kế hoạch) thuộc phần Sau 1.0.0, chưa có.
CREATE TABLE itinerary.places (
    id                   uuid PRIMARY KEY,
    trip_id              uuid          NOT NULL REFERENCES trip.trips (id),
    day_id               uuid          REFERENCES itinerary.trip_days (id) ON DELETE SET NULL, -- null ⇒ Wishlist
    position             varchar(64)   COLLATE "C" NOT NULL,                       -- fractional index (FR-MAP-05)
    name                 varchar(200)  NOT NULL CHECK (length(btrim(name)) > 0),
    kind                 text          NOT NULL DEFAULT 'place' CHECK (kind IN ('place', 'budget_item')),
    planned_start_time   time,                                                     -- theo timezone trip
    planned_duration_min int           CHECK (planned_duration_min BETWEEN 15 AND 1440 AND planned_duration_min % 15 = 0),
    note                 varchar(2000),
    url                  varchar(2000) CHECK (url ~ '^https?://'),
    category             text          NOT NULL DEFAULT 'food' CHECK (category IN (
                             'food', 'drinks', 'coffee', 'groceries', 'stay', 'flight', 'coach', 'transport', 'rental',
                             'fuel', 'sight', 'entertainment', 'activity', 'tour', 'shopping', 'gift', 'spa', 'health',
                             'laundry', 'telecom', 'visa', 'insurance', 'tips', 'fees', 'other')),  -- 25 danh mục (FR-EXP-02), bắt buộc (FR-MAP-04)
    address              varchar(200),
    lat                  double precision CHECK (lat BETWEEN -90 AND 90),       -- vị trí trên bản đồ (FR-MAP-30, đề xuất 2026-12-23):
    lng                  double precision CHECK (lng BETWEEN -180 AND 180),     -- geocode địa chỉ trên máy hoặc ghim tay; API field `location`
    location_manual      boolean       NOT NULL DEFAULT false,                     -- ghim đặt tay: đổi địa chỉ không tự tìm lại (`location.manual`)
    from_wishlist        boolean       NOT NULL DEFAULT false,                     -- tạo trong Wishlist (FR-MAP-10)
    created_by_member_id uuid          NOT NULL REFERENCES trip.trip_members (id),
    created_at           timestamptz   NOT NULL DEFAULT now(),
    updated_at           timestamptz   NOT NULL DEFAULT now(),
    deleted_at           timestamptz,
    version              int           NOT NULL DEFAULT 1,
    -- version tại lần đổi cuối của từng field API ({"name": 3, "day_id": 5}; thiếu = chưa đổi từ lúc tạo): merge theo field
    -- của PATCH (BR-MAP-02) — field gửi lên có field_versions > version gốc của client → 409, còn lại merge.
    field_versions       jsonb         NOT NULL DEFAULT '{}',
    -- mục ngân sách danh mục `other` (FR-MAP-22); day_id null chỉ khi trip chưa có ngày (service kiểm). Place Wishlist giữ được giờ bắt đầu (2026-11-26)
    CHECK (kind = 'place' OR category = 'other'),
    CHECK ((lat IS NULL) = (lng IS NULL))
);
CREATE INDEX places_trip_day_pos_idx ON itinerary.places (trip_id, day_id, position) WHERE deleted_at IS NULL;

-- Khoản chi phí dự kiến của place (FR-MAP-20, 2026-11-21; thay est_amount / est_currency / est_type).
-- Thuộc aggregate place: cả danh sách là một field — sửa = xoá hết rồi ghi lại trong cùng transaction tăng places.version.
-- position 0..19 + PK ⇒ tối đa 20 khoản. Mục budget_item: đúng 1 khoản, label null (app/API kiểm, không CHECK chéo bảng).
CREATE TABLE itinerary.place_estimated_costs (
    place_id uuid         NOT NULL REFERENCES itinerary.places (id) ON DELETE CASCADE,
    position smallint     NOT NULL CHECK (position BETWEEN 0 AND 19),
    label    varchar(100) CHECK (length(btrim(label)) > 0),             -- null chỉ với budget_item
    amount   bigint       NOT NULL CHECK (amount > 0),                  -- minor unit của currency
    currency char(3)      NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
    type     text         NOT NULL CHECK (type IN ('total', 'per_person')),
    PRIMARY KEY (place_id, position)
);

-- Lượt "Muốn đi" (FR-MAP-11): PUT / DELETE idempotent, không id, không version.
CREATE TABLE itinerary.place_votes (
    place_id   uuid        NOT NULL REFERENCES itinerary.places (id),
    member_id  uuid        NOT NULL REFERENCES trip.trip_members (id),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (place_id, member_id)
);

-- ───────────────────────── Expense ─────────────────────────

CREATE TABLE expense.expenses (
    id                   uuid PRIMARY KEY,
    trip_id              uuid          NOT NULL REFERENCES trip.trips (id),
    kind                 text          NOT NULL CHECK (kind IN ('expense', 'transfer')),
    title                varchar(100)  NOT NULL CHECK (length(btrim(title)) > 0),
    amount               bigint        NOT NULL CHECK (amount > 0),         -- minor unit của currency
    currency             char(3)       NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
    fx_rate              numeric(18,8) NOT NULL CHECK (fx_rate > 0),        -- = 1 khi cùng base_currency
    fx_source            text CHECK (fx_source IN ('trip', 'reference', 'manual')),  -- null khi cùng tiền
    amount_base          bigint        NOT NULL CHECK (amount_base >= 0),   -- đóng băng lúc tạo/sửa
    category             text          NOT NULL CHECK (category IN (
                             'food', 'drinks', 'coffee', 'groceries', 'stay', 'flight', 'coach', 'transport', 'rental',
                             'fuel', 'sight', 'entertainment', 'activity', 'tour', 'shopping', 'gift', 'spa', 'health',
                             'laundry', 'telecom', 'visa', 'insurance', 'tips', 'fees', 'other')),  -- 25 danh mục (FR-EXP-02)
    spent_at             timestamptz   NOT NULL,
    split_method         text          NOT NULL CHECK (split_method IN ('equal', 'exact', 'percent', 'shares')),
    note                 varchar(2000),
    created_by_member_id uuid          NOT NULL REFERENCES trip.trip_members (id),
    created_at           timestamptz   NOT NULL DEFAULT now(),
    updated_at           timestamptz   NOT NULL DEFAULT now(),
    deleted_at           timestamptz,
    version              int           NOT NULL DEFAULT 1
);
CREATE INDEX expenses_trip_spent_idx ON expense.expenses (trip_id, spent_at DESC) WHERE deleted_at IS NULL;

-- INV-EXP-1/2 (Σ payers = Σ splits = amount, cả ở base) do expense.Service đảm bảo trong cùng transaction
-- và property test kiểm. ponytail: chưa có constraint trigger trong DB; thêm deferred trigger nếu có đường ghi nào bỏ qua Service.
CREATE TABLE expense.expense_payers (
    expense_id  uuid   NOT NULL REFERENCES expense.expenses (id) ON DELETE CASCADE,
    member_id   uuid   NOT NULL REFERENCES trip.trip_members (id),
    amount      bigint NOT NULL CHECK (amount > 0),
    amount_base bigint NOT NULL CHECK (amount_base >= 0),
    PRIMARY KEY (expense_id, member_id)
);

CREATE TABLE expense.expense_splits (
    expense_id  uuid    NOT NULL REFERENCES expense.expenses (id) ON DELETE CASCADE,
    member_id   uuid    NOT NULL REFERENCES trip.trip_members (id),
    input_value numeric CHECK (input_value IS NULL OR input_value >= 0),   -- exact: minor unit · percent: % · shares: phần
    amount      bigint  NOT NULL CHECK (amount >= 0),                      -- cho phép 0 (shares = 0)
    amount_base bigint  NOT NULL CHECK (amount_base >= 0),
    PRIMARY KEY (expense_id, member_id)
);
CREATE INDEX expense_splits_member_idx ON expense.expense_splits (member_id);
CREATE INDEX expense_payers_member_idx ON expense.expense_payers (member_id);

CREATE TABLE expense.expense_revisions (
    expense_id      uuid        NOT NULL REFERENCES expense.expenses (id) ON DELETE CASCADE,
    version         int         NOT NULL,
    actor_member_id uuid        NOT NULL REFERENCES trip.trip_members (id),
    snapshot        jsonb       NOT NULL,                      -- bản đầy đủ kèm payers/splits (FR-EXP-08); ghi cả version 1 lúc tạo
    created_at      timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (expense_id, version)
);

-- Hợp đồng với Settlement: mỗi dòng là một thay đổi số dư của member, ở base currency. Σ delta / trip = 0 (INV-EXP-4).
CREATE VIEW expense.expense_ledger AS
SELECT e.trip_id, p.member_id, p.amount_base AS delta, e.id AS expense_id
FROM expense.expense_payers p
JOIN expense.expenses e ON e.id = p.expense_id
WHERE e.deleted_at IS NULL
UNION ALL
SELECT e.trip_id, s.member_id, -s.amount_base AS delta, e.id AS expense_id
FROM expense.expense_splits s
JOIN expense.expenses e ON e.id = s.expense_id
WHERE e.deleted_at IS NULL;

-- ───────────────────────── Settlement ─────────────────────────

-- Plan tất toán (FR-SET-10…26). Mỗi lần trip vào settling tăng plan_round; pending cũ bị cancelled khi reopen.
CREATE TABLE settlement.settlements (
    id             uuid PRIMARY KEY,
    trip_id        uuid        NOT NULL REFERENCES trip.trips (id),
    plan_round     int         NOT NULL CHECK (plan_round > 0),
    from_member_id uuid        NOT NULL REFERENCES trip.trip_members (id),   -- người trả
    to_member_id   uuid        NOT NULL REFERENCES trip.trip_members (id),   -- người nhận
    amount         bigint      NOT NULL CHECK (amount > 0),                  -- base currency
    status         text        NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'paid', 'cancelled')),
    paid_at        timestamptz,
    cancelled_at   timestamptz,
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now(),
    version        int         NOT NULL DEFAULT 1,
    CHECK (from_member_id <> to_member_id)
);
CREATE INDEX settlements_trip_idx ON settlement.settlements (trip_id, plan_round);

-- Audit chuyển trạng thái settlement (mark-paid, unmark-paid, cancel khi reopen).
CREATE TABLE settlement.settlement_events (
    id              bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    settlement_id   uuid        NOT NULL REFERENCES settlement.settlements (id),
    from_status     text        NOT NULL CHECK (from_status IN ('pending', 'paid', 'cancelled')),
    to_status       text        NOT NULL CHECK (to_status IN ('pending', 'paid', 'cancelled')),
    actor_member_id uuid        REFERENCES trip.trip_members (id),           -- null = hệ thống
    note            text,
    at              timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX settlement_events_settlement_idx ON settlement.settlement_events (settlement_id, at);

-- ───────────────────────── History ─────────────────────────

-- Lịch sử hoạt động (FR-HIS-*): chỉ thêm, không sửa / xoá từ app. event_id từ domain event → chống ghi trùng (AC-HIS-05).
CREATE TABLE history.history_entries (
    event_id        uuid PRIMARY KEY,
    trip_id         uuid        NOT NULL REFERENCES trip.trips (id),
    category        text        NOT NULL CHECK (category IN ('expense', 'settlement', 'trip', 'member', 'itinerary', 'wishlist', 'prep')),
                                                               -- Sau 1.0.0 thêm checkin
    type            varchar(64) NOT NULL,                      -- Domain Requirements §12.2
    actor_member_id uuid        REFERENCES trip.trip_members (id),           -- null = Hệ thống
    entity_id       uuid        NOT NULL,
    data            jsonb       NOT NULL,
    occurred_at     timestamptz NOT NULL                       -- client_at của thao tác offline, ≤ giờ server (FR-HIS-07)
);
CREATE INDEX history_entries_trip_idx ON history.history_entries (trip_id, occurred_at DESC, event_id DESC);
CREATE INDEX history_entries_trip_category_idx ON history.history_entries (trip_id, category, occurred_at DESC);

-- ───────────────────────── Chat ─────────────────────────

-- Bản chat text (CHAT.md §4.1). Lưu trữ trip → xoá cứng mọi tin của trip + change_log 'chat_messages' (BR-CHAT-04).
CREATE TABLE chat.chat_messages (
    id               uuid          PRIMARY KEY,                 -- client sinh (UUIDv7): gửi offline + idempotent
    trip_id          uuid          NOT NULL REFERENCES trip.trips (id) ON DELETE CASCADE,
    sender_member_id uuid          NOT NULL REFERENCES trip.trip_members (id),
    body             varchar(2000) NOT NULL,                    -- lưu bản đã trim, 1–2.000 code point
    version          int           NOT NULL DEFAULT 1,
    created_at       timestamptz   NOT NULL DEFAULT now()       -- server gán, dùng để sắp xếp
);
CREATE INDEX chat_messages_trip_created ON chat.chat_messages (trip_id, created_at DESC, id DESC);

-- ───────────────────────── Prep ─────────────────────────

-- Thẻ Chuẩn bị (SCR-036, 2026-12-25): việc cần làm + đồ mang chung, mỗi mục tối đa 1 người nhận. Sửa offline được:
-- tạo idempotent theo id client; sửa / tick / người nhận ghi sau thắng. Người nhận đã rời trip đọc ra null.
CREATE TABLE prep.prep_items (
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
CREATE INDEX prep_items_trip_idx ON prep.prep_items (trip_id) WHERE deleted_at IS NULL;

-- ───────────────────────── Platform ─────────────────────────

-- Delta pull (FR-SYNC-21, BACKEND.md §4.2). seq = UPDATE trip.trips SET change_seq = change_seq + 1 … RETURNING change_seq, cùng transaction.
-- trip_fx_rates không có id/version: entity = 'trip_fx_rates', entity_id = trip_id (cả bảng tỉ giá của trip), version null.
-- place_votes tương tự: entity = 'place_votes', entity_id = place_id (mọi lượt của place), version null.
-- Yêu thích trip (trip_members.favorited_at, theo người xem): entity = 'trips', entity_id = trip_id, version = trips.version hiện tại.
CREATE TABLE platform.change_log (
    trip_id   uuid        NOT NULL,
    seq       bigint      NOT NULL,
    entity    text        NOT NULL,
    entity_id uuid        NOT NULL,
    op        text        NOT NULL CHECK (op IN ('upsert', 'delete')),
    version   int,                                             -- null với entity không có cột version
    at        timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (trip_id, seq)
);

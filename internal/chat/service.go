// Package chat is the text-only group chat of a trip (Domain Requirements §11, CHAT.md): list and send
// messages. The on / off switch is trip.SetChat (it writes trip.trips); the trip lock, the active-member check
// and chat_enabled come from trip.AssertAccess ("chat.read", "chat.send").
//
// Every message is one chat.chat_messages row + one change_log row (entity chat_messages) in the same
// transaction, so realtime (chat.upserted) and delta pull carry it like any other entity. Archiving the trip
// hard-deletes both (DeleteAll, BR-CHAT-04). Queries are inline pgx until sqlc lands (BACKEND §1).
package chat

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"tripbunch/backend/internal/platform/apperr"
	"tripbunch/backend/internal/platform/auth"
	"tripbunch/backend/internal/platform/changelog"
	"tripbunch/backend/internal/platform/db"
	"tripbunch/backend/internal/trip"
)

// MaxLimit is the page size cap and default of GET /messages (FR-CHAT-04).
const MaxLimit = 50

type Service struct {
	pool  *pgxpool.Pool
	trips *trip.Service // AssertAccess
}

func NewService(pool *pgxpool.Pool, trips *trip.Service) *Service {
	return &Service{pool: pool, trips: trips}
}

// Response types (openapi schemas).
type (
	ChatMessage struct {
		ID             uuid.UUID `json:"id"`
		TripID         uuid.UUID `json:"trip_id"`
		SenderMemberID uuid.UUID `json:"sender_member_id"`
		Body           string    `json:"body"`
		Version        int       `json:"version"`
		CreatedAt      time.Time `json:"created_at"`
	}
	MessagePage struct {
		Items      []ChatMessage `json:"items"`
		NextCursor *string       `json:"next_cursor"`
		HasMore    bool          `json:"has_more"`
	}
)

// Inputs: openapi request body / query of the same operation.
type (
	ListInput struct { // ?cursor&limit
		TripID uuid.UUID
		Cursor string
		Limit  int
	}
	SendInput struct { // MessageCreate
		TripID uuid.UUID `json:"-"`
		ID     uuid.UUID `json:"id"`
		Body   string    `json:"body"`
	}
)

var errOff = apperr.New(apperr.TripLocked, "group chat is turned off for this trip")

const cols = `id, trip_id, sender_member_id, body, version, created_at`

func scan(r pgx.CollectableRow) (ChatMessage, error) {
	var m ChatMessage
	return m, r.Scan(&m.ID, &m.TripID, &m.SenderMemberID, &m.Body, &m.Version, &m.CreatedAt)
}

// access is AssertAccess + the chat switch (R3, R4, R6): off → 409 TRIP_LOCKED like archived.
func (s *Service) access(ctx context.Context, tx pgx.Tx, actor auth.Actor, tripID uuid.UUID, action string) (trip.Access, error) {
	a, err := s.trips.AssertAccess(ctx, tx, actor, tripID, action)
	if err == nil && !a.ChatEnabled {
		err = errOff
	}
	return a, err
}

// List: newest first, keyset on (created_at, id) of the last message of the previous page (CHAT.md §6.2).
func (s *Service) List(ctx context.Context, actor auth.Actor, in ListInput) (MessagePage, error) {
	if in.Limit == 0 {
		in.Limit = MaxLimit
	}
	f := map[string]string{}
	if in.Limit < 1 || in.Limit > MaxLimit {
		f["limit"] = "must be 1-50"
	}
	var at *time.Time
	var after uuid.UUID
	if in.Cursor != "" {
		var err error
		if at, after, err = decodeCursor(in.Cursor); err != nil {
			f["cursor"] = "invalid cursor"
		}
	}
	if len(f) > 0 {
		return MessagePage{}, apperr.Validation(f)
	}
	out := MessagePage{Items: []ChatMessage{}}
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := s.access(ctx, tx, actor, in.TripID, "chat.read"); err != nil {
			return err
		}
		rows, _ := tx.Query(ctx, `SELECT `+cols+` FROM chat.chat_messages
			WHERE trip_id = $1 AND ($2::timestamptz IS NULL OR (created_at, id) < ($2, $3))
			ORDER BY created_at DESC, id DESC LIMIT $4`, in.TripID, at, after, in.Limit+1)
		ms, err := pgx.CollectRows(rows, scan)
		if err != nil {
			return err
		}
		if len(ms) > in.Limit {
			ms, out.HasMore = ms[:in.Limit], true
			last := ms[len(ms)-1]
			next := encodeCursor(last.CreatedAt, last.ID)
			out.NextCursor = &next
		}
		if len(ms) > 0 {
			out.Items = ms
		}
		return nil
	})
	return out, err
}

// cursor = base64url("<created_at RFC 3339 nano> <id>"), opaque to clients.
func encodeCursor(at time.Time, id uuid.UUID) string {
	return base64.RawURLEncoding.EncodeToString([]byte(at.UTC().Format(time.RFC3339Nano) + " " + id.String()))
}

func decodeCursor(c string) (*time.Time, uuid.UUID, error) {
	b, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return nil, uuid.Nil, err
	}
	ts, rawID, ok := strings.Cut(string(b), " ")
	if !ok {
		return nil, uuid.Nil, errors.New("cursor: no id")
	}
	at, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return nil, uuid.Nil, err
	}
	id, err := uuid.Parse(rawID)
	return &at, id, err
}

// Send: Owner / Participant, chat on, trip not archived, any status (R4). Body trimmed, 1–2000 code points
// (R5, 422). Idempotent on the client id (R10): same id of the same trip and sender → the stored message,
// created = false (200); an id used by another trip / sender → 422. The rate limit (R11) is in the HTTP adapter.
func (s *Service) Send(ctx context.Context, actor auth.Actor, in SendInput) (out ChatMessage, created bool, err error) {
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		// The trip row stays locked (FOR UPDATE) until commit: no send slips past the Owner turning chat off
		// or archiving.
		a, err := s.access(ctx, tx, actor, in.TripID, "chat.send")
		if err != nil {
			return err
		}
		f := map[string]string{}
		if in.ID == uuid.Nil {
			f["id"] = "required"
		}
		body := strings.TrimSpace(in.Body)
		if n := utf8.RuneCountInString(body); n < 1 || n > 2000 {
			f["body"] = "must be 1-2000 characters"
		}
		if len(f) > 0 {
			return apperr.Validation(f)
		}
		tag, err := tx.Exec(ctx, `INSERT INTO chat.chat_messages (id, trip_id, sender_member_id, body)
			VALUES ($1, $2, $3, $4) ON CONFLICT (id) DO NOTHING`, in.ID, in.TripID, a.MemberID, body)
		if err != nil {
			return err
		}
		rows, _ := tx.Query(ctx, `SELECT `+cols+` FROM chat.chat_messages WHERE id = $1`, in.ID)
		if out, err = pgx.CollectExactlyOneRow(rows, scan); err != nil {
			return err
		}
		if tag.RowsAffected() == 0 { // retry of an id already stored
			if out.TripID != in.TripID || out.SenderMemberID != a.MemberID {
				return apperr.Validation(map[string]string{"id": "already used by another message"})
			}
			return nil
		}
		created = true
		return changelog.Append(ctx, tx, in.TripID, "chat_messages", out.ID, "upsert", &out.Version)
	})
	return out, created, err
}

// DeleteAll is the trip.ArchivedFunc (BR-CHAT-04, CHAT.md §6.4): every message of the trip and their change_log
// rows, in the archive transaction. No delete rows are logged: apps drop local chat when they see archived_at.
func (s *Service) DeleteAll(ctx context.Context, tx pgx.Tx, tripID uuid.UUID) error {
	if _, err := tx.Exec(ctx, `DELETE FROM chat.chat_messages WHERE trip_id = $1`, tripID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `DELETE FROM platform.change_log WHERE trip_id = $1 AND entity = 'chat_messages'`, tripID)
	return err
}

// MergeMember handles trip.member.merged {from, to} in the merge transaction (BR-CHAT-02): messages of from
// (sent while it was a claimed member, before unassign) move to to; version + 1 so clients take the new row.
func (s *Service) MergeMember(ctx context.Context, tx pgx.Tx, tripID, from, to, _ uuid.UUID) error {
	rows, _ := tx.Query(ctx, `UPDATE chat.chat_messages SET sender_member_id = $3, version = version + 1
		WHERE trip_id = $1 AND sender_member_id = $2 RETURNING id, version`, tripID, from, to)
	var id uuid.UUID
	var version int
	var moved []ChatMessage
	if _, err := pgx.ForEachRow(rows, []any{&id, &version}, func() error {
		moved = append(moved, ChatMessage{ID: id, Version: version})
		return nil
	}); err != nil {
		return err
	}
	for _, m := range moved {
		if err := changelog.Append(ctx, tx, tripID, "chat_messages", m.ID, "upsert", &m.Version); err != nil {
			return err
		}
	}
	return nil
}

// SyncMessages is the read-only view for delta pull / realtime (entity chat_messages): the messages of ids in
// the trip. No snapshot form: a whole-trip download excludes chat (BACKEND_CONTRACTS §11).
func (s *Service) SyncMessages(ctx context.Context, tx pgx.Tx, tripID uuid.UUID, ids []uuid.UUID) ([]ChatMessage, error) {
	rows, _ := tx.Query(ctx, `SELECT `+cols+` FROM chat.chat_messages WHERE trip_id = $1 AND id = ANY($2)`, tripID, ids)
	return pgx.CollectRows(rows, scan)
}

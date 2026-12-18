package store

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type Event struct {
	ID         uuid.UUID
	MerchantID uuid.UUID
	InvoiceID  uuid.UUID
	Type       string
	Payload    []byte // JSON
	CreatedAt  time.Time
}

// InsertEvent writes an event and, if the merchant has a webhook URL, a
// pending delivery. Call it in the same transaction as the change it reports.
func (q Q) InsertEvent(ctx context.Context, e Event) error {
	if _, err := q.db.Exec(ctx, `
		INSERT INTO events (id, merchant_id, invoice_id, type, payload) VALUES ($1, $2, $3, $4, $5)`,
		e.ID, e.MerchantID, e.InvoiceID, e.Type, e.Payload); err != nil {
		return err
	}
	_, err := q.db.Exec(ctx, `
		INSERT INTO webhook_deliveries (event_id)
		SELECT $1 FROM merchants WHERE id = $2 AND webhook_url IS NOT NULL`, e.ID, e.MerchantID)
	return err
}

// InvoiceEvents lists an invoice's events, oldest first.
func (q Q) InvoiceEvents(ctx context.Context, invoiceID uuid.UUID) ([]Event, error) {
	rows, err := q.db.Query(ctx, `
		SELECT id, merchant_id, invoice_id, type, payload, created_at FROM events
		WHERE invoice_id = $1 ORDER BY created_at, id`, invoiceID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Event, error) {
		var e Event
		err := r.Scan(&e.ID, &e.MerchantID, &e.InvoiceID, &e.Type, &e.Payload, &e.CreatedAt)
		return e, err
	})
}

type Delivery struct {
	EventID   uuid.UUID
	EventType string
	Payload   []byte
	URL       string
	Secret    string
	Attempts  int
}

// ClaimDeliveries leases up to limit due deliveries for lease. Another
// dispatcher skips the leased rows; if this one crashes, the lease expires
// and the delivery is retried. Receivers dedupe on the event ID.
func (q Q) ClaimDeliveries(ctx context.Context, limit int, lease time.Duration) ([]Delivery, error) {
	rows, err := q.db.Query(ctx, `
		WITH due AS (
			SELECT event_id FROM webhook_deliveries
			WHERE status = 'pending' AND next_attempt_at <= now()
			ORDER BY next_attempt_at
			LIMIT $1
			FOR UPDATE SKIP LOCKED
		)
		UPDATE webhook_deliveries d SET next_attempt_at = now() + make_interval(secs => $2)
		FROM due, events e, merchants m
		WHERE d.event_id = due.event_id AND e.id = d.event_id AND m.id = e.merchant_id
		RETURNING d.event_id, e.type, e.payload, coalesce(m.webhook_url, ''), m.webhook_secret, d.attempts`,
		limit, lease.Seconds())
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Delivery, error) {
		var d Delivery
		err := r.Scan(&d.EventID, &d.EventType, &d.Payload, &d.URL, &d.Secret, &d.Attempts)
		return d, err
	})
}

func (q Q) MarkDelivered(ctx context.Context, eventID uuid.UUID, statusCode int) error {
	_, err := q.db.Exec(ctx, `
		UPDATE webhook_deliveries SET status = 'delivered', attempts = attempts + 1,
		       last_status_code = $2, last_error = NULL, delivered_at = now()
		WHERE event_id = $1`, eventID, statusCode)
	return err
}

// MarkAttemptFailed records a failed attempt. With next set it schedules a
// retry; with next zero it gives up (status failed).
func (q Q) MarkAttemptFailed(ctx context.Context, eventID uuid.UUID, statusCode int, msg string, next time.Time) error {
	var code any
	if statusCode != 0 {
		code = statusCode
	}
	if next.IsZero() {
		_, err := q.db.Exec(ctx, `
			UPDATE webhook_deliveries SET status = 'failed', attempts = attempts + 1, last_status_code = $2, last_error = $3
			WHERE event_id = $1`, eventID, code, msg)
		return err
	}
	_, err := q.db.Exec(ctx, `
		UPDATE webhook_deliveries SET attempts = attempts + 1, last_status_code = $2, last_error = $3, next_attempt_at = $4
		WHERE event_id = $1`, eventID, code, msg, next)
	return err
}

type DeliveryStatus struct {
	EventID  uuid.UUID
	Type     string
	Status   string
	Attempts int
}

// InvoiceDeliveries reports delivery state per event, for tests and the demo.
func (q Q) InvoiceDeliveries(ctx context.Context, invoiceID uuid.UUID) ([]DeliveryStatus, error) {
	rows, err := q.db.Query(ctx, `
		SELECT e.id, e.type, d.status, d.attempts FROM events e JOIN webhook_deliveries d ON d.event_id = e.id
		WHERE e.invoice_id = $1 ORDER BY e.created_at, e.id`, invoiceID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (DeliveryStatus, error) {
		var d DeliveryStatus
		err := r.Scan(&d.EventID, &d.Type, &d.Status, &d.Attempts)
		return d, err
	})
}

package webhook

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/ArifinLabs/stablepay-demo/internal/store"
)

// Dispatcher delivers pending webhook events from the outbox.
type Dispatcher struct {
	st          *store.Store
	client      *http.Client
	log         *slog.Logger
	MaxAttempts int           // give up after this many failed attempts
	BaseDelay   time.Duration // first retry delay; doubles each attempt
	MaxDelay    time.Duration // cap on the delay
	Interval    time.Duration // how often to look for due deliveries
	Lease       time.Duration // how long a claimed delivery is hidden from other dispatchers
	now         func() time.Time
	jitter      func() float64 // in [0,1)
}

func NewDispatcher(st *store.Store, log *slog.Logger) *Dispatcher {
	return &Dispatcher{
		st: st,
		client: &http.Client{
			Timeout: 10 * time.Second,
			// Never follow redirects: a 3xx is a failed delivery, and following
			// it would send a signed payload to a URL the merchant did not register.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		log:         log,
		MaxAttempts: 12,
		BaseDelay:   10 * time.Second,
		MaxDelay:    time.Hour,
		Interval:    time.Second,
		Lease:       time.Minute,
		now:         time.Now,
		jitter:      rand.Float64,
	}
}

// Backoff returns the delay before the next attempt after `failed` failed
// attempts (1, 2, ...): base * 2^(failed-1), capped at max, then spread by
// ±20% so many failing deliveries do not retry in lockstep.
func Backoff(failed int, base, max time.Duration, jitter float64) time.Duration {
	d := base
	for i := 1; i < failed && d < max; i++ {
		d *= 2
	}
	d = min(d, max)
	return time.Duration(float64(d) * (0.8 + 0.4*jitter))
}

// Run delivers until ctx is cancelled.
func (d *Dispatcher) Run(ctx context.Context) error {
	t := time.NewTicker(d.Interval)
	defer t.Stop()
	for {
		if _, err := d.DeliverDue(ctx); err != nil && ctx.Err() == nil {
			d.log.Warn("webhook dispatch failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// DeliverDue sends every due delivery once and returns how many it tried.
func (d *Dispatcher) DeliverDue(ctx context.Context) (int, error) {
	ds, err := d.st.Q().ClaimDeliveries(ctx, 20, d.Lease)
	if err != nil {
		return 0, err
	}
	for _, del := range ds {
		code, err := d.send(ctx, del)
		if err == nil {
			d.log.Info("webhook delivered", "event", del.EventID, "type", del.EventType, "status", code)
			if err := d.st.Q().MarkDelivered(ctx, del.EventID, code); err != nil {
				return len(ds), err
			}
			continue
		}
		failed := del.Attempts + 1
		var next time.Time
		if failed < d.MaxAttempts {
			next = d.now().Add(Backoff(failed, d.BaseDelay, d.MaxDelay, d.jitter()))
		}
		d.log.Warn("webhook attempt failed", "event", del.EventID, "attempt", failed, "err", err, "retry_at", next)
		if err := d.st.Q().MarkAttemptFailed(ctx, del.EventID, code, err.Error(), next); err != nil {
			return len(ds), err
		}
	}
	return len(ds), nil
}

func (d *Dispatcher) send(ctx context.Context, del store.Delivery) (int, error) {
	if del.URL == "" {
		return 0, errors.New("merchant has no webhook URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, del.URL, bytes.NewReader(del.Payload))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "stablepay-demo-webhooks/1")
	req.Header.Set(HeaderEventID, del.EventID.String())
	req.Header.Set(HeaderEventType, del.EventType)
	req.Header.Set(HeaderSignature, Sign([]byte(del.Secret), d.now(), del.Payload))
	resp, err := d.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return resp.StatusCode, fmt.Errorf("receiver answered %d", resp.StatusCode)
	}
	return resp.StatusCode, nil
}

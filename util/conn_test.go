package util

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/getsentry/sentry-go"
	proxy "github.com/shogo82148/go-sql-proxy"
)

// captureTransport records what sentry would have sent over the wire.
type captureTransport struct {
	events []*sentry.Event
}

func (t *captureTransport) Configure(sentry.ClientOptions)        {}
func (t *captureTransport) SendEvent(event *sentry.Event)         { t.events = append(t.events, event) }
func (t *captureTransport) Flush(time.Duration) bool              { return true }
func (t *captureTransport) FlushWithContext(context.Context) bool { return true }
func (t *captureTransport) Close()                                {}

// emittedSpans runs fn inside a fully sampled transaction and returns the spans
// it produced, as sentry would have received them.
func emittedSpans(t *testing.T, fn func(ctx context.Context)) []*sentry.Span {
	t.Helper()

	transport := &captureTransport{}
	err := sentry.Init(sentry.ClientOptions{
		Dsn:              "https://user@example.com/1",
		Transport:        transport,
		EnableTracing:    true,
		TracesSampleRate: 1.0,
	})
	if err != nil {
		t.Fatalf("Unable to init sentry: %s", err)
	}

	tx := sentry.StartTransaction(context.Background(), "conn_test")
	fn(tx.Context())
	tx.Finish()

	if len(transport.events) != 1 {
		t.Fatalf("Miss match value: want 1 event, got %d", len(transport.events))
	}

	return transport.events[0].Spans
}

// TestEmitSlowSpanDatesSpanByMeasuredElapsed guards the span duration reported to
// sentry: it must equal the measured elapsed time, not twice it.
func TestEmitSlowSpanDatesSpanByMeasuredElapsed(t *testing.T) {
	// Arrange
	const since = 120 * time.Millisecond
	startTime := time.Now().Add(-since)

	// Act
	spans := emittedSpans(t, func(ctx context.Context) {
		emitSlowSpan(ctx, "db.sql.query.slow", startTime, since, 50*time.Millisecond, "SELECT 1", nil)
	})

	// Assert
	if len(spans) != 1 {
		t.Fatalf("Miss match value: want 1 span, got %d", len(spans))
	}

	span := spans[0]
	if got := span.EndTime.Sub(span.StartTime); got != since {
		t.Errorf("Miss match value: want %s, got %s", since, got)
	}
	if !span.StartTime.Equal(startTime) {
		t.Errorf("Miss match value: want %s, got %s", startTime, span.StartTime)
	}
	if span.EndTime.After(time.Now()) {
		t.Errorf("Miss match value: end time %s is in the future", span.EndTime)
	}
}

func TestEmitSlowSpanDescribesStatement(t *testing.T) {
	// Arrange
	const query = "SELECT * FROM users WHERE id = ?"

	// Act
	spans := emittedSpans(t, func(ctx context.Context) {
		emitSlowSpan(ctx, "db.sql.exec.slow", time.Now().Add(-time.Second), time.Second, 50*time.Millisecond, query, nil)
	})

	// Assert
	if len(spans) != 1 {
		t.Fatalf("Miss match value: want 1 span, got %d", len(spans))
	}
	if spans[0].Op != "db.sql.exec.slow" {
		t.Errorf("Miss match value: want db.sql.exec.slow, got %s", spans[0].Op)
	}
	if spans[0].Description != query {
		t.Errorf("Miss match value: want %s, got %s", query, spans[0].Description)
	}
}

func TestEmitSlowSpanPeriodGate(t *testing.T) {
	period := 50 * time.Millisecond

	tests := []struct {
		name  string
		since time.Duration
		want  int
	}{
		{name: "faster than period is not reported", since: 10 * time.Millisecond, want: 0},
		{name: "exactly period is not reported", since: period, want: 0},
		{name: "slower than period is reported", since: period + time.Millisecond, want: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Act
			spans := emittedSpans(t, func(ctx context.Context) {
				emitSlowSpan(ctx, "db.sql.query.slow", time.Now().Add(-tt.since), tt.since, period, "SELECT 1", nil)
			})

			// Assert
			if len(spans) != tt.want {
				t.Errorf("Miss match value: want %d spans, got %d", tt.want, len(spans))
			}
		})
	}
}

// TestEmitSlowSpanOmitsArgValues guards personal data: bound values must not reach
// sentry anywhere in the span, while the statement itself stays readable.
func TestEmitSlowSpanOmitsArgValues(t *testing.T) {
	const query = "INSERT INTO contacts (name, email, tel, address, memo) VALUES (?, ?, ?, ?, ?)"

	personal := []string{
		"FAKE-NAME-Taro",
		"fake-applicant@example.com",
		"090-0000-0000",
		"FAKE-ADDRESS-1-2-3",
		"FAKE-MEMO-meeting-notes",
	}

	ordinalArgs := make([]driver.NamedValue, 0, len(personal))
	namedArgs := make([]driver.NamedValue, 0, len(personal))
	for i, v := range personal {
		ordinalArgs = append(ordinalArgs, driver.NamedValue{Ordinal: i + 1, Value: v})
		namedArgs = append(namedArgs, driver.NamedValue{Name: fmt.Sprintf("arg%d", i+1), Ordinal: i + 1, Value: []byte(v)})
	}

	tests := []struct {
		name string
		op   string
		args []driver.NamedValue
	}{
		{name: "exec with ordinal args", op: "db.sql.exec.slow", args: ordinalArgs},
		{name: "query with ordinal args", op: "db.sql.query.slow", args: ordinalArgs},
		{name: "query with named byte args", op: "db.sql.query.slow", args: namedArgs},
		{name: "no args", op: "db.sql.query.slow", args: nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Act
			spans := emittedSpans(t, func(ctx context.Context) {
				emitSlowSpan(ctx, tt.op, time.Now().Add(-time.Second), time.Second, 50*time.Millisecond, query, tt.args)
			})

			// Assert
			if len(spans) != 1 {
				t.Fatalf("Miss match value: want 1 span, got %d", len(spans))
			}

			span := spans[0]
			if span.Op != tt.op {
				t.Errorf("Miss match value: want %s, got %s", tt.op, span.Op)
			}
			if span.Description != query {
				t.Errorf("Miss match value: want %s, got %s", query, span.Description)
			}
			if got := span.Data["args_count"]; got != len(tt.args) {
				t.Errorf("Miss match value: want args_count=%d, got %v", len(tt.args), got)
			}
			if len(span.Data) != 1 {
				t.Errorf("Miss match value: want only args_count, got %v", span.Data)
			}

			payload, err := json.Marshal(span)
			if err != nil {
				t.Fatalf("Unable to marshal span: %s", err)
			}
			for _, v := range personal {
				if strings.Contains(string(payload), v) {
					t.Errorf("Personal data %q reached sentry: %s", v, payload)
				}
			}
		})
	}
}

// TestSlowQueryHooksOmitArgValues runs the hooks DBSlowQuery registers, so passing
// the values on from there is caught too.
func TestSlowQueryHooksOmitArgValues(t *testing.T) {
	const (
		query = "UPDATE contacts SET memo = ? WHERE id = ?"
		value = "FAKE-MEMO-meeting-notes"
	)

	hooks := slowQueryHooks(50 * time.Millisecond)
	stmt := &proxy.Stmt{QueryString: query}
	args := []driver.NamedValue{{Ordinal: 1, Value: value}, {Ordinal: 2, Value: int64(1)}}
	started := time.Now().Add(-time.Second)

	tests := []struct {
		op   string
		post func(ctx context.Context) error
	}{
		{op: "db.sql.exec.slow", post: func(ctx context.Context) error { return hooks.PostExec(ctx, started, stmt, args, nil, nil) }},
		{op: "db.sql.query.slow", post: func(ctx context.Context) error { return hooks.PostQuery(ctx, started, stmt, args, nil, nil) }},
	}

	for _, tt := range tests {
		t.Run(tt.op, func(t *testing.T) {
			// Act
			spans := emittedSpans(t, func(ctx context.Context) {
				if err := tt.post(ctx); err != nil {
					t.Fatalf("Unable to run the hook: %s", err)
				}
			})

			// Assert
			if len(spans) != 1 {
				t.Fatalf("Miss match value: want 1 span, got %d", len(spans))
			}
			if spans[0].Op != tt.op || spans[0].Description != query || spans[0].Data["args_count"] != len(args) || len(spans[0].Data) != 1 {
				t.Errorf("Miss match value: got op=%s description=%s data=%v", spans[0].Op, spans[0].Description, spans[0].Data)
			}

			payload, err := json.Marshal(spans[0])
			if err != nil {
				t.Fatalf("Unable to marshal span: %s", err)
			}
			if strings.Contains(string(payload), value) {
				t.Errorf("The value %q reached sentry: %s", value, payload)
			}
		})
	}
}

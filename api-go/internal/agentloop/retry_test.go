package agentloop

import (
	"bytes"
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"xmustard/api-go/internal/modelrelay"
	"xmustard/api-go/internal/openaifake"
)

// noWait records the waits a run asks for instead of taking them.
func noWait(cfg *Config) *[]time.Duration {
	var waits []time.Duration
	cfg.wait = func(_ context.Context, d time.Duration) { waits = append(waits, d) }
	return &waits
}

func status(code int, retryAfter string) openaifake.Turn {
	t := openaifake.Turn{Status: code}
	if retryAfter != "" {
		t.Headers = map[string]string{"Retry-After": retryAfter}
	}
	return t
}

func TestEveryClassHasARetryRow(t *testing.T) {
	for _, c := range modelrelay.Classes() {
		if _, ok := retries[c]; !ok {
			t.Errorf("%s has no row", c)
		}
	}
	if len(retries) != len(modelrelay.Classes()) {
		t.Errorf("%d rows for %d classes", len(retries), len(modelrelay.Classes()))
	}
}

func TestRetryDelay(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		hint     string
		n        int
		min, max time.Duration // max 0: no retry
	}{
		{"", 0, 250 * time.Millisecond, 500 * time.Millisecond},
		{"", 3, 2 * time.Second, 4 * time.Second},
		{"", 9, 4 * time.Second, 8 * time.Second},
		{"", 10, 0, 0},
		{"20", 0, 20 * time.Second, 20 * time.Second},
		{"1", 9, 4 * time.Second, 8 * time.Second}, // a shorter hint does not hurry it
		{"300", 0, 5 * time.Minute, 5 * time.Minute},
		{"301", 0, 0, 0},
		{"9223372036854775807", 0, 0, 0},
		{"-5", 0, 250 * time.Millisecond, 500 * time.Millisecond},
		{"soon", 0, 250 * time.Millisecond, 500 * time.Millisecond},
		{now.Add(time.Minute).Format(http.TimeFormat), 0, time.Minute, time.Minute},
		{now.Add(-time.Minute).Format(http.TimeFormat), 0, 250 * time.Millisecond, 500 * time.Millisecond},
		{now.Add(time.Hour).Format(http.TimeFormat), 0, 0, 0},
	} {
		for range 50 { // the jitter
			d, ok := retryDelay(&modelrelay.Failure{Class: modelrelay.RateLimit, RetryAfter: tc.hint}, tc.n, now)
			if ok != (tc.max != 0) || ok && (d < tc.min || d > tc.max) {
				t.Fatalf("hint %q, retry %d: %s, %v", tc.hint, tc.n, d, ok)
			}
		}
	}
}

func TestTemporaryFailuresAreRetried(t *testing.T) {
	for name, bad := range map[string]openaifake.Turn{
		"rate limit": status(429, "20"), "overloaded": status(503, "20"), "provider": status(500, "20"), "timeout": status(504, "20"),
		"cut before any text": {Events: []openaifake.Event{call("9", "bash", `{"command":"touch x"}`)}, Cut: true},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newFixture(t, false, openaifake.Script{"big": {bad, bad, calls(call("1", "list", `{}`)), bad, answer("ok")}})
			cfg := fx.config()
			waits := noWait(&cfg)
			res := fx.run(context.Background(), cfg)
			reqs := fx.model.Requests()
			if res.Outcome != Completed || res.Text != "ok" || len(reqs) != 5 || len(res.Usage) != 5 || len(*waits) != 3 {
				t.Fatalf("%+v after %d requests and waits %v", res, len(reqs), *waits)
			}
			if !bytes.Equal(reqs[0].Body, reqs[1].Body) || !bytes.Equal(reqs[0].Body, reqs[2].Body) || !bytes.Equal(reqs[3].Body, reqs[4].Body) {
				t.Fatal("a retry sent another request")
			}
			if !bad.Cut && !slices.Equal(*waits, []time.Duration{20 * time.Second, 20 * time.Second, 20 * time.Second}) {
				t.Fatalf("waits %v", *waits)
			}
			var details []string
			for _, e := range fx.events {
				if e.Type == EventRetry {
					details = append(details, e.Detail)
					if e.Failure == "" || e.Step == 0 || e.MS == 0 {
						t.Fatalf("%+v", e)
					}
				}
			}
			// the count starts again after an answer
			if want := []string{"retry 1 of 10", "retry 2 of 10", "retry 1 of 10"}; !slices.Equal(details, want) {
				t.Fatalf("%q", details)
			}
		})
	}
}

func TestLastingFailuresAreNotRetried(t *testing.T) {
	for name, bad := range map[string]openaifake.Turn{
		"auth": status(401, "1"), "payment": status(402, "1"), "too large": status(413, "1"), "invalid": status(400, "1"),
		"overflow":        {Status: 400, Body: `{"error":{"code":"context_length_exceeded"}}`},
		"filter":          {Status: 400, Body: `{"error":{"code":"content_filter"}}`},
		"no finish":       {Events: []openaifake.Event{{Text: "Done."}}},
		"cut after text":  {Events: []openaifake.Event{{Text: "Half an answer that was shown."}}, Cut: true},
		"a hint too long": status(429, "301"),
	} {
		t.Run(name, func(t *testing.T) {
			fx := newFixture(t, false, openaifake.Script{"big": {bad, answer("a retry")}})
			cfg := fx.config()
			waits := noWait(&cfg)
			if res := fx.run(context.Background(), cfg); res.Outcome != Failed || len(fx.model.Requests()) != 1 || len(*waits) != 0 {
				t.Fatalf("%+v after %d requests and waits %v", res, len(fx.model.Requests()), *waits)
			}
		})
	}
}

func TestRetriesAreBounded(t *testing.T) {
	bad := slices.Repeat([]openaifake.Turn{status(503, "")}, 12)
	fx := newFixture(t, false, openaifake.Script{"big": bad})
	cfg := fx.config()
	noWait(&cfg)
	res := fx.run(context.Background(), cfg)
	if res.Outcome != Failed || res.Failure != modelrelay.Overloaded || !strings.HasSuffix(res.Detail, "(retries: 10)") || len(fx.model.Requests()) != 11 {
		t.Fatalf("%+v after %d requests", res, len(fx.model.Requests()))
	}

	fx = newFixture(t, false, openaifake.Script{"big": bad})
	cfg = fx.config()
	noWait(&cfg)
	cfg.MaxSteps = 3
	if res := fx.run(context.Background(), cfg); res.Outcome != StepCap || len(fx.model.Requests()) != 3 {
		t.Fatalf("%+v after %d requests", res, len(fx.model.Requests()))
	}
}

func TestCancelEndsTheWait(t *testing.T) {
	fx := newFixture(t, false, openaifake.Script{"big": {status(429, "200"), answer("ok")}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := fx.config() // with the real wait
	emit := cfg.Emit
	cfg.Emit = func(e Event) error {
		if e.Type == EventRetry {
			time.AfterFunc(50*time.Millisecond, cancel)
		}
		return emit(e)
	}
	s := fx.session(cfg)
	began := time.Now()
	fx.turn(ctx, s, "first", Cancelled)
	if d := time.Since(began); d > 5*time.Second {
		t.Fatalf("the cancel took %s", d)
	}
	fx.turn(context.Background(), s, "second", Completed)
	fx.sendable()
}

func TestHelperFailuresAreRetried(t *testing.T) {
	fx := newFixture(t, false, openaifake.Script{
		"big":   {calls(taskCall("locate", goodBrief)), answer("Done.")},
		"small": {status(429, ""), answer("Found it in a.go:1.")}})
	cfg := fx.config()
	noWait(&cfg)
	cfg.Sister = "small"
	if res := fx.run(context.Background(), cfg); res.Outcome != Completed || len(res.Usage) != 4 {
		t.Fatalf("%+v", res)
	}
	if e := envelopeOf(t, fx); e.Status != Completed || !strings.Contains(e.Summary, "a.go:1") {
		t.Fatalf("%+v", e)
	}
}

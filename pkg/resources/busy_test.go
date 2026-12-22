package resources

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// busyCtx returns a Ctx whose log lines go to logs.
func busyCtx(ctx context.Context, logs *[]string) *resource.Ctx {
	return &resource.Ctx{Context: ctx, Log: func(m string) { *logs = append(*logs, m) }}
}

// shortBusyInterval makes retryBusy wait d between tries for one test.
func shortBusyInterval(t *testing.T, d time.Duration) {
	old := busyInterval
	busyInterval = d
	t.Cleanup(func() { busyInterval = old })
}

// tries is a scripted run: each call returns the next output, failing
// unless the output is "ok", and records the time left it was given.
type tries struct {
	outs []string
	left []time.Duration
}

var errTry = errors.New("try failed")

func (r *tries) run(left time.Duration) (string, error) {
	r.left = append(r.left, left)
	out := r.outs[len(r.left)-1]
	if out == "ok" {
		return out, nil
	}
	return out, errTry
}

// busyLock names the reason in outputs that start with "locked ".
func busyLock(out string) string {
	if strings.HasPrefix(out, "locked ") {
		return out
	}
	return ""
}

func TestRetryBusy(t *testing.T) {
	shortBusyInterval(t, 10*time.Millisecond)

	t.Run("success at once logs nothing", func(t *testing.T) {
		var logs []string
		r := &tries{outs: []string{"ok"}}
		out, err := retryBusy(busyCtx(context.Background(), &logs), time.Minute, r.run, busyLock)
		if out != "ok" || err != nil || len(logs) != 0 || len(r.left) != 1 {
			t.Fatalf("out %q, err %v, logs %q, tries %d", out, err, logs, len(r.left))
		}
	})

	t.Run("one reason is logged once", func(t *testing.T) {
		var logs []string
		r := &tries{outs: []string{"locked A", "locked A", "ok"}}
		out, err := retryBusy(busyCtx(context.Background(), &logs), 2*time.Second, r.run, busyLock)
		if out != "ok" || err != nil {
			t.Fatalf("out %q, err %v", out, err)
		}
		if !reflect.DeepEqual(logs, []string{"waiting: locked A"}) {
			t.Fatalf("logs %q", logs)
		}
		if len(r.left) != 3 {
			t.Fatalf("%d tries", len(r.left))
		}
		for i, left := range r.left {
			if left < time.Second || left > 2*time.Second || i > 0 && left >= r.left[i-1] {
				t.Fatalf("left %v", r.left)
			}
		}
	})

	t.Run("each distinct reason is logged once", func(t *testing.T) {
		var logs []string
		r := &tries{outs: []string{"locked A", "locked B", "locked A", "ok"}}
		if _, err := retryBusy(busyCtx(context.Background(), &logs), time.Minute, r.run, busyLock); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(logs, []string{"waiting: locked A", "waiting: locked B"}) {
			t.Fatalf("logs %q", logs)
		}
	})

	t.Run("a failure busy does not know returns at once", func(t *testing.T) {
		var logs []string
		r := &tries{outs: []string{"locked A", "E: Unable to locate package x", "ok"}}
		out, err := retryBusy(busyCtx(context.Background(), &logs), time.Minute, r.run, busyLock)
		if out != "E: Unable to locate package x" || err != errTry || len(r.left) != 2 {
			t.Fatalf("out %q, err %v, tries %d", out, err, len(r.left))
		}
	})

	t.Run("a passed wait returns the last error", func(t *testing.T) {
		var logs []string
		r := &tries{outs: []string{"locked A", "locked B", "ok"}}
		// The first try is within the wait; the second, after one
		// interval, is past it, and its output comes back.
		shortBusyInterval(t, 400*time.Millisecond)
		out, err := retryBusy(busyCtx(context.Background(), &logs), 200*time.Millisecond, r.run, busyLock)
		if out != "locked B" || err != errTry || len(r.left) != 2 {
			t.Fatalf("out %q, err %v, tries %d", out, err, len(r.left))
		}
		// The time left never drops below a second.
		if !reflect.DeepEqual(r.left, []time.Duration{time.Second, time.Second}) {
			t.Fatalf("left %v", r.left)
		}
		if !reflect.DeepEqual(logs, []string{"waiting: locked A"}) {
			t.Fatalf("logs %q", logs)
		}
	})

	t.Run("a cancelled context returns without waiting", func(t *testing.T) {
		shortBusyInterval(t, time.Hour)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		var logs []string
		r := &tries{outs: []string{"locked A", "ok"}}
		start := time.Now()
		out, err := retryBusy(busyCtx(ctx, &logs), time.Hour, r.run, busyLock)
		if out != "locked A" || err != errTry || len(r.left) != 1 || time.Since(start) > time.Minute {
			t.Fatalf("out %q, err %v, tries %d", out, err, len(r.left))
		}
	})
}

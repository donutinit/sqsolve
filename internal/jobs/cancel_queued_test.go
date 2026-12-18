// SPDX-License-Identifier: AGPL-3.0-only

package jobs

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/donutinit/sqsolve/internal/audit"
)

// K-16: a queued job of any type can be cancelled (it has not started, so
// nothing of its work is cut halfway), and the job says so in Cancellable,
// which the job page and the API read. Once it runs, only the types marked
// Cancellable can be. A type's Cancelled hook runs for a job cancelled while
// queued, and only then.
func TestQueuedJobsOfAnyTypeCanBeCancelled(t *testing.T) {
	m, _ := newManager(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	var hooked []string
	hook := func(_ context.Context, j *Job) {
		mu.Lock()
		hooked = append(hooked, j.ID)
		mu.Unlock()
	}
	ran := make(chan string, 4)
	hold := make(chan struct{})
	m.Register(Spec{Type: "t.destructive", Lock: LockWrite, Cancelled: hook, Run: func(ctx context.Context, r *Run) error {
		ran <- r.Job.ID
		<-hold
		return nil
	}})
	m.Register(Spec{Type: "t.slow", Cancellable: true, Cancelled: hook, Run: func(ctx context.Context, r *Run) error {
		ran <- r.Job.ID
		<-ctx.Done()
		return ctx.Err()
	}})

	// Queued, with no dispatcher: both types report it and both cancel.
	for _, typ := range []string{"t.destructive", "t.slow"} {
		j, err := m.Enqueue(ctx, typ, "L", nil, audit.System, Unique())
		if err != nil {
			t.Fatal(err)
		}
		if g, _ := m.Get(ctx, j.ID); !g.Cancellable {
			t.Fatalf("a queued %s is not cancellable", typ)
		}
		if err := m.Cancel(ctx, j.ID); err != nil {
			t.Fatalf("cancel of a queued %s: %v", typ, err)
		}
		g, _ := m.Get(ctx, j.ID)
		if g.State != Cancelled || g.Cancellable || g.StartedAt != nil {
			t.Fatalf("queued %s after cancel: %+v", typ, g)
		}
		mu.Lock()
		if len(hooked) == 0 || hooked[len(hooked)-1] != j.ID {
			t.Fatalf("the Cancelled hook of %s did not run for its queued job: %v", typ, hooked)
		}
		mu.Unlock()
		// The cancelled job no longer holds Unique: the same request queues
		// a new job.
		if again, err := m.Enqueue(ctx, typ, "L", nil, audit.System, Unique()); err != nil || again.ID == j.ID {
			t.Fatalf("a cancelled unique %s still answers the request: %v", typ, err)
		} else if err := m.Cancel(ctx, again.ID); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	before := len(hooked)
	mu.Unlock()

	// Running: the destructive type is no longer cancellable, the other is;
	// neither runs the hook, which is for jobs that never started.
	m.Start(ctx)
	d, _ := m.Enqueue(ctx, "t.destructive", "L", nil, audit.System)
	if id := <-ran; id != d.ID {
		t.Fatalf("ran %s, want %s", id, d.ID)
	}
	if g, _ := m.Get(ctx, d.ID); g.State != Running || g.Cancellable {
		t.Fatalf("a running job of a type that cannot be cancelled: %+v", g)
	}
	if err := m.Cancel(ctx, d.ID); !errors.Is(err, ErrNotCancellable) {
		t.Fatalf("cancel of a running destructive job: %v", err)
	}
	close(hold)
	waitState(t, m, d.ID, Succeeded)
	s, _ := m.Enqueue(ctx, "t.slow", "L", nil, audit.System)
	if id := <-ran; id != s.ID {
		t.Fatalf("ran %s, want %s", id, s.ID)
	}
	if g, _ := m.Get(ctx, s.ID); g.State != Running || !g.Cancellable {
		t.Fatalf("a running cancellable job: %+v", g)
	}
	if err := m.Cancel(ctx, s.ID); err != nil {
		t.Fatal(err)
	}
	waitState(t, m, s.ID, Cancelled)
	mu.Lock()
	defer mu.Unlock()
	if len(hooked) != before {
		t.Fatalf("the Cancelled hook ran for a running job: %v", hooked[before:])
	}
}

package remind

import (
	"context"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Scrin/siikabot/db"
)

// outcome is what a fake delivery did. The timers' goroutines write it while the test reads it.
type outcome struct {
	mu      sync.Mutex
	sent    []time.Time
	removed int
}

// soFar is when the reminder was sent, and how many times it was deleted
func (o *outcome) soFar() (sent []time.Time, removed int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.sent), o.removed
}

// fakeDelivery is a delivery of a reminder that's due now, whose first failures attempts don't go out
func fakeDelivery(failures int) (*delivery, *outcome) {
	o := &outcome{}
	return &delivery{
		rem:      db.Reminder{ID: 1, RemindTime: time.Now()},
		schedule: newSchedule(),
		ctx:      context.Background(),
		send: func(context.Context, db.Reminder) bool {
			o.mu.Lock()
			defer o.mu.Unlock()
			o.sent = append(o.sent, time.Now())
			return len(o.sent) > failures
		},
		remove: func(context.Context, int64) error {
			o.mu.Lock()
			defer o.mu.Unlock()
			o.removed++
			return nil
		},
	}, o
}

// A reminder that couldn't be sent stays stored and is sent again, and is deleted once it has gone out
func TestAReminderIsDeletedOnlyOnceSent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, outcome := fakeDelivery(2)
		start := time.Now()
		d.schedule.add(1, 0, d.run)

		time.Sleep(firstRetryDelay + time.Second)
		synctest.Wait()
		if sent, removed := outcome.soFar(); len(sent) != 2 || removed != 0 {
			t.Fatalf("after two failures it was sent %d times and deleted %d times, want 2 and 0", len(sent), removed)
		}

		time.Sleep(2 * giveUpAfter)
		synctest.Wait()
		sent, removed := outcome.soFar()
		if len(sent) != 3 || removed != 1 {
			t.Fatalf("it was sent %d times and deleted %d times, want 3 and 1", len(sent), removed)
		}
		if got, want := sent[2].Sub(start), 3*firstRetryDelay; got != want {
			t.Errorf("the third attempt came %s after the first, want %s", got, want)
		}
	})
}

// A reminder waiting to be sent again can be deleted like any other
func TestAReminderWaitingForARetryCanBeCancelled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, outcome := fakeDelivery(1)
		d.schedule.add(1, 0, d.run)
		time.Sleep(time.Second)
		synctest.Wait()

		if !d.schedule.cancel(1) {
			t.Fatal("cancelling a reminder that waits for a retry failed")
		}
		time.Sleep(2 * giveUpAfter)
		synctest.Wait()
		if sent, _ := outcome.soFar(); len(sent) != 1 {
			t.Errorf("it was sent %d times after it was cancelled, want none", len(sent)-1)
		}
	})
}

// A reminder that never goes out, such as one in a room the bot was removed from, is given up after a day
func TestAReminderThatNeverGoesOutIsGivenUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, outcome := fakeDelivery(1 << 30)
		start := time.Now()
		d.schedule.add(1, 0, d.run)
		time.Sleep(3 * giveUpAfter)
		synctest.Wait()

		sent, removed := outcome.soFar()
		if removed != 1 {
			t.Errorf("it was deleted %d times, want 1", removed)
		}
		last := sent[len(sent)-1].Sub(start)
		if last > giveUpAfter || last < giveUpAfter-maxRetryDelay {
			t.Errorf("the last of %d attempts came %s after the first, want within the last %s of %s", len(sent), last, maxRetryDelay, giveUpAfter)
		}
	})
}

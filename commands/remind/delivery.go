package remind

import (
	"context"
	"html"
	"time"

	"github.com/Scrin/siikabot/db"
	"github.com/Scrin/siikabot/matrix"
	"github.com/Scrin/siikabot/metrics"
	"github.com/Scrin/siikabot/tracing"
	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// A reminder whose message doesn't go out is sent again after firstRetryDelay, and each further wait is twice
// as long as the one before it, up to maxRetryDelay. That's on top of the send queue's own retries, which last
// two minutes: a message can wait that long behind others without ever being tried. A reminder that still
// hasn't gone out giveUpAfter its first attempt is deleted, since its room is likely one the bot can no longer
// post in.
const (
	firstRetryDelay = 15 * time.Second
	maxRetryDelay   = time.Hour
	giveUpAfter     = 24 * time.Hour
)

// delivery sends a reminder when it's due, and deletes it once it has gone out. Until then the reminder stays
// stored, so one that couldn't be sent, or was waiting when the bot stopped, isn't lost.
//
// It may go out twice, when an attempt that seemed to fail got through after all, or the bot stops right after
// sending it. A reminder that comes twice is better than one that never does.
type delivery struct {
	rem      db.Reminder
	schedule *schedule
	// ctx and link are what deliveryContext gives
	ctx  context.Context
	link trace.Link
	// send posts the reminder in its room, reporting whether it went out, and remove deletes it from the
	// database
	send   func(ctx context.Context, rem db.Reminder) bool
	remove func(ctx context.Context, id int64) error

	attempts int
	// firstAttempt is when it was first sent, by this process
	firstAttempt time.Time
}

// run is what the reminder's timer calls
func (d *delivery) run() {
	// Deleted in the meantime
	if !d.schedule.claim(d.rem.ID) {
		return
	}
	d.attempts++
	if d.attempts == 1 {
		d.firstAttempt = time.Now()
	}

	opts := []trace.SpanStartOption{
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(
			attribute.String("matrix.room_id", d.rem.RoomID),
			attribute.String("matrix.user_id", d.rem.UserID),
			attribute.Int64("siikabot.remind.id", d.rem.ID),
			attribute.Int("siikabot.remind.attempt", d.attempts),
		),
	}
	if d.link.SpanContext.IsValid() {
		opts = append(opts, trace.WithLinks(d.link))
	}
	tracing.Run(d.ctx, tracer, "remind.deliver", d.attempt, opts...)
}

// attempt sends the reminder once, and either deletes it or puts it back in the schedule. While it's back
// there, it can be deleted like any reminder that's waiting.
func (d *delivery) attempt(ctx context.Context) {
	if d.send(ctx, d.rem) {
		d.delete(ctx)
		metrics.RecordReminderTriggered()
		log.Debug().
			Ctx(ctx).
			Int64("reminder_id", d.rem.ID).
			Str("user_id", d.rem.UserID).
			Str("room_id", d.rem.RoomID).
			Int("attempts", d.attempts).
			Msg("Reminder triggered")
		return
	}

	wait := retryDelay(d.attempts)
	if time.Since(d.firstAttempt)+wait > giveUpAfter {
		d.delete(ctx)
		metrics.RecordReminderGivenUp()
		log.Error().
			Ctx(ctx).
			Int64("reminder_id", d.rem.ID).
			Str("user_id", d.rem.UserID).
			Str("room_id", d.rem.RoomID).
			Int("attempts", d.attempts).
			Msg("Gave up a reminder that could not be sent")
		return
	}
	log.Warn().
		Ctx(ctx).
		Int64("reminder_id", d.rem.ID).
		Str("user_id", d.rem.UserID).
		Str("room_id", d.rem.RoomID).
		Int("attempts", d.attempts).
		Str("retry_in", wait.String()).
		Msg("Reminder could not be sent, trying again later")
	d.schedule.add(d.rem.ID, wait, d.run)
}

func (d *delivery) delete(ctx context.Context) {
	if err := d.remove(ctx, d.rem.ID); err != nil {
		log.Error().Ctx(ctx).Err(err).Int64("reminder_id", d.rem.ID).Msg("Failed to remove triggered reminder")
	}
}

// retryDelay is how long to wait after the given attempt, counted from 1, before the next one
func retryDelay(attempt int) time.Duration {
	delay := firstRetryDelay
	for i := 1; i < attempt && delay < maxRetryDelay; i++ {
		delay *= 2
	}
	return min(delay, maxRetryDelay)
}

// sendReminder posts a reminder in its room, mentioning whoever set it, and waits until it has gone out or been
// given up
func sendReminder(ctx context.Context, rem db.Reminder) bool {
	// The display name is the person's to choose, so it's escaped. The message is HTML already.
	sent := matrix.SendFormattedMessage(ctx, rem.RoomID, "<a href=\"https://matrix.to/#/"+html.EscapeString(rem.UserID)+"\">"+
		html.EscapeString(matrix.GetDisplayName(ctx, rem.UserID))+"</a> "+rem.Message)
	return <-sent != ""
}

package llmtools

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Scrin/siikabot/db"
	"github.com/Scrin/siikabot/matrix"
)

// noticePrefix begins every notice about what the model did with a tool
const noticePrefix = "[AI tool call]"

// maxNoticeBytes is how long a notice may get before the rest goes in another. Matrix takes events of up to 64
// KB, and a notice is in its event twice, as HTML and as text, and grows by a third when it's encrypted.
const maxNoticeBytes = 16 << 10

// ReminderNotices gathers what one round of tool calls did to reminders, so that the room is told in one
// notice rather than one for each call. The messages of every room go out through one queue, which a notice for
// each of many reminders would hold up.
type ReminderNotices struct {
	mu      sync.Mutex
	notices []reminderNotice
}

type reminderNotice struct {
	remindTime time.Time
	id         int64
	html       string
}

type reminderNoticesKey struct{}

// WithReminderNotices has the reminder tool leave its notices to be posted with Post
func WithReminderNotices(ctx context.Context, n *ReminderNotices) context.Context {
	return context.WithValue(ctx, reminderNoticesKey{}, n)
}

func reminderNoticesFrom(ctx context.Context) (*ReminderNotices, bool) {
	n, ok := ctx.Value(reminderNoticesKey{}).(*ReminderNotices)
	return n, ok
}

// add adds what was done to a reminder, as HTML. The calls of a round run at the same time.
func (n *ReminderNotices) add(rem db.Reminder, html string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.notices = append(n.notices, reminderNotice{remindTime: rem.RemindTime, id: rem.ID, html: html})
}

// Post tells the room what the round did, if it did anything. ctx is the turn's, whose room and place in the
// room, such as a thread, the notice goes to.
func (n *ReminderNotices) Post(ctx context.Context) {
	roomID, _ := ctx.Value("room_id").(string)
	target, _ := ctx.Value("reply_target").(matrix.Target)
	for _, notice := range n.messages() {
		matrix.SendFormattedNoticeTo(ctx, roomID, target, notice)
	}
}

// messages are the notices to post, as HTML: nearly always one, listing the reminders in the order they go off
func (n *ReminderNotices) messages() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	slices.SortStableFunc(n.notices, func(a, b reminderNotice) int {
		return cmp.Or(a.remindTime.Compare(b.remindTime), cmp.Compare(a.id, b.id))
	})

	var messages []string
	var part []string
	size := 0
	flush := func() {
		switch len(part) {
		case 0:
		case 1:
			messages = append(messages, noticePrefix+" "+part[0])
		default:
			messages = append(messages, noticePrefix+"<ul><li>"+strings.Join(part, "</li><li>")+"</li></ul>")
		}
		part, size = nil, 0
	}
	for _, notice := range n.notices {
		if size+len(notice.html) > maxNoticeBytes {
			flush()
		}
		part = append(part, notice.html)
		size += len(notice.html)
	}
	flush()
	return messages
}

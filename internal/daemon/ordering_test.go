package daemon

import (
	"fmt"
	"testing"

	"github.com/MarcFord/gmessages-omarchy-plugin/internal/wire"
)

// The badge can only promise messages the panel can actually list. An unread
// thread older than the convListLimit cutoff used to count toward the badge
// while being absent from the conversation list, making the badge a phantom.
func TestUnreadCountIgnoresThreadsOutsideDisplayList(t *testing.T) {
	d := &Daemon{convs: make(map[string]wire.Conversation)}
	for i := 0; i < convListLimit+5; i++ {
		id := fmt.Sprintf("conv-%d", i)
		d.convs[id] = wire.Conversation{ID: id, Timestamp: int64(convListLimit - i)}
	}
	const oldID = "old-unread"
	d.convs[oldID] = wire.Conversation{ID: oldID, Timestamp: 1, Unread: true}
	d.reorderLocked()

	if got := d.unreadCountLocked(); got != 0 {
		t.Errorf("badge = %d, want 0: the only unread thread is outside the %d shown", got, convListLimit)
	}
	for _, c := range d.listLocked() {
		if c.ID == oldID {
			t.Fatal("the unread thread outside the display list should not be served to the panel")
		}
	}
}

func TestUnreadCountIncludesVisibleThreads(t *testing.T) {
	d := &Daemon{convs: make(map[string]wire.Conversation)}
	for i := 0; i < convListLimit+5; i++ {
		id := fmt.Sprintf("conv-%d", i)
		d.convs[id] = wire.Conversation{ID: id, Timestamp: int64(convListLimit - i)}
	}
	// Pinned threads are served regardless of age; unread ones must still count.
	d.convs["pinned-unread"] = wire.Conversation{ID: "pinned-unread", Timestamp: 1, Pinned: true, Unread: true}
	d.convs["recent-unread"] = wire.Conversation{ID: "recent-unread", Timestamp: convListLimit + 10, Unread: true}
	d.reorderLocked()

	if got := d.unreadCountLocked(); got != 2 {
		t.Errorf("badge = %d, want 2: only the two unread threads in the display list count", got)
	}
	list := d.listLocked()
	if list[0].ID != "pinned-unread" {
		t.Errorf("first displayed thread = %q, want pinned-unread", list[0].ID)
	}
}

package tests

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/thescaffold/gox-packages/libs/core/ws"
)

// Someone who loses access to a room stops hearing it, on every node, while
// the others stay (Recheck).
func TestWsRecheck_DropsWhoMayNoLongerBeThere(t *testing.T) {
	var mu sync.Mutex
	barred := map[string]bool{}
	bus := ws.NewMemoryAdapter()
	hub := func() *ws.WsService {
		return secureHub(t, func(c *ws.Config) {
			c.Adapter = bus
			c.Presence = true
			c.AuthorizeJoin = func(c *ws.Client, _, _ string) error {
				mu.Lock()
				defer mu.Unlock()
				if barred[c.Subject()] {
					return ws.ClientError("not a member")
				}
				return nil
			}
		})
	}
	h1, h2 := hub(), hub()
	url1, url2 := serve(t, h1), serve(t, h2)
	ann, ben, cat := dial(t, url1, nil), dial(t, url1, nil), dial(t, url2, nil)
	join(t, ann, "chat", "r", "ann@w")
	join(t, ben, "chat", "r", "ben@w")
	join(t, cat, "chat", "r", "cat@w")

	h1.Recheck("chat", "r") // nobody lost access: nobody leaves
	if n := h1.RoomSize("chat", "r"); n != 2 {
		t.Fatalf("room has %d connections, want 2", n)
	}

	mu.Lock()
	barred["ben"], barred["cat"] = true, true
	mu.Unlock()
	h1.Recheck("chat", "r")
	if n := h1.RoomSize("chat", "r"); n != 1 {
		t.Fatalf("this node: %d connections after the recheck, want 1", n)
	}
	wsWait(t, func() bool { return h2.RoomSize("chat", "r") == 0 })
	await(t, ben, "left", "")
	await(t, cat, "left", "")

	_ = h1.Emit("chat", "r", "message", map[string]string{"body": "for ann"})
	if f := await(t, ann, "event", "message"); !strings.Contains(f["payload"].(map[string]any)["body"].(string), "ann") {
		t.Fatalf("ann got %v", f)
	}
	quiet(t, ben, "event", 200*time.Millisecond)
	quiet(t, cat, "event", 200*time.Millisecond)
}

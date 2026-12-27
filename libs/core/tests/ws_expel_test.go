package tests

import (
	"testing"
	"time"

	"github.com/thescaffold/gox-packages/libs/core/ws"
)

func TestWsExpel_TakesOnePersonOutOfOneRoomOnEveryNode(t *testing.T) {
	bus := ws.NewMemoryAdapter()
	mk := func() *ws.WsService {
		return secureHub(t, func(c *ws.Config) { c.Adapter, c.Presence = bus, true })
	}
	nodeA, nodeB := mk(), mk()
	urlA, urlB := serve(t, nodeA), serve(t, nodeB)
	ada, bob, bobToo := dial(t, urlA, nil), dial(t, urlA, nil), dial(t, urlB, nil)
	join(t, ada, "chat", "A/general", "ada@A")
	join(t, bob, "chat", "A/general", "bob@A")
	join(t, bob, "chat", "A/other", "")
	join(t, bobToo, "chat", "A/general", "bob@A")
	wsWait(t, func() bool { return len(nodeA.Presence("chat", "A/general")) == 3 })

	if err := nodeA.Expel("chat", "A/general", "bob"); err != nil {
		t.Fatal(err)
	}
	if f := await(t, bob, "left", ""); f.str("room") != "A/general" {
		t.Fatalf("left %v", f)
	}
	if f := await(t, bobToo, "left", ""); f.str("room") != "A/general" {
		t.Fatalf("left %v", f)
	}
	wsWait(t, func() bool { return len(nodeA.Presence("chat", "A/general")) == 1 })

	// The others and the other rooms are as they were, and the connection still works.
	_ = nodeA.Emit("chat", "A/general", "secret", frame{"n": 1})
	await(t, ada, "event", "secret")
	_ = nodeA.Emit("chat", "A/other", "hello", nil)
	if f := await(t, bob, "event", ""); f.str("event") != "hello" {
		t.Fatalf("bob heard %v", f)
	}
	quiet(t, bobToo, "event", 100*time.Millisecond)

	// Nobody and nowhere: nothing happens.
	if nodeA.Expel("chat", "", "ada") != nil || nodeA.Expel("chat", "A/general", "") != nil || nodeA.RoomSize("chat", "A/general") != 1 {
		t.Fatal("somebody else was put out")
	}
}

package tests

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/thescaffold/gox-packages/libs/core/module"
	"github.com/thescaffold/gox-packages/libs/core/ws"
)

// hubOf is the WebSocket hub a core module declares.
func hubOf(t *testing.T, cfg module.CoreConfig) *ws.WsService {
	t.Helper()
	for _, d := range module.New(cfg).Declarations() {
		if h, ok := d.(*ws.WsService); ok {
			return h
		}
	}
	t.Fatal("the core module declares no WebSocket hub")
	return nil
}

func dialHub(t *testing.T, h *ws.WsService) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(h.HandleHTTP))
	t.Cleanup(srv.Close)
	return websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/ws", nil)
}

// W1: with no authenticator the declared hub takes no connections.
func TestCoreWSHubIsClosedByDefault(t *testing.T) {
	_, res, err := dialHub(t, hubOf(t, module.CoreConfig{}))
	if err == nil || res == nil || res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("an unauthenticated hub accepted a connection: %v %v", err, res)
	}
	if err := ws.Closed().Emit("ns", "room", "x", nil); err != nil {
		t.Fatalf("a closed hub must still Emit (to nobody): %v", err)
	}
}

func TestCoreWSHubOpensOnlyWhenAsked(t *testing.T) {
	c, _, err := dialHub(t, hubOf(t, module.CoreConfig{WSAllowAnonymous: true}))
	if err != nil {
		t.Fatalf("WSAllowAnonymous: %v", err)
	}
	c.Close()
}

// With AuthorizeWS and AuthorizeWSJoin, rooms are checked.
func TestCoreWSHubChecksRooms(t *testing.T) {
	h := hubOf(t, module.CoreConfig{
		AuthorizeWS: func(tok string) (map[string]any, error) {
			if tok != "good" {
				return nil, errors.New("bad token")
			}
			return map[string]any{"sub": "u1", "ws": "w1"}, nil
		},
		AuthorizeWSJoin: func(c *ws.Client, ns, room string) error {
			if room != "w1" {
				return errors.New("not your workspace")
			}
			return nil
		},
	})
	c, _, err := dialHub(t, h)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	if err := c.WriteJSON(map[string]any{"action": "join", "namespace": "apps", "room": "w2", "token": "good", "id": "1"}); err != nil {
		t.Fatal(err)
	}
	var f map[string]any
	if err := c.ReadJSON(&f); err != nil || f["type"] != "error" {
		t.Fatalf("joined another workspace's room: %v %v", f, err)
	}
	if err := c.WriteJSON(map[string]any{"action": "join", "namespace": "apps", "room": "w1", "token": "good", "id": "2"}); err != nil {
		t.Fatal(err)
	}
	if err := c.ReadJSON(&f); err != nil || f["type"] == "error" {
		t.Fatalf("own room refused: %v %v", f, err)
	}
}

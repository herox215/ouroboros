package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"ouroboros/internal/discovery"
	"ouroboros/internal/identity"
)

// find_peer needs a topic, or a peer and a message; with a topic it orders
// matching peers first, and with a peer and message it forwards to ask_peer.
func TestFindPeerNeedsArguments(t *testing.T) {
	tool := findPeer(nil, func() string { return "" })
	_, err := tool.Run(context.Background(), json.RawMessage(`{}`))
	if err == nil || !strings.Contains(err.Error(), "needs") {
		t.Fatalf("err %v", err)
	}

	luna := serveNode(t, "luna")
	mira := discovery.Node{ID: "mira-id", Name: "mira", Model: "gpt-mira", PublicKey: identity.Generate().Public(), Host: "127.0.0.1", Port: 1}
	s := newSelf(t, mira, luna.Node)
	s.connect(t, luna)
	find := s.tools()[toolFindPeer]

	got, err := find.Run(context.Background(), json.RawMessage(`{"topic":"WAY"}`))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(got, "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "luna ") || !strings.HasPrefix(lines[1], "mira ") {
		t.Fatalf("topic ordering: %q", got)
	}

	got, err = find.Run(context.Background(), json.RawMessage(`{"peer":"luna","message":"where?"}`))
	if err != nil || got != "luna: where?" {
		t.Fatalf("ask via find_peer: %q, %v", got, err)
	}

	s.found.err = errTest
	if _, err := find.Run(context.Background(), json.RawMessage(`{"topic":"way"}`)); !errors.Is(err, errTest) {
		t.Fatalf("failing list via find_peer: %v", err)
	}
}

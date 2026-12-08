package session

import (
	"context"
	"testing"

	"ouroboros/internal/assistant"
)

// The Services of the profiles of a node share its process: an answer of one
// keeps it running for all, and a release of one stops it once none answers.
func TestShare(t *testing.T) {
	entered, finish := make(chan struct{}, 1), make(chan struct{})
	other := service(t, &fakeAgent{run: func(ctx context.Context, _ string, _ func(assistant.Step), _ func(string)) (string, error) {
		entered <- struct{}{}
		<-finish
		return "done", nil
	}})
	requester := service(t, &fakeAgent{})
	Share(requester, other)
	stops := make(chan struct{}, 1)
	other.Attach(func() { stops <- struct{}{} })

	// A release waits for the answer of the other profile.
	ctx := context.Background()
	other.Ask(ctx, "other", "work")
	<-entered
	if requester.Releases() {
		t.Fatal("a release of one profile stops the answer of another")
	}
	close(finish)
	awaitStop(t, stops)
}

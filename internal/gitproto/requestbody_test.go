package gitproto

import (
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

// blockingCloser is a closeStdin that blocks once called until release is
// closed, reporting the call on entered. It holds a body copy between ending
// and publishing its result, which a goroutine descheduled there does too.
type blockingCloser struct {
	entered, release chan struct{}
}

func newBlockingCloser() *blockingCloser {
	return &blockingCloser{entered: make(chan struct{}), release: make(chan struct{})}
}

func (c *blockingCloser) close() error {
	close(c.entered)
	<-c.release
	return nil
}

// waitAsync runs Close's wait for a copy that stop did not find stalled and
// reports its result on the returned channel.
func waitAsync(b *requestBody) <-chan error {
	done := make(chan error, 1)
	go func() { done <- b.wait() }()
	return done
}

// A copy that met a body error but has not published it yet is not stalled:
// Close must wait for its result instead of reporting a clean close.
func TestRequestBodyKeepsErrorNotYetPublished(t *testing.T) {
	errSource := errors.New("source fetch failed")
	closer := newBlockingCloser()
	b := startRequestBody(io.Discard, closer.close, iotest.ErrReader(errSource))
	<-closer.entered // the copy has met the error and not published it

	if b.stop() {
		t.Fatal("stop found a copy that has met its error stalled")
	}
	done := waitAsync(b)
	select {
	case err := <-done:
		t.Fatalf("Close's copy result %v before the copy published its error", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(closer.release)
	if err := <-done; !errors.Is(err, errSource) {
		t.Fatalf("copy result = %v, want %v", err, errSource)
	}
}

// A copy blocked inside a body read is stalled: Close must not wait for it.
// The copy still publishes once the body ends.
func TestRequestBodyLeavesStalledReadPending(t *testing.T) {
	body := &gatedBody{r: strings.NewReader("request"), release: make(chan struct{}), gated: make(chan struct{})}
	gated := body.gated
	b := startRequestBody(io.Discard, func() error { return nil }, body)
	<-gated

	if !b.stop() {
		close(body.release)
		t.Fatal("stop did not find a copy blocked reading the body stalled")
	}
	close(body.release)
	select {
	case err := <-b.result:
		if err != nil {
			t.Fatalf("copy result = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("copy did not finish once its body ended")
	}
}

// gatedWriter blocks each Write until release is closed, reporting the first
// on entered.
type gatedWriter struct {
	entered, release chan struct{}
	once             bool
}

func (w *gatedWriter) Write(p []byte) (int, error) {
	if !w.once {
		w.once = true
		close(w.entered)
	}
	<-w.release
	return len(p), nil
}

// A copy that stop finds between reads is not stalled, so Close waits for it.
// It must then stop before reading the body again, since that read may never
// return.
func TestRequestBodyStopsBeforeNextRead(t *testing.T) {
	w := &gatedWriter{entered: make(chan struct{}), release: make(chan struct{})}
	// After "request" the body stalls for good.
	body := &gatedBody{r: strings.NewReader("request"), release: make(chan struct{})}
	defer close(body.release)
	b := startRequestBody(w, func() error { return nil }, body)
	<-w.entered // the copy is writing, not reading

	if b.stop() {
		t.Fatal("stop found a copy that is writing stalled")
	}
	done := waitAsync(b)
	close(w.release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("copy result = %v, want nil for a torn-down request", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the copy read the body again after stop")
	}
}

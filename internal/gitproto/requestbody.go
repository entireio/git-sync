package gitproto

import (
	"errors"
	"io"
	"os"
	"sync"
)

// errRequestTornDown ends a body copy that would start another body read
// after its stream's Close has begun tearing the RPC down.
var errRequestTornDown = errors.New("request torn down")

// requestBody copies an RPC's request body into a child process's stdin
// (the remote helper's or ssh's) and closes stdin once the body ends, which
// ends the request. The stream's Close closes stdin as well, to end the
// request early, and then needs the copy's result without waiting on a body
// read that may never return: a relayed pack comes from a source fetch,
// which its owner closes only after Close returns.
//
// So the copy records, under mu, when it is inside a body read. Close calls
// stop before it closes stdin. A copy inside a read then is stalled, and
// Close leaves it to finish when the body ends or is closed, as net/http
// leaves a request body's writer. Any other copy finishes promptly: a write
// fails once stdin is closed, and the next read returns errRequestTornDown
// without reading the body. Close waits for that copy's result, so an error
// it already met, before or after the copy published it, is never lost.
type requestBody struct {
	stdin      io.Writer
	closeStdin func() error
	body       io.Reader
	result     chan error // the copy's one result; buffered

	mu      sync.Mutex
	closing bool // stop was called: the copy reads no more
	reading bool // the copy is inside body.Read
}

// startRequestBody starts copying body into stdin. closeStdin must close
// stdin once however often it is called, since the copy and Close both call
// it.
func startRequestBody(stdin io.Writer, closeStdin func() error, body io.Reader) *requestBody {
	b := &requestBody{stdin: stdin, closeStdin: closeStdin, body: body, result: make(chan error, 1)}
	go b.copy()
	return b
}

func (b *requestBody) copy() {
	_, err := io.Copy(b.stdin, readerFunc(b.read))
	if b.tornDown(err) {
		// Close ended the request: the consumer is done with the response,
		// and the unsent rest of the body is not an error.
		err = nil
	}
	if closeErr := b.closeStdin(); err == nil {
		err = closeErr
	}
	b.result <- err
}

func (b *requestBody) read(p []byte) (int, error) {
	b.mu.Lock()
	if b.closing {
		b.mu.Unlock()
		return 0, errRequestTornDown
	}
	b.reading = true
	b.mu.Unlock()

	n, err := b.body.Read(p)

	b.mu.Lock()
	b.reading = false
	b.mu.Unlock()
	return n, err //nolint:wrapcheck // io.Reader contract requires forwarding EOF and body errors as-is
}

// tornDown reports whether the copy ended on Close's teardown: it stopped
// before a read, or a write found stdin closed after stop. The copy closes
// stdin only once the copy ends, so before that only Close closes it.
func (b *requestBody) tornDown(err error) bool {
	if errors.Is(err, errRequestTornDown) {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closing && errors.Is(err, os.ErrClosed)
}

// stop tells the copy that Close is tearing the RPC down and reports whether
// the copy is stalled inside a body read. Close calls it before closing
// stdin, then calls wait only if the copy was not stalled.
func (b *requestBody) stop() (stalled bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closing = true
	return b.reading
}

// wait returns the copy's result. It blocks until the copy publishes it, which
// a copy that stop did not find stalled does promptly once stdin is closed.
func (b *requestBody) wait() error {
	return <-b.result
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

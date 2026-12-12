package provider

import (
	"errors"
	"io"
	"sync"
)

// ReleaseReadCloser closes the upstream body before returning its lease or
// canceling its context. All Close callers observe the same result.
type ReleaseReadCloser struct {
	io.ReadCloser
	once    sync.Once
	release func()
	err     error
}

func NewReleaseReadCloser(body io.ReadCloser, release func()) *ReleaseReadCloser {
	return &ReleaseReadCloser{ReadCloser: body, release: release}
}

func (b *ReleaseReadCloser) Close() error {
	b.once.Do(func() {
		b.err = b.ReadCloser.Close()
		if b.release != nil {
			b.release()
			b.release = nil
		}
	})
	return b.err
}

// NewCompletionReadCloser reports whether a streamed body reached EOF before
// it was closed. Callers can record success only after a complete transfer,
// while still observing transport and close errors exactly once.
func NewCompletionReadCloser(body io.ReadCloser, onFinished func(error, bool)) io.ReadCloser {
	return &completionReadCloser{ReadCloser: body, onFinished: onFinished}
}

type completionReadCloser struct {
	io.ReadCloser
	onFinished func(error, bool)
	once       sync.Once
	mu         sync.Mutex
	closeErr   error
	closed     bool
	readErr    error
	complete   bool
}

func (c *completionReadCloser) Read(buffer []byte) (int, error) {
	read, err := c.ReadCloser.Read(buffer)
	if err != nil {
		c.mu.Lock()
		if !c.closed && c.readErr == nil && !c.complete {
			if errors.Is(err, io.EOF) {
				c.complete = true
			} else {
				c.readErr = err
			}
		}
		c.mu.Unlock()
	}
	return read, err
}

func (c *completionReadCloser) Close() error {
	c.once.Do(func() {
		// Never hold the state lock across a blocking read or close. Closing
		// the source can itself release a pending read with EOF.
		c.mu.Lock()
		c.closed = true
		feedbackErr, complete := c.readErr, c.complete
		c.mu.Unlock()
		c.closeErr = c.ReadCloser.Close()
		if feedbackErr == nil {
			feedbackErr = c.closeErr
		}
		if c.onFinished != nil {
			c.onFinished(feedbackErr, complete)
		}
	})
	return c.closeErr
}

// StreamPipeReadCloser is the read side of a pipe fed by a goroutine copying
// from source. Close also closes source, so a copier blocked in source.Read
// returns instead of holding the upstream until its next event.
type StreamPipeReadCloser struct {
	*io.PipeReader
	source    io.ReadCloser
	closeOnce sync.Once
	closeErr  error
}

func NewStreamPipeReadCloser(reader *io.PipeReader, source io.ReadCloser) *StreamPipeReadCloser {
	return &StreamPipeReadCloser{PipeReader: reader, source: source}
}

func (r *StreamPipeReadCloser) Close() error {
	readerErr := r.PipeReader.Close()
	sourceErr := r.CloseSource()
	if readerErr != nil {
		return readerErr
	}
	return sourceErr
}

// CloseSource closes source once. Copiers defer it instead of source.Close so
// their close never races the downstream Close.
func (r *StreamPipeReadCloser) CloseSource() error {
	r.closeOnce.Do(func() {
		r.closeErr = r.source.Close()
	})
	return r.closeErr
}

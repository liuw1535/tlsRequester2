package stream

import (
	"context"
	"errors"
	"io"
	"time"

	"tlsrequester/pkg/requester"
)

var ErrIdleTimeout = errors.New("stream idle timeout")

func ReadChunks(ctx context.Context, body io.ReadCloser, chunkSize int, idleTimeout time.Duration, handle func([]byte) error) (int64, error) {
	if chunkSize <= 0 {
		chunkSize = requester.DefaultReadChunkBytes
	}
	type chunk struct {
		data []byte
		err  error
	}
	chunks := make(chan chunk, 1)
	go func() {
		defer close(chunks)
		buf := make([]byte, chunkSize)
		for {
			n, err := body.Read(buf)
			if n > 0 {
				copied := make([]byte, n)
				copy(copied, buf[:n])
				select {
				case chunks <- chunk{data: copied}:
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				select {
				case chunks <- chunk{err: err}:
				case <-ctx.Done():
				}
				return
			}
		}
	}()
	var timer *time.Timer
	var timerC <-chan time.Time
	resetTimer := func() {
		if idleTimeout <= 0 {
			return
		}
		if timer == nil {
			timer = time.NewTimer(idleTimeout)
		} else {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(idleTimeout)
		}
		timerC = timer.C
	}
	stopTimer := func() {
		if timer == nil {
			return
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timerC = nil
	}
	defer stopTimer()
	resetTimer()
	var total int64
	for {
		select {
		case <-ctx.Done():
			_ = body.Close()
			return total, ctx.Err()
		case <-timerC:
			_ = body.Close()
			return total, ErrIdleTimeout
		case c, ok := <-chunks:
			if !ok {
				return total, nil
			}
			stopTimer()
			if len(c.data) > 0 {
				if err := handle(c.data); err != nil {
					_ = body.Close()
					return total, err
				}
				total += int64(len(c.data))
			}
			if c.err != nil {
				if errors.Is(c.err, io.EOF) {
					return total, nil
				}
				return total, c.err
			}
			resetTimer()
		}
	}
}

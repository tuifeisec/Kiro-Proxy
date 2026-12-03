package proxy

import (
	"errors"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

var errUpstreamReadIdleTimeout = errors.New("upstream response read idle timeout")

type upstreamReadIdleTimeoutBody struct {
	source    io.ReadCloser
	timeout   time.Duration
	closeOnce sync.Once
	readMu    sync.Mutex
	timerMu   sync.Mutex
	timer     *time.Timer
	timerDone chan struct{}
	finished  bool
	timedOut  atomic.Bool
}

func wrapUpstreamReadIdleTimeout(resp *http.Response, timeout time.Duration) {
	if resp == nil || resp.Body == nil || timeout <= 0 {
		return
	}
	resp.Body = &upstreamReadIdleTimeoutBody{source: resp.Body, timeout: timeout}
}

func (b *upstreamReadIdleTimeoutBody) Read(p []byte) (int, error) {
	b.readMu.Lock()
	defer b.readMu.Unlock()
	if b.timedOut.Load() {
		return 0, errUpstreamReadIdleTimeout
	}
	b.timerMu.Lock()
	b.finished = false
	if b.timer == nil {
		b.timerDone = make(chan struct{}, 1)
		b.timer = time.AfterFunc(b.timeout, b.onTimeout)
	} else {
		b.timer.Reset(b.timeout)
	}
	b.timerMu.Unlock()
	n, err := b.source.Read(p)
	b.timerMu.Lock()
	b.finished = true
	stopped := b.timer.Stop()
	b.timerMu.Unlock()
	if !stopped {
		// A fired callback must publish its result before the timer can be reused.
		<-b.timerDone
	}
	if b.timedOut.Load() {
		return n, errUpstreamReadIdleTimeout
	}
	return n, err
}

func (b *upstreamReadIdleTimeoutBody) onTimeout() {
	b.timerMu.Lock()
	timedOut := !b.finished
	if timedOut {
		b.timedOut.Store(true)
	}
	b.timerMu.Unlock()
	b.timerDone <- struct{}{}
	if timedOut {
		b.closeSource()
	}
}

func (b *upstreamReadIdleTimeoutBody) Close() error {
	return b.closeSource()
}

func (b *upstreamReadIdleTimeoutBody) closeSource() error {
	var err error
	b.closeOnce.Do(func() {
		err = b.source.Close()
	})
	return err
}

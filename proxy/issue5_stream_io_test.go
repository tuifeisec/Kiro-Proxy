package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"
)

type issue5CountingReader struct {
	io.Reader
	reads int
}

func (r *issue5CountingReader) Read(p []byte) (int, error) {
	r.reads++
	return r.Reader.Read(p)
}

func TestIssue5SSEBufferedReads(t *testing.T) {
	const delta = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n"
	wire := strings.Repeat(delta, 1000)
	source := &issue5CountingReader{Reader: strings.NewReader(wire)}
	body := newKiroRawContextUsage(&http.Response{Body: io.NopCloser(source)}, 1000, "text/event-stream", func([]byte) {})
	got, err := io.ReadAll(body)
	if err != nil || string(got) != wire {
		t.Fatalf("wire changed: %v", err)
	}
	if source.reads > 5 {
		t.Fatalf("underlying reads = %d for %d bytes, want <= 5", source.reads, len(wire))
	}
}

func TestIssue5SSEFirstDeltaDoesNotWaitForBufferedPartialLine(t *testing.T) {
	for _, ending := range []string{"\n", "\r", "\r\n"} {
		t.Run(escapeIssue5Ending(ending), func(t *testing.T) {
			first := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}" + ending
			reader, writer := io.Pipe()
			defer reader.Close()
			defer writer.Close()
			go func() { _, _ = io.WriteString(writer, first+ending+"data: partial") }()
			body := newKiroRawContextUsage(&http.Response{Body: reader}, 1000, "text/event-stream", func([]byte) {})
			result := make(chan string, 1)
			go func() { buf := make([]byte, 4096); n, _ := body.Read(buf); result <- string(buf[:n]) }()
			select {
			case got := <-result:
				if !strings.HasPrefix(got, first) {
					t.Fatalf("first read = %q", got)
				}
			case <-time.After(time.Second):
				t.Fatal("first delta waited for a later partial line")
			}
		})
	}
}

func escapeIssue5Ending(s string) string {
	return strings.NewReplacer("\r", "CR", "\n", "LF").Replace(s)
}

func TestIssue5SSESplitFramingAndMultiline(t *testing.T) {
	for _, ending := range []string{"\n", "\r", "\r\n"} {
		t.Run(escapeIssue5Ending(ending), func(t *testing.T) {
			wire := strings.Join([]string{"data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}", "", "event: response.completed", "data: {\"type\":\"response.completed\",", ": comment", "data: \"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":12,\"output_tokens\":3}}}", "", ""}, ending)
			var observed strings.Builder
			body := newKiroRawContextUsage(&http.Response{Body: io.NopCloser(iotest.OneByteReader(strings.NewReader(wire)))}, 1000, "text/event-stream", func(p []byte) { _, _ = observed.Write(p) })
			got, err := io.ReadAll(body)
			if err != nil || observed.String() != wire || !strings.Contains(string(got), `"kiro:context_usage_percentage":1.5`) || !strings.Contains(string(got), ending+": comment"+ending) {
				t.Fatalf("got=%q observed=%q err=%v", got, observed.String(), err)
			}
		})
	}
}

func TestIssue5IdleTimerAllocation(t *testing.T) {
	const reads = 1000
	allocs := testing.AllocsPerRun(3, func() {
		body := &upstreamReadIdleTimeoutBody{source: io.NopCloser(strings.NewReader(strings.Repeat("x", reads))), timeout: time.Minute}
		var p [1]byte
		for i := 0; i < reads; i++ {
			_, _ = body.Read(p[:])
		}
		_ = body.Close()
	})
	if allocs > 20 {
		t.Fatalf("allocations per %d reads = %.0f, want <= 20", reads, allocs)
	}
}

func TestIssue5IdleTimerPreviousReadCannotCloseNext(t *testing.T) {
	reader, writer := io.Pipe()
	defer writer.Close()
	body := &upstreamReadIdleTimeoutBody{source: reader, timeout: 100 * time.Millisecond}
	defer body.Close()
	go func() { _, _ = writer.Write([]byte("a")) }()
	var p [1]byte
	if n, err := body.Read(p[:]); n != 1 || err != nil {
		t.Fatalf("first read: %d %v", n, err)
	}
	time.Sleep(60 * time.Millisecond)
	go func() { time.Sleep(60 * time.Millisecond); _, _ = writer.Write([]byte("b")) }()
	if n, err := body.Read(p[:]); n != 1 || err != nil || p[0] != 'b' {
		t.Fatalf("second read: %d %q %v", n, p[:n], err)
	}
}

func TestIssue5IdleTimerWaitsForStartedCallbackBeforeReuse(t *testing.T) {
	reader, writer := io.Pipe()
	defer writer.Close()
	body := &upstreamReadIdleTimeoutBody{source: reader, timeout: 50 * time.Millisecond}
	defer body.Close()
	first := make(chan error, 1)
	go func() { _, err := body.Read(make([]byte, 1)); first <- err }()
	// Wait until Read has installed its timer, then hold the callback until the read returns.
	for {
		body.timerMu.Lock()
		if body.timer != nil {
			break
		}
		body.timerMu.Unlock()
		time.Sleep(time.Millisecond)
	}
	written := make(chan struct{})
	go func() { _, _ = writer.Write([]byte("a")); close(written) }()
	<-written
	time.Sleep(100 * time.Millisecond)
	if body.timer.Stop() {
		body.timerMu.Unlock()
		t.Fatal("timer callback did not start")
	}
	// The source read has already returned; let the queued callback observe that state.
	body.finished = true
	body.timerMu.Unlock()
	select {
	case err := <-first:
		if err != nil {
			t.Fatalf("first read = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("first read waited indefinitely for the callback")
	}
	go func() { _, _ = writer.Write([]byte("b")) }()
	var p [1]byte
	if n, err := body.Read(p[:]); n != 1 || err != nil || p[0] != 'b' {
		t.Fatalf("second read: %d %q %v", n, p[:n], err)
	}
}

func TestIssue5IdleTimerCloseAndTimeout(t *testing.T) {
	for _, closeEarly := range []bool{false, true} {
		reader, writer := io.Pipe()
		body := &upstreamReadIdleTimeoutBody{source: reader, timeout: 20 * time.Millisecond}
		result := make(chan error, 1)
		go func() { _, err := body.Read(make([]byte, 1)); result <- err }()
		if closeEarly {
			_ = body.Close()
		}
		select {
		case err := <-result:
			if closeEarly && !errors.Is(err, io.ErrClosedPipe) {
				t.Errorf("close error = %v", err)
			}
			if !closeEarly && !errors.Is(err, errUpstreamReadIdleTimeout) {
				t.Errorf("timeout error = %v", err)
			}
		case <-time.After(time.Second):
			t.Error("read did not unblock")
		}
		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() { defer wg.Done(); _ = body.Close() }()
		}
		wg.Wait()
		_ = writer.Close()
	}
}

func TestIssue5IdleTimerCancelCloseTimeoutRace(t *testing.T) {
	for i := 0; i < 100; i++ {
		reader, writer := io.Pipe()
		body := &upstreamReadIdleTimeoutBody{source: reader, timeout: time.Millisecond}
		result := make(chan error, 1)
		go func() { _, err := body.Read(make([]byte, 1)); result <- err }()
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); _ = body.Close() }()
		go func() { defer wg.Done(); _ = writer.CloseWithError(context.Canceled) }()
		select {
		case err := <-result:
			if !errors.Is(err, context.Canceled) && !errors.Is(err, io.ErrClosedPipe) && !errors.Is(err, errUpstreamReadIdleTimeout) {
				t.Errorf("unexpected read error: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("concurrent close/cancel left read blocked")
		}
		wg.Wait()
	}
}

type issue5BenchmarkSource struct {
	io.Reader
	reads atomic.Int64
}

func (r *issue5BenchmarkSource) Read(p []byte) (int, error) { r.reads.Add(1); return r.Reader.Read(p) }
func (*issue5BenchmarkSource) Close() error                 { return nil }

func BenchmarkIssue5SSEIOThousandFrames(b *testing.B) {
	const delta = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"line\\ncode\"}\n\n"
	wire := strings.Repeat(delta, 1000)
	var reads int64
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		source := &issue5BenchmarkSource{Reader: strings.NewReader(wire)}
		timed := &upstreamReadIdleTimeoutBody{source: source, timeout: time.Minute}
		body := newKiroRawContextUsage(&http.Response{Body: timed}, 1000, "text/event-stream", func([]byte) {})
		if _, err := io.Copy(io.Discard, body); err != nil {
			b.Fatal(err)
		}
		_ = timed.Close()
		reads += source.reads.Load()
	}
	b.ReportMetric(float64(reads)/float64(b.N), "reads/1000frames")
}

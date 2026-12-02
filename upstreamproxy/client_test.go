package upstreamproxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"sync/atomic"
	"testing"
	"time"
)

type failNextHTTP1Write struct {
	net.Conn
	fail atomic.Bool
}

func (c *failNextHTTP1Write) Write(data []byte) (int, error) {
	if c.fail.Swap(false) {
		return 0, io.ErrClosedPipe
	}
	return c.Conn.Write(data)
}

func TestTransportCanRetryZeroByteWriteOnReusedHTTP1(t *testing.T) {
	for _, useFallback := range []bool{false, true} {
		var posts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				posts.Add(1)
				data, err := io.ReadAll(r.Body)
				if err != nil || string(data) != "payload" {
					t.Errorf("body=%q err=%v", data, err)
				}
			}
			w.WriteHeader(http.StatusNoContent)
		}))
		client, err := NewClient("", 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		pool := client.Transport.(*protocolFallbackTransport)
		transport := pool.primary.(*http.Transport)
		if useFallback {
			transport = pool.fallback.(*http.Transport)
			pool.http1UntilByUpstream = map[string]time.Time{server.URL: time.Now().Add(time.Minute)}
		}
		dial := transport.DialContext
		var firstConn atomic.Pointer[failNextHTTP1Write]
		transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dial(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			wrapped := &failNextHTTP1Write{Conn: conn}
			firstConn.CompareAndSwap(nil, wrapped)
			return wrapped, nil
		}
		resp, err := client.Get(server.URL)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		firstConn.Load().fail.Store(true)
		req, err := http.NewRequest(http.MethodPost, server.URL+"/responses", bytes.NewBufferString("payload"))
		if err != nil {
			t.Fatal(err)
		}
		req = req.WithContext(WithReplayGuard(req.Context(), func() bool { return true }))
		resp, err = client.Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		client.CloseIdleConnections()
		server.Close()
		if err != nil || posts.Load() != 1 || firstConn.Load().fail.Load() {
			t.Errorf("reused HTTP/1.1 (fallback=%v): expected one POST after a zero-byte write, posts=%d err=%v", useFallback, posts.Load(), err)
		}
	}
}

type readErrorBody struct {
	err error
}

func (b *readErrorBody) Read([]byte) (int, error) { return 0, b.err }
func (b *readErrorBody) Close() error             { return nil }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestHandshakeFallbackReplaysBody(t *testing.T) {
	wantUserAgent := "OpenAI/Go 3.56.0"
	primaryCalls := 0
	fallbackCalls := 0
	transport := &protocolFallbackTransport{
		primary: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			primaryCalls++
			if req.GetBody == nil {
				t.Error("guarded primary transport cannot reset a pre-write request body")
			}
			if got := req.UserAgent(); got != wantUserAgent {
				t.Errorf("primary User-Agent = %q, want %q", got, wantUserAgent)
			}
			return nil, errors.New("net/http: TLS handshake timeout")
		}),
		fallback: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			fallbackCalls++
			if req.GetBody == nil {
				t.Error("guarded fallback transport cannot reset a pre-write request body")
			}
			if got := req.UserAgent(); got != wantUserAgent {
				t.Errorf("fallback User-Agent = %q, want %q", got, wantUserAgent)
			}
			body, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			if string(body) != "payload" {
				return nil, errors.New("fallback body was not replayed")
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(nil))}, nil
		}),
	}

	req, err := http.NewRequest(http.MethodPost, "https://example.test/v1/responses", bytes.NewBufferString("payload"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("User-Agent", wantUserAgent)
	req = req.WithContext(WithReplayGuard(req.Context(), func() bool { return true }))
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if primaryCalls != 1 || fallbackCalls != 1 {
		t.Fatalf("calls = primary %d, fallback %d; want 1/1", primaryCalls, fallbackCalls)
	}
}

func TestHandshakeFallbackIgnoresOtherErrors(t *testing.T) {
	fallbackCalls := 0
	wantErr := errors.New("dial failed")
	transport := &protocolFallbackTransport{
		primary: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, wantErr
		}),
		fallback: roundTripFunc(func(*http.Request) (*http.Response, error) {
			fallbackCalls++
			return nil, nil
		}),
	}

	req, err := http.NewRequest(http.MethodPost, "https://example.test/v1/responses", bytes.NewBufferString("payload"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = transport.RoundTrip(req)
	if !errors.Is(err, wantErr) {
		t.Fatalf("error = %v; want %v", err, wantErr)
	}
	if fallbackCalls != 0 {
		t.Fatalf("fallback calls = %d; want 0", fallbackCalls)
	}
}

func TestHTTP2BodyFailureUsesHTTP1ForNextRequest(t *testing.T) {
	primaryCalls := 0
	fallbackCalls := 0
	transport := &protocolFallbackTransport{
		primary: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			primaryCalls++
			return &http.Response{
				StatusCode: http.StatusOK,
				ProtoMajor: 2,
				Body:       &readErrorBody{err: errors.New("http2: response body closed")},
				Request:    req,
			}, nil
		}),
		fallback: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			fallbackCalls++
			return &http.Response{StatusCode: http.StatusOK, ProtoMajor: 1, Body: http.NoBody, Request: req}, nil
		}),
	}

	first, err := http.NewRequest(http.MethodPost, "https://example.test/v1/responses", bytes.NewBufferString("payload"))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := transport.RoundTrip(first)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(resp.Body); !IsHTTP2Failure(err) {
		t.Fatalf("body error = %v, want HTTP/2 failure", err)
	}

	second, err := http.NewRequest(http.MethodPost, "https://example.test/v1/responses", bytes.NewBufferString("payload"))
	if err != nil {
		t.Fatal(err)
	}
	resp, err = transport.RoundTrip(second)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if primaryCalls != 1 || fallbackCalls != 1 {
		t.Fatalf("calls = primary %d, fallback %d; want 1/1", primaryCalls, fallbackCalls)
	}
}

func TestHTTP2RoundTripFailureReplaysOnHTTP1(t *testing.T) {
	wantUserAgent := "OpenAI/Go 3.56.0"
	primaryCalls := 0
	fallbackCalls := 0
	transport := &protocolFallbackTransport{
		primary: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			primaryCalls++
			if got := req.UserAgent(); got != wantUserAgent {
				t.Errorf("primary User-Agent = %q, want %q", got, wantUserAgent)
			}
			return nil, errors.New("http2: client connection lost")
		}),
		fallback: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			fallbackCalls++
			if got := req.UserAgent(); got != wantUserAgent {
				t.Errorf("fallback User-Agent = %q, want %q", got, wantUserAgent)
			}
			body, err := io.ReadAll(req.Body)
			if err != nil || string(body) != "payload" {
				return nil, errors.New("fallback request body mismatch")
			}
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: req}, nil
		}),
	}
	req, err := http.NewRequest(http.MethodPost, "https://example.test/v1/responses", bytes.NewBufferString("payload"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("User-Agent", wantUserAgent)
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if primaryCalls != 1 || fallbackCalls != 1 {
		t.Fatalf("calls = primary %d, fallback %d; want 1/1", primaryCalls, fallbackCalls)
	}
}

func TestStreamingTransportHasLongHeaderTimeoutAndHTTP2Keepalive(t *testing.T) {
	transport := newTransport(nil, true)
	if transport.ResponseHeaderTimeout <= time.Minute {
		t.Fatalf("response header timeout = %v, want more than one minute", transport.ResponseHeaderTimeout)
	}
	if transport.HTTP2 == nil || transport.HTTP2.SendPingTimeout <= 0 || transport.HTTP2.PingTimeout <= 0 {
		t.Fatalf("HTTP/2 keepalive is not configured: %+v", transport.HTTP2)
	}
	fallback := newTransport(nil, false)
	if fallback.Protocols == nil || !fallback.Protocols.HTTP1() || fallback.Protocols.HTTP2() {
		t.Fatalf("fallback protocols = %v, want HTTP/1 only", fallback.Protocols)
	}
}

func TestTransportRetiresIdleConnectionsWithinGatewayWindow(t *testing.T) {
	for _, http2 := range []bool{false, true} {
		transport := newTransport(nil, http2)
		if timeout := transport.IdleConnTimeout; timeout <= 0 || timeout > 45*time.Second {
			t.Fatalf("HTTP/2 enabled=%v: idle timeout=%v, want at most 45s", http2, timeout)
		}
	}
}

func TestTransportDoesNotReplayWrittenResponsesOnHTTP1(t *testing.T) {
	var h2Calls, h1Calls atomic.Int32
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if body, err := io.ReadAll(r.Body); err != nil || string(body) != "payload" {
			t.Errorf("request body = %q, err=%v", body, err)
		}
		if r.ProtoMajor == 2 {
			h2Calls.Add(1)
			panic(http.ErrAbortHandler)
		}
		h1Calls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	upstream.EnableHTTP2 = true
	upstream.StartTLS()
	defer upstream.Close()

	client, err := NewClient("", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()
	transport := client.Transport.(*protocolFallbackTransport)
	tlsConfig := upstream.Client().Transport.(*http.Transport).TLSClientConfig
	transport.primary.(*http.Transport).TLSClientConfig = tlsConfig.Clone()
	transport.fallback.(*http.Transport).TLSClientConfig = tlsConfig.Clone()

	req, err := http.NewRequest(http.MethodPost, upstream.URL+"/v1/responses", bytes.NewBufferString("payload"))
	if err != nil {
		t.Fatal(err)
	}
	var written atomic.Bool
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				written.Store(true)
			}
		},
	}))
	req = req.WithContext(WithReplayGuard(req.Context(), func() bool { return !written.Load() }))
	resp, err := client.Do(req)
	if resp != nil {
		resp.Body.Close()
	}
	if err == nil || !written.Load() || h2Calls.Load() != 1 || h1Calls.Load() != 0 {
		t.Fatalf("wanted one written request and no fallback, got written=%v HTTP/2=%d HTTP/1.1=%d err=%v", written.Load(), h2Calls.Load(), h1Calls.Load(), err)
	}
}

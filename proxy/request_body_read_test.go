package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"kiro-proxy/store"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

type requestBodyResult struct {
	data   []byte
	err    error
	closed bool
}

func (r *requestBodyResult) Read(p []byte) (int, error) {
	n := copy(p, r.data)
	r.data = r.data[n:]
	if len(r.data) == 0 {
		return n, r.err
	}
	return n, nil
}

func (r *requestBodyResult) Close() error { r.closed = true; return nil }

func TestRequestBodyReadBoundaries(t *testing.T) {
	readErr := errors.New("body read failed")
	tests := []struct {
		name     string
		data     string
		declared int64
		readErr  error
		want     string
		wantErr  error
	}{
		{"exact", "12345", 5, io.EOF, "12345", nil},
		{"short declaration", "123456", 3, io.EOF, "123456", errMITMRequestBodyTooLarge},
		{"long declaration", "123", 4 << 20, io.EOF, "123", nil},
		{"unknown", "1234567", -1, io.EOF, "123456", errMITMRequestBodyTooLarge},
		{"error with bytes", "123", 4 << 20, readErr, "123", readErr},
		{"canceled", "123", 4 << 20, context.Canceled, "123", context.Canceled},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			source := &requestBodyResult{data: []byte(tc.data), err: tc.readErr}
			req := httptest.NewRequest(http.MethodPost, "http://example.test", nil)
			req.Body, req.ContentLength = source, tc.declared
			got, err := readAndRestoreMITMRequestBodyWithLimit(req, 5)
			if string(got) != tc.want || !errors.Is(err, tc.wantErr) || !source.closed {
				t.Fatalf("body=%q err=%v closed=%v", got, err, source.closed)
			}
			restored, restoreErr := io.ReadAll(req.Body)
			if restoreErr != nil || !bytes.Equal(restored, got) {
				t.Fatalf("restored=%q err=%v", restored, restoreErr)
			}
		})
	}
}

func TestRequestBodyOptimizedBoundaries(t *testing.T) {
	readErr := errors.New("read failed with data")
	for _, declared := range []int{64 << 10, 256 << 10, 1 << 20, 4 << 20} {
		for _, tc := range []struct {
			name    string
			size    int
			limit   int64
			readErr error
			wantErr error
		}{
			{"short", declared / 16, int64(declared), io.EOF, nil},
			{"exact", declared, int64(declared), io.EOF, nil},
			{"long", declared + 2, int64(declared), io.EOF, errMITMRequestBodyTooLarge},
			{"short declaration", declared * 2, int64(declared * 2), io.EOF, nil},
			{"error with bytes", declared / 16, int64(declared), readErr, readErr},
			{"error at declaration", declared, int64(declared), readErr, readErr},
			{"canceled", declared / 16, int64(declared), context.Canceled, context.Canceled},
		} {
			t.Run(fmt.Sprintf("%d/%s", declared, tc.name), func(t *testing.T) {
				data := bytes.Repeat([]byte("a"), tc.size)
				source := &requestBodyResult{data: data, err: tc.readErr}
				req := &http.Request{Body: source, ContentLength: int64(declared)}
				got, err := readAndRestoreMITMRequestBodyWithLimit(req, tc.limit)
				wantLen := min(tc.size, int(tc.limit)+1)
				if !errors.Is(err, tc.wantErr) || len(got) != wantLen || !bytes.Equal(got, data[:wantLen]) || !source.closed {
					t.Fatalf("len=%d err=%v closed=%v", len(got), err, source.closed)
				}
				restored, restoreErr := io.ReadAll(req.Body)
				if restoreErr != nil || !bytes.Equal(restored, got) {
					t.Fatalf("restore len=%d err=%v", len(restored), restoreErr)
				}
			})
		}
	}
}

func TestRequestBodyFalseLengthCapacity(t *testing.T) {
	got, err := readRequestBody(strings.NewReader("x"), 4<<20, 4<<20)
	if err != nil || string(got) != "x" || cap(got) > 1024 {
		t.Fatalf("body=%q capacity=%d err=%v", got, cap(got), err)
	}
}

func TestLocalCompatRequestBodyErrors(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "proxy.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, tc := range []struct {
		name    string
		size    int
		readErr error
		status  int
	}{
		{"read error", 32 << 10, context.Canceled, http.StatusBadRequest},
		{"too large", localCompatBodyLimit + 1, io.EOF, http.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := &requestBodyResult{data: bytes.Repeat([]byte("x"), tc.size), err: tc.readErr}
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			req.RemoteAddr = "127.0.0.1:1234"
			req.Body, req.ContentLength = source, 1<<20
			w := httptest.NewRecorder()
			(&Server{db: db}).handleLocalOpenAIChat(w, req)
			if w.Code != tc.status || !source.closed {
				t.Fatalf("status=%d closed=%v", w.Code, source.closed)
			}
		})
	}
}

func TestRequestBodyLargeKnownLengthAllocations(t *testing.T) {
	data := bytes.Repeat([]byte("a"), 1<<20)
	allocs := testing.AllocsPerRun(10, func() {
		req := &http.Request{Body: io.NopCloser(bytes.NewReader(data)), ContentLength: int64(len(data))}
		got, err := readAndRestoreMITMRequestBodyWithLimit(req, 2<<20)
		if err != nil || len(got) != len(data) {
			panic("bad body")
		}
	})
	if allocs >= 20 {
		t.Fatalf("large body allocations = %.0f, want below 20", allocs)
	}
}

func TestRequestBodyHelperPreservesLocalCompatLimit(t *testing.T) {
	source := &requestBodyResult{data: []byte(strings.Repeat("x", localCompatBodyLimit+1)), err: io.EOF}
	got, err := readRequestBody(source, int64(localCompatBodyLimit+1), localCompatBodyLimit)
	if err != nil || len(got) != localCompatBodyLimit+1 {
		t.Fatalf("body len=%d err=%v", len(got), err)
	}
}

func BenchmarkRequestBodyRead(b *testing.B) {
	for _, size := range []int{1024, 256 << 10, 1 << 20, 4 << 20} {
		data := bytes.Repeat([]byte("a"), size)
		b.Run(fmt.Sprintf("%dKiB", size>>10), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				req := &http.Request{Body: io.NopCloser(bytes.NewReader(data)), ContentLength: int64(size)}
				_, err := readAndRestoreMITMRequestBodyWithLimit(req, 32<<20)
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

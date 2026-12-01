package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func TestStatsDailyReadDuringFlush(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// 允许 WAL 读与等待写锁的连接重叠，以暴露刷盘交接窗口。
	db.conn.SetMaxOpenConns(2)
	stats := NewStats(db)
	defer stats.Close()
	stats.RecordRequestFullWithCredits(10, 20, 1, 2, 0.25, "model", false)

	lockDB, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer lockDB.Close()
	writer, err := lockDB.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if _, err := writer.ExecContext(context.Background(), `BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	defer writer.ExecContext(context.Background(), `ROLLBACK`)

	flushed := make(chan error, 1)
	go func() {
		stats.flushMu.Lock()
		defer stats.flushMu.Unlock()
		flushed <- stats.flushDailyStats()
	}()
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		stats.dailyMu.Lock()
		pending := int64(0)
		for _, row := range stats.dailyStats {
			pending += row.Requests
		}
		stats.dailyMu.Unlock()
		if pending == 0 {
			break
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			t.Fatal("flush did not take the pending increment")
		}
	}

	stats.RecordRequestFullWithCredits(30, 40, 3, 4, 0.5, "model", true)
	read := make(chan []DailyModelStats, 1)
	go func() {
		read <- stats.GetDailyStats("0000-01-01", "9999-12-31")
	}()

	var rows []DailyModelStats
	readBeforeCommit := false
	select {
	case rows = <-read:
		readBeforeCommit = true
	case <-time.After(100 * time.Millisecond):
	}
	if _, err := writer.ExecContext(context.Background(), `COMMIT`); err != nil {
		t.Fatal(err)
	}
	if err := <-flushed; err != nil {
		t.Fatal(err)
	}
	if !readBeforeCommit {
		rows = <-read
	}
	var total DailyModelStats
	for _, row := range rows {
		total.Requests += row.Requests
		total.Errors += row.Errors
		total.InputTokens += row.InputTokens
		total.OutputTokens += row.OutputTokens
		total.CacheRead += row.CacheRead
		total.CacheWrite += row.CacheWrite
		total.Credits += row.Credits
	}
	want := DailyModelStats{Requests: 2, Errors: 1, InputTokens: 40, OutputTokens: 60, CacheRead: 4, CacheWrite: 6, Credits: 0.75}
	if total != want {
		t.Fatalf("daily read during flush: got %+v, want %+v", total, want)
	}
	if snapshot := stats.Snapshot(); snapshot.TotalRequests != 2 || snapshot.Credits != 0.75 {
		t.Fatalf("unexpected cumulative stats: %+v", snapshot)
	}
}

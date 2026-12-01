package api

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"kiro-proxy/store"
)

func TestStatsGETReportsDailyQueryFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	stats := store.NewStats(db)
	defer stats.Close()
	handler := New(db, nil, stats).Handler()
	empty := httptest.NewRecorder()
	handler.ServeHTTP(empty, httptest.NewRequest(http.MethodGet, "/api/stats?type=daily", nil))
	var emptyBody struct{ Daily []dailyStatsResponse }
	if err := json.Unmarshal(empty.Body.Bytes(), &emptyBody); err != nil {
		t.Fatal(err)
	}
	if empty.Code != http.StatusOK || emptyBody.Daily == nil || len(emptyBody.Daily) != 0 {
		t.Fatalf("empty daily query: status=%d body=%s", empty.Code, empty.Body.String())
	}

	conn, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Exec(`DROP TABLE daily_stats`); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{"/api/stats", "/api/stats?type=daily"} {
		t.Run(path, func(t *testing.T) {
			resp := httptest.NewRecorder()
			handler.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, path, nil))
			var body struct{ Error string }
			if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if resp.Code != http.StatusInternalServerError || !strings.Contains(body.Error, "no such table: daily_stats") {
				t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
			}
		})
	}
}

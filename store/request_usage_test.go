package store

import (
	"testing"
	"time"
)

func TestStatsDayUsesNaturalDayBoundary(t *testing.T) {
	location := time.FixedZone("test", 8*60*60)
	if got := statsDay(time.Date(2026, 9, 13, 23, 59, 59, 0, location)); got != "2026-09-13" {
		t.Fatalf("statsDay before midnight rollover = %q", got)
	}
	if got := statsDay(time.Date(2026, 9, 14, 0, 0, 0, 0, location)); got != "2026-09-14" {
		t.Fatalf("statsDay at midnight rollover = %q", got)
	}
	// 凌晨时段必须归属当天，锁定已删除的切日前回退不再回归。
	if got := statsDay(time.Date(2026, 9, 13, 5, 59, 59, 0, location)); got != "2026-09-13" {
		t.Fatalf("statsDay early morning stays same day = %q", got)
	}
}

func TestRequestUsageDefaultsToStatsDay(t *testing.T) {
	db, err := Open(t.TempDir() + "/request-date.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if err := db.InsertRequestUsage(&RequestUsage{}); err != nil {
		t.Fatal(err)
	}
	page, err := db.QueryRequestUsagePage(RequestUsageQuery{PageSize: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("items=%d", len(page.Items))
	}
	if got, want := page.Items[0].RequestDate, statsDay(time.Now()); got != want {
		t.Fatalf("request date = %q, want current stats day %q", got, want)
	}
}

func TestRequestUsageAverageIncludesMeasuredZero(t *testing.T) {
	db, err := Open(t.TempDir() + "/zero.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, ms := range []int64{0, 10} {
		if err := db.InsertRequestUsage(&RequestUsage{FirstContentMS: ms, ContentMeasured: true, ContentMeasurementComplete: true}); err != nil {
			t.Fatal(err)
		}
	}
	page, err := db.QueryRequestUsagePage(RequestUsageQuery{})
	if err != nil || page.Summary.AverageFirstContent != 5 || page.Summary.ContentSamples != 2 {
		t.Fatalf("page=%+v err=%v", page, err)
	}
}

func TestRequestUsagePersistsContentAndAttemptMetrics(t *testing.T) {
	db, err := Open(t.TempDir() + "/usage.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	items := []*RequestUsage{
		{
			ModelID: "model-a", Provider: "openai", StatusCode: 200, Success: true,
			FirstByteMS: 12, FirstEventMS: 15, FirstContentMS: 220, FirstContentType: "text",
			MaxContentGapMS: 80, ContentMeasured: true, ContentMeasurementComplete: true,
			DurationMS: 500, ConversionMS: 3, AuditMS: 4, SessionReadMS: 5,
			WireAttemptCount: 2, TransportFallbackCount: 1,
		},
		{
			ModelID: "model-b", Provider: "openai", StatusCode: 502, Success: false,
			FirstByteMS: 9, DurationMS: 40,
		},
		{
			ModelID: "model-c", Provider: "openai", StatusCode: 200, Success: true,
			FirstContentMS: 40, ContentMeasured: true, ContentMeasurementComplete: false,
			DurationMS: 70,
		},
	}
	for _, item := range items {
		if err := db.InsertRequestUsage(item); err != nil {
			t.Fatal(err)
		}
	}

	page, err := db.QueryRequestUsagePage(RequestUsageQuery{PageSize: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 3 {
		t.Fatalf("items=%d", len(page.Items))
	}
	var measured, unknown, partial RequestUsage
	for _, item := range page.Items {
		switch item.ModelID {
		case "model-a":
			measured = item
		case "model-b":
			unknown = item
		case "model-c":
			partial = item
		}
	}
	if measured.FirstEventMS != 15 || measured.FirstContentMS != 220 || measured.FirstContentType != "text" || measured.MaxContentGapMS != 80 ||
		!measured.ContentMeasured || !measured.ContentMeasurementComplete || measured.AuditMS != 4 || measured.SessionReadMS != 5 ||
		measured.WireAttemptCount != 2 || measured.TransportFallbackCount != 1 {
		t.Fatalf("measured item lost metrics: %+v", measured)
	}
	if unknown.ContentMeasured || unknown.ContentMeasurementComplete || unknown.FirstContentMS != 0 {
		t.Fatalf("unknown item became measured: %+v", unknown)
	}
	if !partial.ContentMeasured || partial.ContentMeasurementComplete || partial.FirstContentMS != 40 {
		t.Fatalf("partial item lost status: %+v", partial)
	}
	if page.Summary.AverageFirstContent != 220 || page.Summary.ContentSamples != 1 {
		t.Fatalf("summary=%+v", page.Summary)
	}
}

func TestRequestUsagePageFilteringAndBoundaries(t *testing.T) {
	db, err := Open(t.TempDir() + "/usage-page.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	for _, item := range []RequestUsage{
		{Provider: "openai", ModelID: "older", CreatedAt: "2026-12-01T00:00:00Z", Success: true, InputTokens: 5, CacheReadTokens: 10, CacheWriteTokens: 2, InputCost: 1},
		{Provider: "openai", ModelID: "newer", CreatedAt: "2026-12-02T00:00:00Z", Success: true, InputTokens: 20, CacheReadTokens: 3, CacheWriteTokens: 1, OutputCost: 2},
		{Provider: "other", ModelID: "excluded", Success: true},
	} {
		if err := db.InsertRequestUsage(&item); err != nil {
			t.Fatal(err)
		}
	}
	page, err := db.QueryRequestUsagePage(RequestUsageQuery{Provider: "OPENAI", Status: "success", Page: 99, PageSize: 1})
	if err != nil {
		t.Fatal(err)
	}
	if page.Page != 2 || page.PageSize != 1 || page.Total != 2 || page.TotalPages != 2 || len(page.Items) != 1 || page.Items[0].ModelID != "older" {
		t.Fatalf("unexpected filtered page: %+v", page)
	}
	if page.Summary.Requests != 2 || page.Summary.InputTokens != 37 || page.Summary.CacheReadTokens != 13 || page.Summary.CacheWriteTokens != 3 || page.Summary.CostUSD != 3 {
		t.Fatalf("unexpected filtered summary: %+v", page.Summary)
	}
	empty, err := db.QueryRequestUsagePage(RequestUsageQuery{Provider: "missing", Page: 99, PageSize: 1})
	if err != nil {
		t.Fatal(err)
	}
	if empty.Page != 1 || empty.Total != 0 || empty.TotalPages != 0 || empty.Items == nil || len(empty.Items) != 0 || empty.Summary.Requests != 0 {
		t.Fatalf("unexpected empty page: %+v", empty)
	}
}

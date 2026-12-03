package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDailyUsageAggregates(t *testing.T) {
	csv := "day,input_tokens,output_tokens,cache_read_tokens,cache_write_5m_tokens,cache_write_1h_tokens,cost_micro_cents\n2026-11-26,10,20,30,40,50,123\n2026-11-26,1,2,3,4,5,456\n2026-11-25,1,0,0,0,0,0\n"
	days, err := parseDailyUsage(strings.NewReader(csv))
	if err != nil {
		t.Fatal(err)
	}
	if days["2026-11-26"] != (dailyUsage{165, 579}) || days["2026-11-25"].Tokens != 1 {
		t.Fatalf("unexpected totals: %+v", days)
	}
	if _, err := parseDailyUsage(strings.NewReader("day,input_tokens\n")); err == nil {
		t.Fatal("accepted missing columns")
	}
}

func TestDailyUsageForbidden(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Error("missing auth")
		}
		w.WriteHeader(403)
	}))
	defer s.Close()
	_, err := fetchDailyUsage(context.Background(), s.Client(), s.URL, "test-key")
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("expected permission error: %v", err)
	}
}

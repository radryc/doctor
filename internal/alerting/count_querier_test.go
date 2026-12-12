package alerting

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestHTTPCountQuerierNoData(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
		}
		_, _ = w.Write([]byte(`{"count":0,"noData":true}`))
	}))
	defer server.Close()
	querier := NewHTTPCountQuerier(server.URL, "tok", server.Client())
	_, err := querier.CountLogs(context.Background(), "default", "api", `{service="api"}`, time.Now().Add(-time.Hour), time.Now())
	if !errors.Is(err, ErrNoData) {
		t.Fatalf("err = %v, want ErrNoData", err)
	}
	server2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"count":3,"truncated":false}`))
	}))
	defer server2.Close()
	count, err := NewHTTPCountQuerier(server2.URL, "", server2.Client()).CountTraces(context.Background(), "default", "api", "service=api", time.Now().Add(-time.Hour), time.Now())
	if err != nil || count != 3 {
		t.Fatalf("count=%d err=%v", count, err)
	}
}

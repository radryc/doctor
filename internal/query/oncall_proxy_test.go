package query

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOnCallProxyForwardsResolve(t *testing.T) {
	var gotPath, gotToken string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotToken = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"user":"alice","source":"rotation"}`)
	}))
	defer upstream.Close()

	svc := &Service{}
	svc.SetOnCallURL(upstream.URL)
	svc.SetOnCallToken("service-token")

	req := httptest.NewRequest(http.MethodGet, "/v1/oncall/resolve?tenant=default&partition=payments", nil)
	rec := httptest.NewRecorder()
	svc.handleOnCallProxy(rec, req)

	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"alice"`) {
		t.Fatalf("proxy = %d %s", rec.Code, rec.Body.String())
	}
	if gotPath != "/v1/oncall/resolve" {
		t.Fatalf("upstream path = %q", gotPath)
	}
	if gotToken != "Bearer service-token" {
		t.Fatalf("upstream token = %q", gotToken)
	}
}

func TestOnCallProxyUnavailable(t *testing.T) {
	svc := &Service{}
	rec := httptest.NewRecorder()
	svc.handleOnCallProxy(rec, httptest.NewRequest(http.MethodGet, "/v1/oncall/resolve", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d", rec.Code)
	}
}

package oncall

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func staticFallback() *StaticResolver { return &StaticResolver{User: "fallback@example.com"} }

func TestGoAlertResolverSuccess(t *testing.T) {
	var gotPath, gotAuth, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)
		_, _ = w.Write([]byte(`{"data":{"schedule":{"onCallUsers":[{"id":"u1","name":"Alice","email":"alice@example.com"}]}}}`))
	}))
	defer srv.Close()

	r := &GoAlertResolver{Options: ProviderOptions{BaseURL: srv.URL, Token: "tok"}}
	res, err := r.Resolve(context.Background(), Request{Tenant: "default", Partition: "platform", Schedule: "platform-primary"})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if res.User != "alice@example.com" || res.Source != "goalert" || res.Degraded {
		t.Fatalf("got %+v", res)
	}
	if gotPath != "/api/graphql" || gotAuth != "Bearer tok" {
		t.Fatalf("path=%q auth=%q", gotPath, gotAuth)
	}
	if !strings.Contains(gotBody, "platform-primary") {
		t.Fatalf("request missing the schedule variable: %s", gotBody)
	}
}

func TestGoAlertResolverFallback(t *testing.T) {
	cases := []struct {
		name string
		body string
		code int
	}{
		{"http error", ``, http.StatusInternalServerError},
		{"graphql error", `{"errors":[{"message":"nope"}]}`, http.StatusOK},
		{"no users", `{"data":{"schedule":{"onCallUsers":[]}}}`, http.StatusOK},
		{"bad json", `not json`, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.code)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			r := &GoAlertResolver{Options: ProviderOptions{BaseURL: srv.URL, Fallback: staticFallback()}}
			res, err := r.Resolve(context.Background(), Request{Schedule: "s"})
			if err != nil {
				t.Fatalf("resolve: %v", err)
			}
			if res.User != "fallback@example.com" || !res.Degraded || res.Detail == "" {
				t.Fatalf("got %+v, want degraded fallback", res)
			}
		})
	}
}

func TestGoAlertResolverRequiresBaseURL(t *testing.T) {
	r := &GoAlertResolver{Options: ProviderOptions{}}
	if _, err := r.Resolve(context.Background(), Request{Schedule: "s"}); err == nil {
		t.Fatal("expected an error without a fallback")
	}
}

func TestFCBResolverSuccess(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = w.Write([]byte(`{"user":"bob@example.com"}`))
	}))
	defer srv.Close()

	r := &FCBResolver{Options: ProviderOptions{BaseURL: srv.URL}}
	res, err := r.Resolve(context.Background(), Request{Schedule: "platform-primary"})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if res.User != "bob@example.com" || res.Source != "fcb" {
		t.Fatalf("got %+v", res)
	}
	if gotPath != "/v1/rotation/platform-primary/oncall" {
		t.Fatalf("path = %q", gotPath)
	}
}

func TestFCBResolverUsersArray(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"users":["carol@example.com","dave@example.com"]}`))
	}))
	defer srv.Close()
	r := &FCBResolver{Options: ProviderOptions{BaseURL: srv.URL}}
	res, err := r.Resolve(context.Background(), Request{Schedule: "s"})
	if err != nil || res.User != "carol@example.com" {
		t.Fatalf("got %+v err=%v", res, err)
	}
}

func TestFCBResolverFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()
	r := &FCBResolver{Options: ProviderOptions{BaseURL: srv.URL, Fallback: staticFallback()}}
	res, err := r.Resolve(context.Background(), Request{Schedule: "s"})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if res.User != "fallback@example.com" || !res.Degraded {
		t.Fatalf("got %+v, want degraded fallback", res)
	}
}

func TestPagerDutyResolverSuccess(t *testing.T) {
	var gotAuth, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotQuery = r.URL.RawQuery
		_, _ = w.Write([]byte(`{"oncalls":[{"user":{"id":"P1","summary":"Erin","email":"erin@example.com"}}]}`))
	}))
	defer srv.Close()

	r := &PagerDutyResolver{Options: ProviderOptions{BaseURL: srv.URL, Token: "pd-token"}}
	res, err := r.Resolve(context.Background(), Request{Schedule: "PABC"})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if res.User != "erin@example.com" || res.Source != "pagerduty" {
		t.Fatalf("got %+v", res)
	}
	if gotAuth != "Token token=pd-token" {
		t.Fatalf("auth = %q", gotAuth)
	}
	if !strings.Contains(gotQuery, "schedule_ids%5B%5D=PABC") || !strings.Contains(gotQuery, "earliest=true") {
		t.Fatalf("query = %q", gotQuery)
	}
}

func TestPagerDutyResolverFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"oncalls":[]}`))
	}))
	defer srv.Close()
	r := &PagerDutyResolver{Options: ProviderOptions{BaseURL: srv.URL, Fallback: staticFallback()}}
	res, err := r.Resolve(context.Background(), Request{Schedule: "s"})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if res.User != "fallback@example.com" || !res.Degraded {
		t.Fatalf("got %+v, want degraded fallback", res)
	}
}

func TestNewResolverProviders(t *testing.T) {
	cfg := ResolverConfig{
		StaticUser: "static@example.com",
		GoAlert:    ProviderOptions{BaseURL: "http://goalert"},
		FCB:        ProviderOptions{BaseURL: "http://fcb"},
		PagerDuty:  ProviderOptions{BaseURL: "http://pd"},
	}
	cases := map[string]string{
		"":          "static",
		"static":    "static",
		"goalert":   "goalert",
		"fcb":       "fcb",
		"pagerduty": "pagerduty",
	}
	for provider, want := range cases {
		r, err := NewResolver(provider, nil, cfg)
		if err != nil {
			t.Fatalf("%q: %v", provider, err)
		}
		if r.Name() != want {
			t.Fatalf("%q: Name() = %q, want %q", provider, r.Name(), want)
		}
	}
	if _, err := NewResolver("bogus", nil, cfg); err == nil {
		t.Fatal("expected an error for an unknown provider")
	}
	if _, err := NewResolver("schedule", nil, cfg); err == nil {
		t.Fatal("expected an error for schedule without a store")
	}
}

func BenchmarkGoAlertResolve(b *testing.B) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"schedule":{"onCallUsers":[{"email":"alice@example.com"}]}}}`))
	}))
	defer srv.Close()
	r := &GoAlertResolver{Options: ProviderOptions{BaseURL: srv.URL}}
	req := Request{Tenant: "default", Partition: "platform", Schedule: "platform-primary"}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := r.Resolve(context.Background(), req); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkFCBResolve(b *testing.B) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"user":"bob@example.com"}`))
	}))
	defer srv.Close()
	r := &FCBResolver{Options: ProviderOptions{BaseURL: srv.URL}}
	req := Request{Tenant: "default", Partition: "platform", Schedule: "platform-primary"}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := r.Resolve(context.Background(), req); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPagerDutyResolve(b *testing.B) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"oncalls":[{"user":{"email":"erin@example.com"}}]}`))
	}))
	defer srv.Close()
	r := &PagerDutyResolver{Options: ProviderOptions{BaseURL: srv.URL}}
	req := Request{Tenant: "default", Partition: "platform", Schedule: "PABC"}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := r.Resolve(context.Background(), req); err != nil {
			b.Fatal(err)
		}
	}
}

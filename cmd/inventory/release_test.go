package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"strings"
	"testing"
)

func TestListenHostConfiguration(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://demo@127.0.0.1/inventory")
	t.Setenv("PORT", "8080")
	for _, test := range []struct {
		host string
		want string
	}{
		{host: "", want: "127.0.0.1:8080"},
		{host: "0.0.0.0", want: "0.0.0.0:8080"},
		{host: "example.invalid"},
	} {
		t.Setenv("LISTEN_HOST", test.host)
		cfg, err := readConfig()
		if test.want == "" {
			if err == nil {
				t.Errorf("unexpectedly accepted LISTEN_HOST=%q", test.host)
			}
			continue
		}
		if err != nil || cfg.address != test.want {
			t.Errorf("LISTEN_HOST=%q gave address %q, err=%v, want %q", test.host, cfg.address, err, test.want)
		}
	}
}

func TestHealthDatabaseFailureDoesNotDiscloseDetails(t *testing.T) {
	const marker = "synthetic-database-error-for-ek3"
	handler := newHandler(func(context.Context) error { return errors.New(marker) })
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/healthz", nil))

	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", response.Code)
	}
	if got := response.Body.String(); got != "{\"status\":\"unavailable\"}\n" {
		t.Errorf("body = %q, want the neutral unavailable response", got)
	}
	result := response.Result()
	defer result.Body.Close()
	dump, err := httputil.DumpResponse(result, true)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(dump), marker) {
		t.Error("HTTP response contains internal database error text")
	}
}

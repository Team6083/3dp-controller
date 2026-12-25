package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

// A hub that drops off mid-response must not take the whole process down.
func TestUpdateHubStatusTruncatedResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte(`{"control_messages":`))
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(context.Background(), "controllerAPIUrl", u)
	ctx = context.WithValue(ctx, "hubId", "hub1")
	if _, err := UpdateHubStatus(ctx, nil); err == nil {
		t.Fatal("want an error for a truncated response")
	}
}

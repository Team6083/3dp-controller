package moonraker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

// A printer that drops off mid-response must not take the whole process down.
func TestGetPrinterObjectsTruncatedResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte(`{"result":`))
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(context.Background(), "moonrakerAPIUrl", u)
	if _, err := GetPrinterObjects(ctx); err == nil {
		t.Fatal("want an error for a truncated response")
	}
}

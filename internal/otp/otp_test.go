package otp

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func serve(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestHTTPWaitsForNewCode(t *testing.T) {
	since := time.Now()
	record := func(code string, at time.Time) string {
		return fmt.Sprintf(`{"code":%q,"subject":"x","receivedAt":%q}`, code, at.UTC().Format(time.RFC3339Nano))
	}
	replies := []string{`{}`, record("111111", since.Add(-time.Minute)), "", record("222222", since.Add(time.Second))}

	var n atomic.Int32
	url := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		body := replies[min(int(n.Add(1))-1, len(replies)-1)]
		if body == "" {
			w.WriteHeader(http.StatusBadGateway) // transient
			return
		}
		fmt.Fprint(w, body)
	})

	code, err := NewHTTP(HTTPConfig{URL: url, PollInterval: time.Millisecond, Timeout: 5 * time.Second}).Code(context.Background(), since)
	if err != nil || code != "222222" {
		t.Errorf("code = %q, err = %v", code, err)
	}
}

func TestHTTPGivesUp(t *testing.T) {
	for name, tc := range map[string]struct {
		status  int
		body    string
		want    string
		checkOK bool
	}{
		"no code":       {200, `{}`, "no verification code arrived", true},
		"forbidden":     {403, `{}`, "HTTP 403", false},
		"not json":      {200, `<html>`, "expected JSON", false},
		"no receivedAt": {200, `{"code":"1"}`, "receivedAt", false},
	} {
		t.Run(name, func(t *testing.T) {
			url := serve(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			})
			h := NewHTTP(HTTPConfig{URL: url, PollInterval: time.Millisecond, Timeout: 50 * time.Millisecond})
			if _, err := h.Code(context.Background(), time.Now()); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
			if err := h.Check(context.Background()); (err == nil) != tc.checkOK {
				t.Errorf("Check = %v", err)
			}
		})
	}
}

func TestHTTPAuth(t *testing.T) {
	token := serve(t, func(w http.ResponseWriter, r *http.Request) {
		id, secret, _ := r.BasicAuth()
		if id != "client" || secret != "s3cret" || r.FormValue("grant_type") != "client_credentials" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"access_token":"good","token_type":"Bearer","expires_in":300}`)
	})
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer good" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, `{}`)
	})

	for name, tc := range map[string]struct {
		cfg HTTPConfig
		ok  bool
	}{
		"none":         {HTTPConfig{}, false},
		"bearer":       {HTTPConfig{BearerToken: "good"}, true},
		"oauth2":       {HTTPConfig{OAuth2: &OAuth2Config{TokenURL: token, ClientID: "client", ClientSecret: "s3cret"}}, true},
		"wrong secret": {HTTPConfig{OAuth2: &OAuth2Config{TokenURL: token, ClientID: "client", ClientSecret: "no"}}, false},
	} {
		tc.cfg.URL = url
		if err := NewHTTP(tc.cfg).Check(context.Background()); (err == nil) != tc.ok {
			t.Errorf("%s: Check = %v", name, err)
		}
	}
}

func TestPrompt(t *testing.T) {
	var out bytes.Buffer
	if code, err := (Prompt{In: strings.NewReader(" 123456 \n"), Out: &out}).Code(context.Background(), time.Now()); err != nil || code != "123456" {
		t.Errorf("code = %q, err = %v", code, err)
	}
	if _, err := (Prompt{In: strings.NewReader(""), Out: &out}).Code(context.Background(), time.Now()); err == nil {
		t.Error("expected an error without input")
	}
}

func TestHTTPDoesNotLeakCredentials(t *testing.T) {
	var redirected atomic.Bool
	other := serve(t, func(http.ResponseWriter, *http.Request) { redirected.Store(true) })
	url := serve(t, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, other, http.StatusFound) })
	for name, cfg := range map[string]HTTPConfig{
		"bearer":         {URL: url, BearerToken: "t"},
		"token endpoint": {URL: url, OAuth2: &OAuth2Config{TokenURL: url, ClientID: "c", ClientSecret: "s"}},
	} {
		if err := NewHTTP(cfg).Check(context.Background()); err == nil || redirected.Load() {
			t.Errorf("%s: err = %v, redirect followed = %v", name, err, redirected.Load())
		}
	}

	closed := httptest.NewServer(nil)
	closed.Close()
	err := NewHTTP(HTTPConfig{URL: closed.URL + "/?key=SECRET"}).Check(context.Background())
	if err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("err = %v, want one without the URL", err)
	}

	broken := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, "SECRET")
	})
	err = NewHTTP(HTTPConfig{URL: broken, OAuth2: &OAuth2Config{TokenURL: broken, ClientID: "c", ClientSecret: "s"}}).Check(context.Background())
	if err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("err = %v, want one without the response body", err)
	}
}

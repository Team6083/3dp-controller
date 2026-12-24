// Package otp obtains one-time verification codes for logins that send one
// (e.g. by email). It knows nothing about which service the code is for.
package otp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"
)

// ErrManual is returned by a Provider that needs a person, when none is there
// to answer.
var ErrManual = errors.New("a verification code is required")

// Provider is a source of verification codes.
type Provider interface {
	// Check reports whether a code could be obtained at all. Call it before
	// triggering a login, so that no code is sent that nobody can read.
	Check(ctx context.Context) error
	// Code returns the code that was sent at or after since. It blocks until
	// the code arrives, ctx is done, or it can tell that no code will come.
	Code(ctx context.Context, since time.Time) (string, error)
}

// Unattended is the Provider for "no automatic source configured".
type Unattended struct{}

func (Unattended) Check(context.Context) error                     { return ErrManual }
func (Unattended) Code(context.Context, time.Time) (string, error) { return "", ErrManual }

// Prompt asks a person on a terminal.
type Prompt struct {
	In  io.Reader
	Out io.Writer
}

func (p Prompt) Check(context.Context) error { return nil }

func (p Prompt) Code(context.Context, time.Time) (string, error) {
	fmt.Fprint(p.Out, "Verification code: ")
	line, err := bufio.NewReader(p.In).ReadString('\n')
	code := strings.TrimSpace(line)
	if code == "" {
		if err == nil || errors.Is(err, io.EOF) {
			err = errors.New("no code entered")
		}
		return "", err
	}
	return code, nil
}

// HTTPConfig configures HTTP. At most one of BearerToken and OAuth2 is used.
type HTTPConfig struct {
	URL          string
	Timeout      time.Duration // how long to wait for the code; default 3m
	PollInterval time.Duration // default 5s

	BearerToken string
	OAuth2      *OAuth2Config
}

// OAuth2Config obtains the bearer token with the client credentials grant.
type OAuth2Config struct {
	TokenURL     string
	ClientID     string
	ClientSecret string
	Scopes       []string
}

// HTTP polls a URL that returns the most recent code as JSON:
//
//	{"code": "123456", "receivedAt": "2026-01-02T03:04:05Z"}
//
// Other fields are ignored. Before a code has arrived the service returns {}
// or an older code; receivedAt (RFC 3339) is what tells a new code from an old
// one, so a response without it is an error.
type HTTP struct {
	cfg    HTTPConfig
	client *http.Client
}

// clockSkew tolerates the code service's clock running behind ours.
const clockSkew = 5 * time.Second

func NewHTTP(cfg HTTPConfig) *HTTP {
	if cfg.Timeout <= 0 {
		cfg.Timeout = 3 * time.Minute
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 5 * time.Second
	}

	base := &http.Client{Timeout: 10 * time.Second}
	client := base
	ctx := context.WithValue(context.Background(), oauth2.HTTPClient, base)
	switch {
	case cfg.OAuth2 != nil:
		client = (&clientcredentials.Config{
			ClientID:     cfg.OAuth2.ClientID,
			ClientSecret: cfg.OAuth2.ClientSecret,
			TokenURL:     cfg.OAuth2.TokenURL,
			Scopes:       cfg.OAuth2.Scopes,
			AuthStyle:    oauth2.AuthStyleInHeader,
		}).Client(ctx)
		client.Timeout = 20 * time.Second
	case cfg.BearerToken != "":
		client = oauth2.NewClient(ctx, oauth2.StaticTokenSource(&oauth2.Token{AccessToken: cfg.BearerToken}))
		client.Timeout = base.Timeout
	}
	// The oauth2 transport adds the token to every request, so following a
	// redirect could hand it to another host.
	base.CheckRedirect = noRedirect
	client.CheckRedirect = noRedirect
	return &HTTP{cfg: cfg, client: client}
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// permanentError is a failure that polling again won't fix.
type permanentError struct{ error }

func (h *HTTP) Code(ctx context.Context, since time.Time) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, h.cfg.Timeout)
	defer cancel()

	ticker := time.NewTicker(h.cfg.PollInterval)
	defer ticker.Stop()

	var lastErr error
	for {
		code, err := h.fetch(ctx, since)
		if code != "" {
			return code, nil
		}
		var permanent permanentError
		if errors.As(err, &permanent) {
			return "", err
		}
		if err != nil && ctx.Err() == nil {
			lastErr = err
		}

		select {
		case <-ctx.Done():
			if lastErr != nil {
				return "", fmt.Errorf("no verification code: %w", lastErr)
			}
			return "", fmt.Errorf("no verification code arrived: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func (h *HTTP) Check(ctx context.Context) error {
	_, err := h.fetch(ctx, time.Now())
	return err
}

// fetch returns "" and no error when there is no new code yet.
func (h *HTTP) fetch(ctx context.Context, since time.Time) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.cfg.URL, nil)
	if err != nil {
		return "", permanentError{err}
	}
	req.Header.Set("Accept", "application/json")

	resp, err := h.client.Do(req)
	if err != nil {
		var tokenErr *oauth2.RetrieveError
		if errors.As(err, &tokenErr) && tokenErr.Response != nil {
			// Not wrapped: the error text would include the response body.
			err = fmt.Errorf("code service token request: HTTP %d %s", tokenErr.Response.StatusCode, tokenErr.ErrorCode)
			if tokenErr.Response.StatusCode < 500 {
				err = permanentError{err}
			}
			return "", err
		}
		// Drop the URL, which may contain a key.
		var urlErr *url.Error
		for errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return "", fmt.Errorf("code service: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("code service: HTTP %d", resp.StatusCode)
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return "", permanentError{err}
		}
		return "", err
	}

	var body struct {
		Code       string    `json:"code"`
		ReceivedAt time.Time `json:"receivedAt"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return "", permanentError{errors.New("code service: response is not the expected JSON")}
	}
	if body.Code == "" {
		return "", nil
	}
	if body.ReceivedAt.IsZero() {
		return "", permanentError{errors.New("code service: response has no receivedAt")}
	}
	if body.ReceivedAt.Before(since.Add(-clockSkew)) {
		return "", nil
	}
	return body.Code, nil
}

package bambu

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"3dp-controller/internal/otp"

	"go.uber.org/zap"
)

// AccountConfig describes a Bambu cloud account.
type AccountConfig struct {
	Region string // "cn" or "china" for China, anything else is global
	Email  string
	// Password is optional: without it, login uses only the emailed code.
	Password string
	// TokenFile keeps the token across restarts.
	TokenFile string
	// Codes supplies the emailed verification code.
	Codes otp.Provider
}

// Credentials authenticate to both the cloud MQTT broker and the REST API.
type Credentials struct {
	Username string `json:"username"` // "u_<uid>"
	Token    string `json:"token"`
}

// loginRetryDelays space out failed logins: each may send an email, and too
// many get the account rate limited. The last one repeats.
var loginRetryDelays = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour}

// At most maxEmails codes are requested per emailWindow, whatever the reason for
// logging in again.
const (
	maxEmails   = 5
	emailWindow = 24 * time.Hour
)

// tokenFilePollInterval is how often to look for a token saved by a manual
// login while this process has none.
var tokenFilePollInterval = 10 * time.Second

// Account holds the cloud credentials shared by all printers of one Bambu
// account, and logs in again when they stop working. Tokens last about three
// months and can't be refreshed.
type Account struct {
	cfg     AccountConfig
	apiBase string
	logger  *zap.SugaredLogger
	static  bool

	suspect chan string // tokens the broker refused

	// Used only by the goroutine that logs in.
	unnamedToken string      // issued, but its username isn't known yet
	codesSent    []time.Time // when codes were requested in the last emailWindow

	mu      sync.Mutex
	creds   Credentials
	ready   chan struct{} // closed once creds are first set
	problem string
}

// NewAccount returns an Account that logs in by itself; see Run.
func NewAccount(cfg AccountConfig, logger *zap.SugaredLogger) *Account {
	apiBase, _ := getCloudUrls(cfg.Region)
	return &Account{
		cfg:     cfg,
		apiBase: apiBase,
		logger:  logger,
		suspect: make(chan string, 1),
		ready:   make(chan struct{}),
	}
}

// NewStaticAccount returns an Account for a token obtained elsewhere. It can't
// be renewed.
func NewStaticAccount(region string, creds Credentials, logger *zap.SugaredLogger) *Account {
	a := NewAccount(AccountConfig{Region: region}, logger)
	a.static = true
	a.set(creds)
	return a
}

// Current returns the credentials, or false if there are none yet.
func (a *Account) Current() (Credentials, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.creds, a.creds.Token != ""
}

// Wait blocks until there are credentials.
func (a *Account) Wait(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-a.ready:
		return nil
	}
}

// Suspect reports that the broker refused token.
func (a *Account) Suspect(token string) {
	select {
	case a.suspect <- token:
	default: // a check is already queued
	}
}

// Problem describes why there are no working credentials, or "".
func (a *Account) Problem() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.problem
}

func (a *Account) set(c Credentials) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.creds.Token == "" && c.Token != "" {
		close(a.ready)
	}
	a.creds = c
	a.problem = ""
}

// fail records why there are no working credentials. problem is shown by the
// web API, which anyone on the network can read; detail only goes to the log.
func (a *Account) fail(problem string, detail error) {
	a.mu.Lock()
	a.problem = problem
	a.mu.Unlock()
	if detail != nil {
		problem = fmt.Sprintf("%s: %s", problem, detail)
	}
	a.logger.Error(problem)
}

// Run keeps the credentials working until ctx is done.
func (a *Account) Run(ctx context.Context) {
	if !a.static {
		if c, err := a.load(); err == nil {
			a.set(c)
		} else {
			if !errors.Is(err, os.ErrNotExist) {
				a.logger.Warnf("ignoring bambu token file: %s", err)
			}
			a.renew(ctx, "")
		}
	}

	for {
		select {
		case <-ctx.Done():
			return
		case token := <-a.suspect:
			current, _ := a.Current()
			if token != current.Token {
				continue // refused before we renewed it
			}
			if !a.isRevoked(ctx, token) {
				continue
			}
			if a.static {
				a.fail("bambu cloud token is expired or invalid", nil)
				continue
			}
			a.renew(ctx, token)
		}
	}
}

// isRevoked asks the REST API whether token is really dead. The broker's
// refusal alone isn't enough to justify a new login, which sends an email.
func (a *Account) isRevoked(ctx context.Context, token string) bool {
	_, err := cloudUsername(ctx, a.apiBase, token)
	var ce *cloudError
	if errors.As(err, &ce) && ce.Status == http.StatusUnauthorized {
		return true
	}
	if err != nil {
		a.logger.Warnf("could not check the bambu cloud token: %s", err)
	}
	return false
}

// renew replaces the credentials, retrying until it succeeds or ctx is done.
// It also picks up a token other than old that a manual login saved meanwhile.
func (a *Account) renew(ctx context.Context, old string) {
	for attempt := 0; ; attempt++ {
		if c, err := a.load(); err == nil && c.Token != old {
			a.logger.Info("using the bambu cloud token from the token file")
			a.set(c)
			return
		}

		c, err := a.Login(ctx, a.cfg.Codes)
		if err == nil {
			a.logger.Info("logged in to the bambu cloud")
			return
		}
		if errors.Is(err, errNotSaved) {
			// Still usable, but the next restart has to log in again.
			a.logger.Error(err)
			return
		}
		if ctx.Err() != nil {
			return
		}

		var deadline time.Time // zero: only a manual login can help
		var limit emailLimitError
		switch {
		case errors.Is(err, otp.ErrManual), errors.Is(err, errTFA):
			a.fail("bambu cloud login needs you; run the bambu-login command", err)
		case errors.As(err, &limit):
			a.fail("bambu cloud login is paused; run the bambu-login command to log in now", err)
			deadline = limit.until
		default:
			delay := loginRetryDelays[min(attempt, len(loginRetryDelays)-1)]
			a.fail(fmt.Sprintf("bambu cloud login failed, next attempt in %s; see the log", delay), err)
			deadline = time.Now().Add(delay)
		}

		if c, err = a.awaitTokenFile(ctx, old, deadline); err != nil {
			return
		}
		if c.Token != "" {
			a.set(c)
			return
		}
	}
}

// awaitTokenFile waits for a token other than old to be saved. It returns empty
// credentials at the deadline, and an error only when ctx is done.
func (a *Account) awaitTokenFile(ctx context.Context, old string, deadline time.Time) (Credentials, error) {
	ticker := time.NewTicker(tokenFilePollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return Credentials{}, ctx.Err()
		case <-ticker.C:
			if c, err := a.load(); err == nil && c.Token != old {
				return c, nil
			}
			if !deadline.IsZero() && !time.Now().Before(deadline) {
				return Credentials{}, nil
			}
		}
	}
}

var errTFA = errors.New("the account uses an authenticator app, which is not supported; " +
	"turn it off, or set username and token on the printer")

// errNotSaved means that the login worked but the token file wasn't written.
var errNotSaved = errors.New("logged in, but could not save the bambu cloud token")

type emailLimitError struct{ until time.Time }

func (e emailLimitError) Error() string {
	return fmt.Sprintf("%d verification codes were requested within %s, waiting until %s",
		maxEmails, emailWindow, e.until.Format(time.RFC3339))
}

// Login logs in once, taking a verification code from codes if Bambu asks for
// one, then keeps and saves the new credentials. After errNotSaved the
// credentials are in use all the same.
func (a *Account) Login(ctx context.Context, codes otp.Provider) (Credentials, error) {
	// Find out before an email is sent, or every restart would send another.
	if err := a.checkTokenDir(); err != nil {
		return Credentials{}, fmt.Errorf("can't write the token file: %w", err)
	}

	token := a.unnamedToken
	if token == "" {
		var err error
		if token, err = a.requestToken(ctx, codes); err != nil {
			return Credentials{}, err
		}
	}

	username, ok := jwtUsername(token)
	if !ok {
		var err error
		if username, err = a.lookUpUsername(ctx, token); err != nil {
			// Keep a good token for the next attempt instead of sending
			// another email for a new one.
			a.unnamedToken = token
			var ce *cloudError
			if errors.As(err, &ce) && ce.Status == http.StatusUnauthorized {
				a.unnamedToken = ""
			}
			return Credentials{}, err
		}
	}
	a.unnamedToken = ""

	c := Credentials{Username: username, Token: token}
	a.set(c)
	if err := a.save(c); err != nil {
		return c, fmt.Errorf("%w: %w", errNotSaved, err)
	}
	return c, nil
}

// usernameRetryDelay is short: a person may be waiting at the terminal.
var usernameRetryDelay = 2 * time.Second

func (a *Account) lookUpUsername(ctx context.Context, token string) (username string, err error) {
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(usernameRetryDelay):
			}
		}
		if username, err = cloudUsername(ctx, a.apiBase, token); err == nil {
			return username, nil
		}
	}
	return "", err
}

// reserveEmail counts a code request, or refuses it when there were too many.
func (a *Account) reserveEmail(now time.Time) error {
	for len(a.codesSent) > 0 && now.Sub(a.codesSent[0]) >= emailWindow {
		a.codesSent = a.codesSent[1:]
	}
	if len(a.codesSent) >= maxEmails {
		return emailLimitError{until: a.codesSent[0].Add(emailWindow)}
	}
	a.codesSent = append(a.codesSent, now)
	return nil
}

func (a *Account) requestToken(ctx context.Context, codes otp.Provider) (string, error) {
	if a.cfg.Password != "" {
		r, err := cloudLogin(ctx, a.apiBase, map[string]string{"account": a.cfg.Email, "password": a.cfg.Password})
		if err != nil {
			return "", err
		}
		if r.AccessToken != "" {
			return r.AccessToken, nil
		}
		switch r.LoginType {
		case "verifyCode":
		case "tfa":
			return "", errTFA
		default:
			return "", fmt.Errorf("bambu cloud asked for an unknown login type %q", r.LoginType)
		}
	}

	if err := codes.Check(ctx); err != nil {
		return "", err
	}
	since := time.Now()
	if err := a.reserveEmail(since); err != nil {
		return "", err
	}
	if err := cloudSendCode(ctx, a.apiBase, a.cfg.Email); err != nil {
		return "", fmt.Errorf("requesting a verification code: %w", err)
	}
	code, err := codes.Code(ctx, since)
	if err != nil {
		return "", err
	}

	r, err := cloudLogin(ctx, a.apiBase, map[string]string{"account": a.cfg.Email, "code": code})
	if err != nil {
		return "", err
	}
	if r.AccessToken == "" {
		return "", fmt.Errorf("bambu cloud did not return a token (login type %q)", r.LoginType)
	}
	return r.AccessToken, nil
}

func (a *Account) load() (Credentials, error) {
	var c Credentials
	b, err := os.ReadFile(a.cfg.TokenFile)
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil || c.Token == "" || c.Username == "" {
		return Credentials{}, fmt.Errorf("%s is not a valid token file", a.cfg.TokenFile)
	}
	return c, nil
}

func (a *Account) checkTokenDir() error {
	f, err := os.CreateTemp(filepath.Dir(a.cfg.TokenFile), ".bambu-token-*")
	if err != nil {
		return err
	}
	_ = f.Close()
	return os.Remove(f.Name())
}

// save replaces the token file atomically, readable only by this user.
func (a *Account) save(c Credentials) error {
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(a.cfg.TokenFile), ".bambu-token-*") // mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(b)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), a.cfg.TokenFile)
}

// jwtUsername extracts the "username" claim (e.g. "u_1234567") from tokens
// that are JWTs. Newer ones are opaque.
func jwtUsername(token string) (string, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", false
	}
	var claims struct {
		Username string `json:"username"`
	}
	if json.Unmarshal(payload, &claims) != nil || claims.Username == "" {
		return "", false
	}
	return claims.Username, true
}

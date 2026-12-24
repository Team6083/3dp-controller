package bambu

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"3dp-controller/internal/otp"

	"go.uber.org/zap"
)

// fakeCloud mimics the Bambu login endpoints.
type fakeCloud struct {
	mu         sync.Mutex
	loginType  string // reply to a password login; "" issues a token directly
	emailsSent int
	valid      map[string]bool // tokens the REST API accepts
	issued     int
	lookupDown bool // the username lookup returns 503
}

func (f *fakeCloud) issue() string {
	f.issued++
	token := "token-" + string(rune('0'+f.issued))
	f.valid[token] = true
	return token
}

func (f *fakeCloud) emails() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.emailsSent
}

func (f *fakeCloud) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var in map[string]string
	_ = json.NewDecoder(r.Body).Decode(&in)

	switch r.URL.Path {
	case "/v1/user-service/user/login":
		switch {
		case in["password"] == "secret" && f.loginType == "", in["code"] == "123456":
			_ = json.NewEncoder(w).Encode(map[string]string{"accessToken": f.issue()})
		case in["password"] == "secret":
			_ = json.NewEncoder(w).Encode(map[string]string{"accessToken": "", "loginType": f.loginType})
		default:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":2,"error":"Incorrect"}`))
		}
	case "/v1/user-service/user/sendemail/code":
		f.emailsSent++
	case "/v1/design-user-service/my/preference":
		if f.lookupDown {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if !f.valid[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")] {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"uid":42}`))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

type fakeCodes struct {
	code     string
	checkErr error
}

func (f fakeCodes) Check(context.Context) error                     { return f.checkErr }
func (f fakeCodes) Code(context.Context, time.Time) (string, error) { return f.code, nil }

func newTestAccount(t *testing.T, password string, codes otp.Provider) (*Account, *fakeCloud) {
	t.Helper()
	cloud := &fakeCloud{loginType: "verifyCode", valid: map[string]bool{}}
	srv := httptest.NewServer(cloud)
	t.Cleanup(srv.Close)

	a := NewAccount(AccountConfig{
		Email: "a@example.com", Password: password, Codes: codes,
		TokenFile: filepath.Join(t.TempDir(), "token.json"),
	}, zap.NewNop().Sugar())
	a.apiBase = srv.URL
	return a, cloud
}

func run(t *testing.T, a *Account) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestLoginWithEmailedCode(t *testing.T) {
	for _, password := range []string{"secret", ""} {
		a, cloud := newTestAccount(t, password, nil)
		c, err := a.Login(context.Background(), fakeCodes{code: "123456"})
		if err != nil {
			t.Fatal(err)
		}
		if c != (Credentials{Username: "u_42", Token: "token-1"}) || cloud.emails() != 1 {
			t.Errorf("credentials = %+v, emails = %d", c, cloud.emails())
		}

		info, err := os.Stat(a.cfg.TokenFile)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("token file mode = %v, want 0600", info.Mode().Perm())
		}
		if saved, err := a.load(); err != nil || saved != c {
			t.Errorf("saved = %+v, %v", saved, err)
		}
	}
}

func TestLoginWithoutVerification(t *testing.T) {
	a, cloud := newTestAccount(t, "secret", nil)
	cloud.loginType = ""
	if _, err := a.Login(context.Background(), otp.Unattended{}); err != nil || cloud.emails() != 0 {
		t.Errorf("err = %v, emails = %d", err, cloud.emails())
	}
}

func TestLoginFailures(t *testing.T) {
	broken := errors.New("forbidden")
	for name, tc := range map[string]struct {
		password, loginType string
		codes               otp.Provider
		want                error
		emails              int
	}{
		"nobody to read the code":  {"secret", "verifyCode", otp.Unattended{}, otp.ErrManual, 0},
		"code service unavailable": {"secret", "verifyCode", fakeCodes{checkErr: broken}, broken, 0},
		"authenticator app":        {"secret", "tfa", fakeCodes{code: "123456"}, errTFA, 0},
		"wrong password":           {"wrong", "verifyCode", fakeCodes{code: "123456"}, nil, 0},
		"wrong code":               {"", "verifyCode", fakeCodes{code: "000000"}, nil, 1},
	} {
		t.Run(name, func(t *testing.T) {
			a, cloud := newTestAccount(t, tc.password, nil)
			cloud.loginType = tc.loginType
			_, err := a.Login(context.Background(), tc.codes)
			if err == nil || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Errorf("err = %v, want %v", err, tc.want)
			}
			if cloud.emails() != tc.emails {
				t.Errorf("emails = %d, want %d", cloud.emails(), tc.emails)
			}
			if _, ok := a.Current(); ok {
				t.Error("has credentials after a failed login")
			}
		})
	}
}

func TestRunUsesSavedToken(t *testing.T) {
	a, cloud := newTestAccount(t, "secret", fakeCodes{code: "123456"})
	if err := a.save(Credentials{Username: "u_1", Token: "saved"}); err != nil {
		t.Fatal(err)
	}
	run(t, a)
	if err := a.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c, _ := a.Current(); c.Token != "saved" || cloud.emails() != 0 {
		t.Errorf("token = %q, emails = %d", c.Token, cloud.emails())
	}
}

func TestRunRenewsOnlyDeadTokens(t *testing.T) {
	a, cloud := newTestAccount(t, "secret", fakeCodes{code: "123456"})
	run(t, a)
	_ = a.Wait(context.Background())
	first, _ := a.Current()

	// The broker refused it, but the REST API says it's fine.
	a.Suspect(first.Token)
	eventually(t, "the check to be taken", func() bool { return len(a.suspect) == 0 })
	a.Suspect("some older token")
	eventually(t, "the check to be taken", func() bool { return len(a.suspect) == 0 })
	if cloud.emails() != 1 {
		t.Fatalf("logged in again for a working token")
	}

	cloud.mu.Lock()
	delete(cloud.valid, first.Token)
	cloud.mu.Unlock()
	a.Suspect(first.Token)
	eventually(t, "a new token", func() bool { c, _ := a.Current(); return c.Token != first.Token })
	if cloud.emails() != 2 {
		t.Errorf("emails = %d, want 2", cloud.emails())
	}
}

func TestRunPicksUpManualLogin(t *testing.T) {
	old := tokenFilePollInterval
	tokenFilePollInterval = 10 * time.Millisecond
	t.Cleanup(func() { tokenFilePollInterval = old }) // after run's cleanup

	a, cloud := newTestAccount(t, "", otp.Unattended{})
	run(t, a)
	eventually(t, "the problem to be reported", func() bool { return strings.Contains(a.Problem(), "bambu-login") })
	if cloud.emails() != 0 {
		t.Error("sent an email nobody would read")
	}

	if err := a.save(Credentials{Username: "u_1", Token: "manual"}); err != nil {
		t.Fatal(err)
	}
	_ = a.Wait(context.Background())
	if c, _ := a.Current(); c.Token != "manual" || a.Problem() != "" {
		t.Errorf("token = %q, problem = %q", c.Token, a.Problem())
	}
}

func TestStaticAccountReportsDeadToken(t *testing.T) {
	a, cloud := newTestAccount(t, "", nil)
	a.static = true
	a.set(Credentials{Username: "u_1", Token: "dead"})
	run(t, a)
	a.Suspect("dead")
	eventually(t, "the problem to be reported", func() bool { return a.Problem() != "" })
	if cloud.emails() != 0 {
		t.Error("static account tried to log in")
	}
}

func TestTokenSurvivesFailedUsernameLookup(t *testing.T) {
	old := usernameRetryDelay
	usernameRetryDelay = time.Millisecond
	t.Cleanup(func() { usernameRetryDelay = old })

	a, cloud := newTestAccount(t, "secret", nil)
	cloud.lookupDown = true
	for range 2 {
		if _, err := a.Login(context.Background(), fakeCodes{code: "123456"}); err == nil {
			t.Fatal("expected an error")
		}
	}
	cloud.lookupDown = false
	c, err := a.Login(context.Background(), fakeCodes{code: "123456"})
	if err != nil || c.Token != "token-1" || cloud.emails() != 1 {
		t.Errorf("token = %q, emails = %d, err = %v; want the first token and one email", c.Token, cloud.emails(), err)
	}
}

func TestEmailLimit(t *testing.T) {
	a, cloud := newTestAccount(t, "secret", nil)
	login := func() error {
		_, err := a.Login(context.Background(), fakeCodes{code: "000000"})
		return err
	}
	for range maxEmails + 3 {
		_ = login()
	}
	var limit emailLimitError
	if err := login(); !errors.As(err, &limit) || cloud.emails() != maxEmails {
		t.Errorf("err = %v, emails = %d, want %d", err, cloud.emails(), maxEmails)
	}

	for i := range a.codesSent {
		a.codesSent[i] = a.codesSent[i].Add(-emailWindow)
	}
	if err := login(); errors.As(err, &limit) {
		t.Error("still limited after the window")
	}
}

func TestUnsavableToken(t *testing.T) {
	a, cloud := newTestAccount(t, "secret", nil)
	dir := filepath.Dir(a.cfg.TokenFile)

	a.cfg.TokenFile = filepath.Join(dir, "missing", "token.json")
	if _, err := a.Login(context.Background(), fakeCodes{code: "123456"}); err == nil || cloud.emails() != 0 {
		t.Errorf("err = %v, emails = %d; want an error before any email", err, cloud.emails())
	}

	// The directory is fine but the file can't be replaced.
	a.cfg.TokenFile = filepath.Join(dir, "occupied")
	if err := os.MkdirAll(filepath.Join(a.cfg.TokenFile, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := a.Login(context.Background(), fakeCodes{code: "123456"})
	if _, ok := a.Current(); !errors.Is(err, errNotSaved) || !ok {
		t.Errorf("err = %v, has credentials = %v; want errNotSaved and usable credentials", err, ok)
	}
}

func TestProblemHidesDetails(t *testing.T) {
	a, _ := newTestAccount(t, "secret", fakeCodes{checkErr: errors.New("dial internal-host")})
	run(t, a)
	eventually(t, "the problem to be reported", func() bool { return a.Problem() != "" })
	if strings.Contains(a.Problem(), "internal-host") {
		t.Errorf("Problem() = %q exposes details", a.Problem())
	}
}

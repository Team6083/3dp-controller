package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type RawConfigBambuAccount struct {
	Key    string `yaml:"key"`
	Region string `yaml:"region"`
	Email  string `yaml:"email"`
	// Optional: without a password, login uses only the emailed code.
	Password     string                `yaml:"password"`
	PasswordEnv  string                `yaml:"password_env"`
	TokenFile    string                `yaml:"token_file"`
	Verification RawConfigVerification `yaml:"verification"`
}

// RawConfigVerification says where emailed verification codes come from.
type RawConfigVerification struct {
	// "manual" (default) or "http".
	Type           string           `yaml:"type"`
	Url            string           `yaml:"url"`
	Timeout        string           `yaml:"timeout"`
	BearerToken    string           `yaml:"bearer_token"`
	BearerTokenEnv string           `yaml:"bearer_token_env"`
	OAuth2         *RawConfigOAuth2 `yaml:"oauth2"`
}

type RawConfigOAuth2 struct {
	TokenURL        string   `yaml:"token_url"`
	ClientID        string   `yaml:"client_id"`
	ClientSecret    string   `yaml:"client_secret"`
	ClientSecretEnv string   `yaml:"client_secret_env"`
	Scopes          []string `yaml:"scopes"`
}

type VerificationType string

const (
	VerificationManual VerificationType = "manual"
	VerificationHTTP   VerificationType = "http"
)

type ConfigBambuAccount struct {
	Region       string
	Email        string
	Password     string
	TokenFile    string
	Verification ConfigVerification
}

type ConfigVerification struct {
	Type        VerificationType
	Url         string
	Timeout     time.Duration
	BearerToken string
	OAuth2      *ConfigOAuth2
}

type ConfigOAuth2 struct {
	TokenURL     string
	ClientID     string
	ClientSecret string
	Scopes       []string
}

func parseBambuAccounts(raw []RawConfigBambuAccount) (map[string]ConfigBambuAccount, error) {
	accounts := make(map[string]ConfigBambuAccount, len(raw))
	tokenFiles := make(map[string]string, len(raw))
	for _, ra := range raw {
		if ra.Key == "" {
			return nil, errors.New("bambu_accounts: key is required")
		}
		if _, ok := accounts[ra.Key]; ok {
			return nil, fmt.Errorf("bambu_accounts: duplicated key %q", ra.Key)
		}
		a, err := parseBambuAccount(ra)
		if err != nil {
			return nil, fmt.Errorf("bambu account %q: %w", ra.Key, err)
		}
		file := filepath.Clean(a.TokenFile)
		if other, ok := tokenFiles[file]; ok {
			return nil, fmt.Errorf("bambu accounts %q and %q use the same token_file", other, ra.Key)
		}
		tokenFiles[file] = ra.Key
		accounts[ra.Key] = a
	}
	return accounts, nil
}

func parseBambuAccount(ra RawConfigBambuAccount) (ConfigBambuAccount, error) {
	a := ConfigBambuAccount{Region: ra.Region, Email: ra.Email, TokenFile: ra.TokenFile}
	if a.Email == "" {
		return a, errors.New("email is required")
	}
	if a.TokenFile == "" {
		a.TokenFile = "bambu-token-" + ra.Key + ".json"
	}

	var err error
	if a.Region, err = parseBambuRegion(ra.Region); err != nil {
		return a, err
	}
	if a.Password, err = secret("password", ra.Password, ra.PasswordEnv); err != nil {
		return a, err
	}
	a.Verification, err = parseVerification(ra.Verification)
	return a, err
}

// parseBambuRegion returns "cn" or "global". A typo must not go unnoticed: the
// password would be sent to the other region.
func parseBambuRegion(s string) (string, error) {
	switch strings.ToLower(s) {
	case "", "global":
		return "global", nil
	case "cn", "china":
		return "cn", nil
	default:
		return "", fmt.Errorf("unknown region %q, use global or cn", s)
	}
}

func parseVerification(rv RawConfigVerification) (ConfigVerification, error) {
	v := ConfigVerification{Type: VerificationType(rv.Type), Url: rv.Url}
	switch v.Type {
	case "", VerificationManual:
		if rv.Url != "" || rv.BearerToken != "" || rv.BearerTokenEnv != "" || rv.OAuth2 != nil {
			return v, errors.New("verification: these settings need type: http")
		}
		v.Type = VerificationManual
		return v, nil
	case VerificationHTTP:
	default:
		return v, fmt.Errorf("unknown verification type %q", rv.Type)
	}

	if err := checkSecureURL("verification url", rv.Url); err != nil {
		return v, err
	}

	var err error
	if rv.Timeout != "" {
		if v.Timeout, err = time.ParseDuration(rv.Timeout); err != nil {
			return v, err
		}
	}
	if v.BearerToken, err = secret("bearer_token", rv.BearerToken, rv.BearerTokenEnv); err != nil {
		return v, err
	}

	if ro := rv.OAuth2; ro != nil {
		if v.BearerToken != "" {
			return v, errors.New("use either bearer_token or oauth2, not both")
		}
		if err := checkSecureURL("oauth2 token_url", ro.TokenURL); err != nil {
			return v, err
		}
		clientSecret, err := secret("client_secret", ro.ClientSecret, ro.ClientSecretEnv)
		if err != nil {
			return v, err
		}
		if ro.ClientID == "" || clientSecret == "" {
			return v, errors.New("oauth2 needs client_id and client_secret")
		}
		v.OAuth2 = &ConfigOAuth2{TokenURL: ro.TokenURL, ClientID: ro.ClientID, ClientSecret: clientSecret, Scopes: ro.Scopes}
	}
	return v, nil
}

// secret returns a secret given either directly or as the name of an
// environment variable.
func secret(name, value, env string) (string, error) {
	if env == "" {
		return value, nil
	}
	if value != "" {
		return "", fmt.Errorf("use either %s or %s_env, not both", name, name)
	}
	if value = os.Getenv(env); value == "" {
		return "", fmt.Errorf("%s_env: environment variable %s is not set", name, env)
	}
	return value, nil
}

// checkSecureURL requires https, except to this machine, because credentials
// and codes are sent over it.
func checkSecureURL(name, s string) error {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return fmt.Errorf("%s is missing or invalid", name)
	}
	host := u.Hostname()
	local := host == "localhost" || net.ParseIP(host).IsLoopback()
	if u.Scheme != "https" && !(u.Scheme == "http" && local) {
		return fmt.Errorf("%s must use https", name)
	}
	return nil
}

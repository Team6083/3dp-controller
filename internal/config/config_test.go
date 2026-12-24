package config

import "testing"

func TestLoadExampleConfig(t *testing.T) {
	cfg, err := LoadConfig("../../config.example.yaml")
	if err != nil {
		t.Fatalf("failed to load example config: %s", err)
	}

	moon, ok := cfg.Printers["v400-1"]
	if !ok {
		t.Fatal("moonraker printer v400-1 missing")
	}
	if moon.Type != PrinterTypeMoonraker {
		t.Errorf("v400-1 type = %q, want moonraker", moon.Type)
	}

	lan, ok := cfg.Printers["p1s-1"]
	if !ok {
		t.Fatal("bambu lan printer p1s-1 missing")
	}
	if lan.Type != PrinterTypeBambu || lan.Mode != BambuModeLan {
		t.Errorf("p1s-1 type/mode = %q/%q, want bambu/lan", lan.Type, lan.Mode)
	}
	if lan.Host == "" || lan.Serial == "" || lan.AccessCode == "" {
		t.Errorf("p1s-1 missing required lan fields: %+v", lan)
	}

	cloud, ok := cfg.Printers["a1-1"]
	if !ok {
		t.Fatal("bambu cloud printer a1-1 missing")
	}
	if cloud.Mode != BambuModeCloud {
		t.Errorf("a1-1 mode = %q, want cloud", cloud.Mode)
	}
	if _, ok := cfg.BambuAccounts[cloud.Account]; !ok {
		t.Errorf("a1-1 account %q missing", cloud.Account)
	}
}

func TestParseRawConfigValidation(t *testing.T) {
	// Bambu LAN printer without access_code must error.
	_, err := ParseRawConfig(RawConfig{
		NoPauseDuration: "5m",
		Printers: []RawConfigPrinter{
			{Key: "x", Name: "x", Type: "bambu", Mode: "lan", Host: "1.2.3.4", Serial: "S"},
		},
	})
	if err == nil {
		t.Error("expected error for bambu lan printer missing access_code")
	}

	// Bambu cloud printer without credentials must error.
	_, err = ParseRawConfig(RawConfig{
		NoPauseDuration: "5m",
		Printers: []RawConfigPrinter{
			{Key: "z", Name: "z", Type: "bambu", Mode: "cloud", Serial: "S"},
		},
	})
	if err == nil {
		t.Error("expected error for bambu cloud printer missing credentials")
	}

	// Bambu cloud printer with username and token must succeed.
	_, err = ParseRawConfig(RawConfig{
		NoPauseDuration: "5m",
		Printers: []RawConfigPrinter{
			{Key: "z", Name: "z", Type: "bambu", Mode: "cloud", Serial: "S", Username: "u", Token: "t"},
		},
	})
	if err != nil {
		t.Errorf("unexpected error for bambu cloud printer with username/token: %s", err)
	}

	// Moonraker printer without url must error.
	_, err = ParseRawConfig(RawConfig{
		NoPauseDuration: "5m",
		Printers: []RawConfigPrinter{
			{Key: "y", Name: "y", Type: "moonraker"},
		},
	})
	if err == nil {
		t.Error("expected error for moonraker printer missing url")
	}
}

func TestParseBambuAccounts(t *testing.T) {
	t.Setenv("TEST_BAMBU_PASSWORD", "from-env")
	t.Setenv("TEST_EMPTY", "")

	parse := func(a RawConfigBambuAccount) (ConfigBambuAccount, error) {
		cfg, err := ParseRawConfig(RawConfig{
			NoPauseDuration: "5m",
			BambuAccounts:   []RawConfigBambuAccount{a},
			Printers: []RawConfigPrinter{
				{Key: "p", Type: "bambu", Mode: "cloud", Serial: "S", Account: "main"},
			},
		})
		if err != nil {
			return ConfigBambuAccount{}, err
		}
		return cfg.BambuAccounts["main"], nil
	}

	// The minimal account: log in by hand with an emailed code.
	a, err := parse(RawConfigBambuAccount{Key: "main", Email: "a@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if a.TokenFile != "bambu-token-main.json" || a.Verification.Type != VerificationManual {
		t.Errorf("unexpected defaults: %+v", a)
	}

	oauth := &RawConfigOAuth2{TokenURL: "https://sso.example.com/token", ClientID: "c", ClientSecretEnv: "TEST_BAMBU_PASSWORD"}
	a, err = parse(RawConfigBambuAccount{Key: "main", Email: "a@example.com", PasswordEnv: "TEST_BAMBU_PASSWORD",
		Verification: RawConfigVerification{Type: "http", Url: "https://otp.example.com", Timeout: "1m", OAuth2: oauth}})
	if err != nil {
		t.Fatal(err)
	}
	if a.Password != "from-env" || a.Verification.OAuth2.ClientSecret != "from-env" {
		t.Error("secrets not read from the environment")
	}

	for name, bad := range map[string]RawConfigBambuAccount{
		"no email":       {Key: "main"},
		"two passwords":  {Key: "main", Email: "a", Password: "x", PasswordEnv: "TEST_BAMBU_PASSWORD"},
		"empty env":      {Key: "main", Email: "a", PasswordEnv: "TEST_EMPTY"},
		"unknown type":   {Key: "main", Email: "a", Verification: RawConfigVerification{Type: "sms"}},
		"http, no url":   {Key: "main", Email: "a", Verification: RawConfigVerification{Type: "http"}},
		"plain http url": {Key: "main", Email: "a", Verification: RawConfigVerification{Type: "http", Url: "http://otp.example.com", BearerToken: "t"}},
		"two auths": {Key: "main", Email: "a", Verification: RawConfigVerification{Type: "http", Url: "https://otp.example.com",
			BearerToken: "t", OAuth2: oauth}},
		"other key":      {Key: "other", Email: "a"},
		"unknown region": {Key: "main", Email: "a", Region: "chn"},
		"type forgotten": {Key: "main", Email: "a", Verification: RawConfigVerification{Url: "https://otp.example.com"}},
	} {
		if _, err := parse(bad); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestBambuAccountsDetails(t *testing.T) {
	accounts, err := parseBambuAccounts([]RawConfigBambuAccount{{Key: "a", Email: "a", Region: "CN"}, {Key: "b", Email: "b"}})
	if err != nil || accounts["a"].Region != "cn" || accounts["b"].Region != "global" {
		t.Errorf("accounts = %+v, err = %v", accounts, err)
	}
	if _, err := parseBambuAccounts([]RawConfigBambuAccount{
		{Key: "a", Email: "a", TokenFile: "t.json"}, {Key: "b", Email: "b", TokenFile: "./t.json"},
	}); err == nil {
		t.Error("expected an error for a shared token_file")
	}
}

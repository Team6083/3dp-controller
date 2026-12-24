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
	if cloud.Username == "" || (cloud.Password == "" && cloud.Token == "") {
		t.Errorf("a1-1 missing cloud credentials")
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

	// Bambu cloud printer without username/password must error.
	_, err = ParseRawConfig(RawConfig{
		NoPauseDuration: "5m",
		Printers: []RawConfigPrinter{
			{Key: "z", Name: "z", Type: "bambu", Mode: "cloud", Serial: "S"},
		},
	})
	if err == nil {
		t.Error("expected error for bambu cloud printer missing username/password")
	}

	// Bambu cloud printer with username and password must succeed.
	_, err = ParseRawConfig(RawConfig{
		NoPauseDuration: "5m",
		Printers: []RawConfigPrinter{
			{Key: "z", Name: "z", Type: "bambu", Mode: "cloud", Serial: "S", Username: "u", Password: "p"},
		},
	})
	if err != nil {
		t.Errorf("unexpected error for bambu cloud printer with username/password: %s", err)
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

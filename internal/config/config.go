package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"text/template"
	"time"

	"gopkg.in/yaml.v3"
)

type ConfigServer struct {
	Bind string `yaml:"bind"`
	Port int    `yaml:"port"`
}

type RawConfigDisplayMessages struct {
	WillPauseMessage string `yaml:"will_pause_message"`
	PauseMessage     string `yaml:"pause_message"`
}

type RawConfigController struct {
	Url      string `yaml:"url"`
	HubId    string `yaml:"hub_id"`
	FailMode string `yaml:"fail_mode"`
}

type RawConfigPrinter struct {
	Key  string `yaml:"key"`
	Name string `yaml:"name"`
	// Backend type: "moonraker" (default) or "bambu".
	Type string `yaml:"type"`
	// Moonraker: base API URL, e.g. http://10.0.120.12
	Url string `yaml:"url"`
	// Should be allow_print or no_print, default allow_print
	ControllerFailMode string `yaml:"controller_fail_mode"`

	// Bambu-specific fields.
	// Mode: "lan" (default) or "cloud".
	Mode string `yaml:"mode"`
	// Host/IP of the printer (LAN mode).
	Host string `yaml:"host"`
	// Printer serial number.
	Serial string `yaml:"serial"`
	// LAN Access Code (LAN mode) — credential.
	AccessCode string `yaml:"access_code"`
	// Cloud mode: either the key of an entry in bambu_accounts, or a token
	// obtained elsewhere.
	Account  string `yaml:"account"`
	Region   string `yaml:"region"`
	Username string `yaml:"username"`
	Token    string `yaml:"token"`
}

type RawConfig struct {
	Server               ConfigServer             `yaml:"server"`
	NoPauseDuration      string                   `yaml:"no_pause_duration"`
	ShouldPauseProgress  string                   `yaml:"should_pause_progress"`
	ShouldCancelProgress string                   `yaml:"should_cancel_progress"`
	DisplayMessages      RawConfigDisplayMessages `yaml:"display_messages"`
	Controller           RawConfigController      `yaml:"controller"`
	BambuAccounts        []RawConfigBambuAccount  `yaml:"bambu_accounts"`
	Printers             []RawConfigPrinter       `yaml:"printers"`
}

type ControllerFailMode string

func (m ControllerFailMode) String() string {
	return string(m)
}

const (
	FailModeAllowPrint ControllerFailMode = "allow_print"
	FailModeNoPrint    ControllerFailMode = "no_print"
)

func ParseFailMode(s string) (ControllerFailMode, error) {
	switch s {
	case FailModeNoPrint.String():
		return FailModeNoPrint, nil
	case FailModeAllowPrint.String(), "":
		return FailModeAllowPrint, nil
	default:
		return "", errors.New(fmt.Sprintf("Unknown ControllerFailMode %s", s))
	}
}

type ConfigController struct {
	Url      *url.URL
	HubId    string
	FailMode ControllerFailMode
}

type PrinterType string

func (t PrinterType) String() string {
	return string(t)
}

const (
	PrinterTypeMoonraker PrinterType = "moonraker"
	PrinterTypeBambu     PrinterType = "bambu"
)

func ParsePrinterType(s string) (PrinterType, error) {
	switch s {
	case PrinterTypeMoonraker.String(), "":
		return PrinterTypeMoonraker, nil
	case PrinterTypeBambu.String():
		return PrinterTypeBambu, nil
	default:
		return "", fmt.Errorf("unknown printer type %q", s)
	}
}

type BambuMode string

func (m BambuMode) String() string {
	return string(m)
}

const (
	BambuModeLan   BambuMode = "lan"
	BambuModeCloud BambuMode = "cloud"
)

func ParseBambuMode(s string) (BambuMode, error) {
	switch s {
	case BambuModeLan.String(), "":
		return BambuModeLan, nil
	case BambuModeCloud.String():
		return BambuModeCloud, nil
	default:
		return "", fmt.Errorf("unknown bambu mode %q", s)
	}
}

type ConfigPrinter struct {
	Key                string
	Name               string
	Type               PrinterType
	Url                string
	ControllerFailMode ControllerFailMode

	// Bambu-specific.
	Mode       BambuMode
	Host       string
	Serial     string
	AccessCode string
	Account    string // key in Config.BambuAccounts
	Region     string
	Username   string
	Token      string
}

type ConfigDisplayMessages struct {
	WillPauseMessage *template.Template
	PauseMessage     *template.Template
}

type Config struct {
	Server               ConfigServer
	NoPauseDuration      time.Duration
	ShouldPauseProgress  float32
	ShouldCancelProgress float32
	DisplayMessages      ConfigDisplayMessages
	Controller           ConfigController
	BambuAccounts        map[string]ConfigBambuAccount
	Printers             map[string]ConfigPrinter
}

func LoadConfig(fileName string) (*Config, error) {
	f, err := os.Open(fileName)
	if err != nil {
		return nil, err
	}

	defer func(f *os.File) {
		err := f.Close()
		if err != nil {
			panic(err)
		}
	}(f)

	var rawCfg RawConfig
	decoder := yaml.NewDecoder(f)
	err = decoder.Decode(&rawCfg)
	if err != nil {
		return nil, err
	}

	return ParseRawConfig(rawCfg)
}

func ParseRawConfig(raw RawConfig) (*Config, error) {
	cfg := Config{
		Printers: make(map[string]ConfigPrinter),
	}
	cfg.Server = raw.Server

	bambuAccounts, err := parseBambuAccounts(raw.BambuAccounts)
	if err != nil {
		return nil, err
	}
	cfg.BambuAccounts = bambuAccounts

	willPauseMsg, err := template.New("will_pause").Parse(raw.DisplayMessages.WillPauseMessage)
	if err != nil {
		return nil, err
	}

	pauseMsg, err := template.New("pause").Parse(raw.DisplayMessages.PauseMessage)
	if err != nil {
		return nil, err
	}

	cfg.DisplayMessages = ConfigDisplayMessages{
		WillPauseMessage: willPauseMsg,
		PauseMessage:     pauseMsg,
	}

	{
		noPauseDuration, err := time.ParseDuration(raw.NoPauseDuration)
		if err != nil {
			return nil, err
		}
		cfg.NoPauseDuration = noPauseDuration
	}

	if raw.ShouldPauseProgress != "" {
		f, err := strconv.ParseFloat(raw.ShouldPauseProgress, 32)
		if err != nil {
			return nil, err
		}

		cfg.ShouldPauseProgress = float32(f)
	}

	if raw.ShouldCancelProgress != "" {
		f, err := strconv.ParseFloat(raw.ShouldCancelProgress, 32)
		if err != nil {
			return nil, err
		}

		cfg.ShouldCancelProgress = float32(f)
	}

	if raw.Controller.Url != "" {
		controllerUrl, err := url.Parse(raw.Controller.Url)
		if err != nil {
			return nil, err
		}
		failMode, err := ParseFailMode(raw.Controller.FailMode)
		if err != nil {
			return nil, err
		}

		if raw.Controller.HubId == "" {
			return nil, fmt.Errorf("hub_id is required")
		}

		cfg.Controller = ConfigController{
			Url:      controllerUrl,
			HubId:    raw.Controller.HubId,
			FailMode: failMode,
		}
	}

	for _, rp := range raw.Printers {
		printerType, err := ParsePrinterType(rp.Type)
		if err != nil {
			return nil, fmt.Errorf("printer %q: %w", rp.Key, err)
		}

		p := ConfigPrinter{
			Key:  rp.Key,
			Name: rp.Name,
			Type: printerType,
			Url:  rp.Url,
		}

		failMode, err := ParseFailMode(rp.ControllerFailMode)
		if err != nil {
			return nil, err
		}
		p.ControllerFailMode = failMode

		switch printerType {
		case PrinterTypeMoonraker:
			if rp.Url == "" {
				return nil, fmt.Errorf("printer %q: url is required for moonraker", rp.Key)
			}
		case PrinterTypeBambu:
			mode, err := ParseBambuMode(rp.Mode)
			if err != nil {
				return nil, fmt.Errorf("printer %q: %w", rp.Key, err)
			}
			p.Mode = mode
			p.Serial = rp.Serial
			p.Host = rp.Host
			p.AccessCode = rp.AccessCode
			p.Account = rp.Account
			if p.Region, err = parseBambuRegion(rp.Region); err != nil {
				return nil, fmt.Errorf("printer %q: %w", rp.Key, err)
			}
			p.Username = rp.Username
			p.Token = rp.Token

			if rp.Serial == "" {
				return nil, fmt.Errorf("printer %q: serial is required for bambu", rp.Key)
			}

			switch mode {
			case BambuModeLan:
				if rp.Host == "" {
					return nil, fmt.Errorf("printer %q: host is required for bambu lan mode", rp.Key)
				}
				if rp.AccessCode == "" {
					return nil, fmt.Errorf("printer %q: access_code is required for bambu lan mode", rp.Key)
				}
			case BambuModeCloud:
				if rp.Account != "" {
					if rp.Username != "" || rp.Token != "" || rp.Region != "" {
						return nil, fmt.Errorf("printer %q: account can't be combined with region, username or token", rp.Key)
					}
					if _, ok := cfg.BambuAccounts[rp.Account]; !ok {
						return nil, fmt.Errorf("printer %q: no bambu_accounts entry %q", rp.Key, rp.Account)
					}
				} else if rp.Username == "" || rp.Token == "" {
					return nil, fmt.Errorf("printer %q: bambu cloud mode needs account, or username and token", rp.Key)
				}
			}
		}

		if _, ok := cfg.Printers[p.Key]; ok {
			return nil, fmt.Errorf("duplicated printer '%s'", p.Key)
		}
		cfg.Printers[rp.Key] = p
	}

	return &cfg, nil
}

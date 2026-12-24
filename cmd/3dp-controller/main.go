package main

import (
	"3dp-controller/internal/bambu"
	"3dp-controller/internal/config"
	"3dp-controller/internal/controller"
	"3dp-controller/internal/moonraker"
	"3dp-controller/internal/otp"
	"3dp-controller/internal/printer"
	"3dp-controller/internal/web"
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"go.uber.org/zap"
	"golang.org/x/sys/unix"
)

// newBambuAccount builds the account for a bambu_accounts entry.
func newBambuAccount(a config.ConfigBambuAccount, logger *zap.SugaredLogger) *bambu.Account {
	var codes otp.Provider = otp.Unattended{}
	if v := a.Verification; v.Type == config.VerificationHTTP {
		httpCfg := otp.HTTPConfig{URL: v.Url, Timeout: v.Timeout, BearerToken: v.BearerToken}
		if v.OAuth2 != nil {
			httpCfg.OAuth2 = &otp.OAuth2Config{
				TokenURL:     v.OAuth2.TokenURL,
				ClientID:     v.OAuth2.ClientID,
				ClientSecret: v.OAuth2.ClientSecret,
				Scopes:       v.OAuth2.Scopes,
			}
		}
		codes = otp.NewHTTP(httpCfg)
	}

	return bambu.NewAccount(bambu.AccountConfig{
		Region:    a.Region,
		Email:     a.Email,
		Password:  a.Password,
		TokenFile: a.TokenFile,
		Codes:     codes,
	}, logger)
}

// bambuLogin implements "3dp-controller bambu-login <account>": it logs in with
// a verification code typed on the terminal and saves the token, which a
// running controller then picks up.
func bambuLogin(ctx context.Context, cfg *config.Config, args []string, logger *zap.SugaredLogger) error {
	if len(args) != 1 {
		return errors.New("usage: 3dp-controller bambu-login <key in bambu_accounts>")
	}
	a, ok := cfg.BambuAccounts[args[0]]
	if !ok {
		return fmt.Errorf("no bambu_accounts entry %q in config.yaml", args[0])
	}

	if _, err := unix.IoctlGetWinsize(int(os.Stdin.Fd()), unix.TIOCGWINSZ); err != nil {
		return errors.New("bambu-login needs a terminal to type the verification code (docker: use -it)")
	}

	fmt.Printf("Logging in as %s. Bambu may email you a verification code.\n", a.Email)
	if _, err := newBambuAccount(a, logger).Login(ctx, otp.Prompt{In: os.Stdin, Out: os.Stdout}); err != nil {
		return err
	}
	fmt.Printf("Logged in, token saved to %s\n", a.TokenFile)
	return nil
}

// newMonitor builds the appropriate printer backend for a configured printer.
func newMonitor(p config.ConfigPrinter, cfg printer.MonitorConfig, account *bambu.Account, logger *zap.SugaredLogger) (printer.Printer, error) {
	switch p.Type {
	case config.PrinterTypeMoonraker:
		return moonraker.NewMonitor(p.Name, p.Url, cfg, logger)
	case config.PrinterTypeBambu:
		return bambu.NewMonitor(p.Name, bambu.Config{
			Mode:       p.Mode.String(),
			Host:       p.Host,
			Serial:     p.Serial,
			AccessCode: p.AccessCode,
			Account:    account,
		}, cfg, logger)
	default:
		return nil, fmt.Errorf("unknown printer type %q", p.Type)
	}
}

func getTerminalInput(input chan string) {
	_, err := unix.IoctlGetWinsize(int(os.Stdin.Fd()), unix.TIOCGWINSZ)
	if err != nil {
		return
	}

	scanner := bufio.NewScanner(os.Stdin)

	for {
		scanner.Scan()
		input <- scanner.Text()
	}
}

func getLogger(isDevMode bool) *zap.Logger {
	if isDevMode {
		logger, err := zap.NewDevelopment()
		if err != nil {
			panic(err)
		}

		return logger
	}

	logger, err := zap.NewProduction()
	if err != nil {
		panic(err)
	}

	return logger
}

func main() {
	isDevMode := len(os.Getenv("dev")) != 0

	logger := getLogger(isDevMode)
	defer func(logger *zap.Logger) {
		err := logger.Sync()
		if err != nil && !errors.Is(err, syscall.ENOTTY) {
			panic(err)
		}
	}(logger)

	sugar := logger.Sugar()

	if len(os.Args) > 1 {
		if os.Args[1] != "bambu-login" {
			fmt.Fprintf(os.Stderr, "unknown command %q\n", os.Args[1])
			os.Exit(2)
		}
		cfg, err := config.LoadConfig("./config.yaml")
		if err == nil {
			err = bambuLogin(context.Background(), cfg, os.Args[2:], sugar)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "Error:", err)
			os.Exit(1)
		}
		return
	}

	interrupt := make(chan os.Signal, 1)
	signal.Notify(interrupt, os.Interrupt)

	termInput := make(chan string)
	go getTerminalInput(termInput)

	cfg, err := config.LoadConfig("./config.yaml")
	if err != nil {
		panic(err)
	}

	monitors := make(map[string]printer.Printer)

	ctx := context.Background()

	bambuAccounts := make(map[string]*bambu.Account)
	for _, p := range cfg.Printers {
		key := p.Account
		if key == "" || bambuAccounts[key] != nil {
			continue // an account no printer uses must not log in
		}
		a := cfg.BambuAccounts[key]
		bambuAccounts[key] = newBambuAccount(a, sugar.Named("bambu").With("Account", key))
		go bambuAccounts[key].Run(ctx)
	}

	for _, p := range cfg.Printers {
		monConfig := printer.MonitorConfig{
			NoPauseDuration:      cfg.NoPauseDuration,
			ShouldPauseProgress:  cfg.ShouldPauseProgress,
			ShouldCancelProgress: cfg.ShouldCancelProgress,
			WillPauseMessage:     cfg.DisplayMessages.WillPauseMessage,
			PauseMessage:         cfg.DisplayMessages.PauseMessage,
		}

		logger := sugar.With("PrinterName", p.Name)

		account := bambuAccounts[p.Account]
		if account == nil && p.Token != "" {
			account = bambu.NewStaticAccount(p.Region, bambu.Credentials{Username: p.Username, Token: p.Token}, logger)
			go account.Run(ctx)
		}

		m, err := newMonitor(p, monConfig, account, logger)
		if err != nil {
			panic(err)
		}

		m.SetAllowNoRegPrint(p.ControllerFailMode != config.FailModeNoPrint)

		m.Start(ctx)

		monitors[p.Key] = m
	}

	var ctrlConnector *controller.Connector
	if cfg.Controller.Url != nil {
		ctrlConnector = controller.NewConnector(cfg.Controller.Url, cfg.Controller.HubId,
			sugar.Named("controller"), monitors)
		ctrlConnector.Connect(ctx)
	}

	server := web.NewServer(ctx, isDevMode, sugar.Named("web"), monitors)
	go server.Run()

	for {
		select {
		case inputStr := <-termInput:
			input := strings.Split(inputStr, " ")
			if len(input) < 1 {
				fmt.Println("Usage: <printer_idx> [<job_id>]")
			} else {
				key := input[0]

				if _, ok := monitors[key]; ok {
					if len(input) == 1 {
						monitors[key].SetRegisteredJobId("")
					} else {
						monitors[key].SetRegisteredJobId(input[1])
					}
				} else {
					fmt.Println("Error: Printer not found!!")
				}
			}
		case s := <-interrupt:
			go server.Shutdown()

			if ctrlConnector != nil {
				go ctrlConnector.Close()
			}

			for _, m := range monitors {
				m.Stop()
			}

			fmt.Println("Got signal:", s)
			return
		}
	}
}

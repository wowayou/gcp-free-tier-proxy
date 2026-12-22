package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"example.com/gcp-free-tier-proxy/hy2-account/internal/subscription"
)

type names []string

func (n *names) String() string { return "account names (repeat --name)" }
func (n *names) Set(value string) error {
	*n = append(*n, value)
	return nil
}

func main() {
	syscall.Umask(0077)
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "ERROR:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: hy2-subscription prepare|refresh|check|serve (independent, read-only; no automatic deployment)")
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	if args[0] == "prepare" {
		var o subscription.PrepareOptions
		var selected names
		flags.StringVar(&o.AccountConfig, "account-config", "/etc/hy2-account/config.json", "existing private account configuration")
		flags.StringVar(&o.CredentialsDir, "credentials-dir", "/root/hy2-credentials", "existing private HY2 exports")
		flags.StringVar(&o.OutputDir, "output-dir", "", "new absolute private preparation directory (never overwrite)")
		flags.StringVar(&o.Listen, "listen", "127.0.0.1:18443", "explicit literal IP and TCP port (default loopback only)")
		flags.StringVar(&o.PublicOrigin, "public-origin", "", "approved HTTPS origin, without a token or path")
		flags.StringVar(&o.Certificate, "certificate", "/etc/hysteria/certs/current/fullchain.cer", "existing validated certificate path")
		flags.StringVar(&o.Key, "key", "/etc/hysteria/certs/current/private.key", "existing validated private key path")
		flags.Var(&selected, "name", "account to include; repeat for each approved account")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if flags.NArg() != 0 {
			return errors.New("unexpected preparation arguments")
		}
		o.Names = selected
		paths, err := subscription.Prepare(o)
		if err != nil {
			return err
		}
		for _, path := range paths {
			fmt.Println("Private preparation file:", path)
		}
		fmt.Println("Prepared only: no listener, firewall, account or service changes")
		return nil
	}
	if args[0] != "serve" && args[0] != "check" && args[0] != "refresh" {
		return errors.New("usage: hy2-subscription prepare|refresh|check|serve")
	}
	cfgPath := flags.String("config", "/etc/hy2-subscription/config.json", "private subscription configuration")
	var public bool
	var credentialsDir, outputDir string
	if args[0] == "refresh" {
		flags.StringVar(&credentialsDir, "credentials-dir", "/root/hy2-credentials", "current private HY2 exports")
		flags.StringVar(&outputDir, "output-dir", "", "new private candidate directory; preserve subscription URLs")
	}
	if args[0] == "serve" {
		flags.BoolVar(&public, "allow-public-listen", false, "explicit approval to bind a non-loopback address; does not open a firewall")
	}
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected subscription arguments")
	}
	cfg, err := subscription.LoadConfig(*cfgPath)
	if err != nil {
		return err
	}
	if args[0] == "refresh" {
		paths, err := subscription.Refresh(cfg, credentialsDir, outputDir)
		if err != nil {
			return err
		}
		for _, path := range paths {
			fmt.Println("Private candidate file:", path)
		}
		fmt.Println("Prepared only: subscription URLs preserved; no account or service changes")
		return nil
	}
	if args[0] == "check" {
		if err := subscription.Check(cfg); err != nil {
			return err
		}
		fmt.Println("Configuration and TLS SAN/key/validity checks passed (offline; client access not verified)")
		return nil
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	return subscription.Serve(ctx, cfg, public)
}

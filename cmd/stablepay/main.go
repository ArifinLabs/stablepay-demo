// Command stablepay runs the demo payment service.
//
//	stablepay migrate      apply database migrations
//	stablepay api          serve the REST API and checkout page
//	stablepay watcher      follow the chain and deliver webhooks
//	stablepay reconcile    compare the ledger with on-chain balances (exit 1 on mismatch)
//	stablepay keys xpub    print the account xpub for HD_MNEMONIC (setup only)
//
// All configuration comes from environment variables; see .env.example.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/ArifinLabs/stablepay-demo/internal/api"
	"github.com/ArifinLabs/stablepay-demo/internal/chain/evm"
	"github.com/ArifinLabs/stablepay-demo/internal/config"
	"github.com/ArifinLabs/stablepay-demo/internal/hdwallet"
	"github.com/ArifinLabs/stablepay-demo/internal/reconcile"
	"github.com/ArifinLabs/stablepay-demo/internal/store"
	"github.com/ArifinLabs/stablepay-demo/internal/watcher"
	"github.com/ArifinLabs/stablepay-demo/internal/webhook"
)

const usage = `usage: stablepay <command>

commands:
  migrate     apply database migrations
  api         serve the REST API and checkout page
  watcher     follow the chain and deliver webhooks
  reconcile   compare ledger balances with on-chain balances
  keys xpub   print the account xpub (m/44'/60'/0') for HD_MNEMONIC
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := config.Load(nil)
	log := newLogger(cfg.LogLevel)
	if err == nil {
		err = run(ctx, os.Args[1:], cfg, log)
	}
	if err != nil {
		log.Error("stablepay: " + err.Error())
		os.Exit(1)
	}
}

func newLogger(level string) *slog.Logger {
	var l slog.Level
	_ = l.UnmarshalText([]byte(level))
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: l}))
}

func run(ctx context.Context, args []string, cfg config.Config, log *slog.Logger) error {
	switch args[0] {
	case "migrate":
		return migrate(ctx, cfg, log)
	case "api":
		return runAPI(ctx, cfg, log)
	case "watcher":
		return runWatcher(ctx, cfg, log)
	case "reconcile":
		return runReconcile(ctx, cfg)
	case "keys":
		if len(args) == 2 && args[1] == "xpub" {
			xpub, err := hdwallet.AccountXpubFromMnemonic(os.Getenv("HD_MNEMONIC"), os.Getenv("HD_PASSPHRASE"))
			if err != nil {
				return err
			}
			fmt.Println(xpub)
			return nil
		}
	}
	fmt.Fprint(os.Stderr, usage)
	os.Exit(2)
	return nil
}

func openStore(ctx context.Context, cfg config.Config, log *slog.Logger) (*store.Store, error) {
	var st *store.Store
	var err error
	// Postgres may still be starting under docker compose.
	for i := 0; i < 30; i++ {
		if st, err = store.Open(ctx, cfg.DatabaseURL); err == nil {
			break
		}
		log.Info("waiting for database", "err", err)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
	if err != nil {
		return nil, err
	}
	applied, err := st.Migrate(ctx)
	if err != nil {
		st.Close()
		return nil, err
	}
	if len(applied) > 0 {
		log.Info("migrations applied", "versions", applied)
	}
	return st, nil
}

func migrate(ctx context.Context, cfg config.Config, log *slog.Logger) error {
	if err := cfg.Require("DATABASE_URL"); err != nil {
		return err
	}
	st, err := openStore(ctx, cfg, log)
	if err != nil {
		return err
	}
	st.Close()
	return nil
}

// connect opens the database and the chain, and registers the configured
// tokens with decimals read from their contracts.
func connect(ctx context.Context, cfg config.Config, log *slog.Logger) (*store.Store, *evm.Client, []store.Token, error) {
	if err := cfg.Require("DATABASE_URL", "RPC_URL", "TOKENS"); err != nil {
		return nil, nil, nil, err
	}
	st, err := openStore(ctx, cfg, log)
	if err != nil {
		return nil, nil, nil, err
	}
	var c *evm.Client
	for i := 0; i < 30; i++ {
		if c, err = evm.Dial(ctx, cfg.RPCURL); err == nil {
			break
		}
		log.Info("waiting for RPC", "err", err)
		select {
		case <-ctx.Done():
			return nil, nil, nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
	if err != nil {
		st.Close()
		return nil, nil, nil, err
	}
	var tokens []store.Token
	for _, spec := range cfg.Tokens {
		contract, err := evm.Canonical(spec.Contract)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("TOKENS %s: %w", spec.Symbol, err)
		}
		dec, err := c.Decimals(ctx, contract)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("TOKENS %s: %w (is it deployed on chain %d?)", spec.Symbol, err, c.ChainID())
		}
		t := store.Token{ID: c.ID() + ":" + spec.Symbol, Chain: c.ID(), Symbol: spec.Symbol, Contract: contract, Decimals: dec}
		if err := st.Q().UpsertToken(ctx, t); err != nil {
			return nil, nil, nil, err
		}
		tokens = append(tokens, t)
	}
	log.Info("connected", "chain", c.ID(), "tokens", len(tokens))
	return st, c, tokens, nil
}

func runAPI(ctx context.Context, cfg config.Config, log *slog.Logger) error {
	if err := cfg.Require("HD_XPUB", "ADMIN_TOKEN"); err != nil {
		return err
	}
	deriver, err := hdwallet.NewEVM(cfg.HDXpub)
	if err != nil {
		return err
	}
	st, c, tokens, err := connect(ctx, cfg, log)
	if err != nil {
		return err
	}
	defer st.Close()
	c.Close() // the API only needed the chain ID and token decimals

	srv := &http.Server{
		Addr: cfg.HTTPAddr,
		Handler: api.New(st, deriver, tokens, api.Config{
			AdminToken: cfg.AdminToken, PublicBaseURL: cfg.PublicBaseURL,
			DefaultExpiry: cfg.DefaultExpiry, MaxExpiry: cfg.MaxExpiry,
		}, log).Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
	}
	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		log.Info("api listening", "addr", cfg.HTTPAddr, "public_url", cfg.PublicBaseURL)
		if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	})
	g.Go(func() error {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutdown)
	})
	return g.Wait()
}

func runWatcher(ctx context.Context, cfg config.Config, log *slog.Logger) error {
	st, c, tokens, err := connect(ctx, cfg, log)
	if err != nil {
		return err
	}
	defer st.Close()
	defer c.Close()
	w, err := watcher.New(c, st, tokens, watcher.Config{
		Confirmations: cfg.Confirmations, ReorgWindow: cfg.ReorgWindow, BatchSize: cfg.BatchSize,
		PollInterval: cfg.PollInterval, StartBlock: cfg.StartBlock,
	}, log)
	if err != nil {
		return err
	}
	log.Info("watcher starting", "confirmations", cfg.Confirmations, "reorg_window", cfg.ReorgWindow)
	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error { return w.Run(ctx) })
	g.Go(func() error { return webhook.NewDispatcher(st, log).Run(ctx) })
	return g.Wait()
}

func runReconcile(ctx context.Context, cfg config.Config) error {
	quiet := newLogger("warn")
	st, c, tokens, err := connect(ctx, cfg, quiet)
	if err != nil {
		return err
	}
	defer st.Close()
	defer c.Close()
	r, err := reconcile.Run(ctx, c, st.Q(), tokens, cfg.Confirmations)
	if err != nil {
		return err
	}
	if err := r.Write(os.Stdout); err != nil {
		return err
	}
	if !r.OK() {
		return errors.New("reconciliation found " + strings.TrimSpace(fmt.Sprint(r.Mismatches)) + " mismatches")
	}
	return nil
}

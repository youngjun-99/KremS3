// Command krems3 is a tiered S3 gateway: new data lives on a hot backend
// (Cloudflare R2), and data that has gone cold moves to cold backends (OCI
// Object Storage), all behind one S3 endpoint.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/youngjun-99/krems3/internal/app"
	"github.com/youngjun-99/krems3/internal/config"
	"github.com/youngjun-99/krems3/internal/console"
	"github.com/youngjun-99/krems3/internal/syncer"
)

var version = "dev"

func usage() {
	fmt.Fprintf(os.Stderr, `usage: krems3 <command> [-config krems3.yaml]

commands:
  serve         run the S3 gateway (and the admin console, see console.listen)
  sync          compare backend buckets with the database
                  -backend NAME  only this backend
                  -apply         queue orphans for deletion, import lost objects, recompute usage
                  -v             list every finding
  check-config  load and validate the config, then exit
  version       print the version
`)
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd := os.Args[1]
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	cfgPath := fs.String("config", "krems3.yaml", "config file")
	only := fs.String("backend", "", "sync: only this backend")
	apply := fs.Bool("apply", false, "sync: repair what it finds")
	verbose := fs.Bool("v", false, "sync: list every finding")
	fs.Parse(os.Args[2:])

	switch cmd {
	case "version":
		fmt.Println(version)
	case "check-config":
		if _, err := config.Load(*cfgPath); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("ok")
	case "sync":
		if err := runSync(*cfgPath, *only, *apply, *verbose); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	case "serve":
		if err := serve(*cfgPath); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	default:
		usage()
		os.Exit(2)
	}
}

func serve(cfgPath string) error {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	level := slog.LevelInfo
	if cfg.Log.Level != "" {
		if err := level.UnmarshalText([]byte(cfg.Log.Level)); err != nil {
			return fmt.Errorf("log.level: %w", err)
		}
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	started := time.Now()
	a, err := app.New(ctx, cfg, log, nil)
	if err != nil {
		return err
	}
	defer a.Close()

	servers := []*http.Server{{
		Addr:              cfg.Listen,
		Handler:           a.Gateway,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}}
	if cfg.Console.Enabled() {
		c, err := console.New(ctx, console.Options{
			Config: cfg, Store: a.Store, Budget: a.Budget, Gateway: a.Gateway,
			Version: version, StartedAt: started, Logger: log, WakeJobs: a.Jobs.Wake,
		})
		if err != nil {
			return err
		}
		servers = append(servers, &http.Server{
			Addr:              cfg.Console.Listen,
			Handler:           c,
			ReadHeaderTimeout: 30 * time.Second,
			IdleTimeout:       2 * time.Minute,
		})
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())
	wait := a.RunBackground(bgCtx)

	errc := make(chan error, len(servers))
	for _, srv := range servers {
		go func() { errc <- srv.ListenAndServe() }()
	}
	log.Info("krems3 listening", "addr", cfg.Listen, "version", version, "database", a.Store.Dialect().String())
	if cfg.Console.Enabled() {
		log.Info("console listening", "addr", cfg.Console.Listen)
	} else {
		log.Info("console off")
	}

	var failed error
	select {
	case failed = <-errc:
		log.Error("listener failed", "err", failed)
	case <-ctx.Done():
	}
	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, srv := range servers {
		if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("shutdown", "addr", srv.Addr, "err", err)
		}
	}
	bgCancel()
	wait()
	return failed
}

func runSync(cfgPath, only string, apply, verbose bool) error {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	a, err := app.New(ctx, cfg, log, nil)
	if err != nil {
		return err
	}
	defer a.Close()
	defer a.Budget.Flush(context.Background())

	sy := &syncer.Syncer{Store: a.Store, Budget: a.Budget, Backends: a.Backends, Apply: apply,
		Progress: func(b string, n int) { fmt.Fprintf(os.Stderr, "\r%s: %d listed", b, n) }}
	reports, err := sy.Run(ctx, only)
	fmt.Fprintln(os.Stderr)
	for _, r := range reports {
		lost := "lost"
		if r.Applied {
			lost = "imported"
		}
		fmt.Printf("%s: scanned %d, ok %d, pending %d, orphans %d, conflicts %d, %s %d, missing %d, foreign %d\n",
			r.Backend, r.Scanned, r.OK, r.Pending, len(r.Orphans), len(r.Conflicts), lost, len(r.Imported), len(r.Missing), len(r.Foreign))
		show := func(label string, n int, line func(int) string) {
			for i := 0; i < n; i++ {
				if !verbose && i == 20 {
					fmt.Printf("  ... %d more %s (use -v)\n", n-i, label)
					return
				}
				fmt.Printf("  %-9s %s\n", label, line(i))
			}
		}
		show("orphan", len(r.Orphans), func(i int) string { return fmt.Sprintf("%s (%d bytes)", r.Orphans[i].Path, r.Orphans[i].Size) })
		show("conflict", len(r.Conflicts), func(i int) string {
			return r.Conflicts[i].Path + " (newer than the copy the database points at; left alone)"
		})
		show(lost, len(r.Imported), func(i int) string {
			return r.Imported[i].Bucket + "/" + r.Imported[i].Key + " -> " + r.Imported[i].Path
		})
		show("missing", len(r.Missing), func(i int) string {
			return fmt.Sprintf("%s/%s -> %s (bytes not on the backend)", r.Missing[i].Bucket, r.Missing[i].Key, r.Missing[i].Path)
		})
		show("foreign", len(r.Foreign), func(i int) string { return r.Foreign[i] })
	}
	if err != nil {
		return err
	}
	if !apply {
		fmt.Println("dry run: nothing changed (add -apply to repair)")
		return nil
	}
	res, err := a.Jobs.RunOnce(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("applied: deleted %d orphan copies now, %d left queued for retry\n", res.Done, res.Retried)
	return nil
}

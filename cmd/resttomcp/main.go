package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"
)

// version is set at release time with -ldflags "-X main.version=...".
var version = "dev"

//go:embed default_config.yaml
var defaultConfig []byte

const usage = `usage:
  resttomcp serve [--config tools.yaml] [--listen addr]
  resttomcp check [--config tools.yaml]

If the config file does not exist, serve and check write a default one first.`

func main() {
	if len(os.Args) < 2 || !slices.Contains([]string{"serve", "check"}, os.Args[1]) {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	fs := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	path := fs.String("config", "tools.yaml", "path to the YAML config")
	listen := fs.String("listen", "", "listen address, overrides the config")
	fs.Parse(os.Args[2:])

	if err := ensureConfig(*path); err != nil {
		log.Fatal(err)
	}
	cfg, err := LoadConfig(*path)
	if err != nil {
		log.Fatal(err)
	}
	if *listen != "" {
		cfg.Server.Listen = *listen
	}
	rt, err := NewRuntime(cfg)
	if err != nil {
		log.Fatal(err)
	}
	if rt.Log, err = NewRequestLog(os.Stdout, os.Getenv); err != nil {
		log.Fatal(err)
	}
	warnHidden(cfg)
	if os.Args[1] == "check" {
		check(rt)
		return
	}
	if err := serve(rt); err != nil {
		log.Fatal(err)
	}
}

// warnHidden flags tools no profile can use. They are left out of tools/list
// and cannot be called, which is easy to miss when a config is edited.
func warnHidden(c *Config) {
	for _, name := range c.Hidden() {
		log.Printf("ERROR: tool %q lists no profiles, so no agent can see or call it; add a profiles list (for example %q) to expose it", name, DefaultProfile)
	}
}

func ensureConfig(path string) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.WriteFile(path, defaultConfig, 0o644); err != nil {
		return fmt.Errorf("no config at %s and could not create one: %w", path, err)
	}
	log.Printf("no config found, wrote a default one to %s (edit it to define your tools)", path)
	return nil
}

func check(rt *Runtime) {
	names := make([]string, 0, len(rt.Tools))
	for n := range rt.Tools {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		b, _ := json.MarshalIndent(rt.Tools[n].Cfg.inputSchema(), "  ", "  ")
		profiles := "none (hidden)"
		if ps := rt.Tools[n].Cfg.Profiles; len(ps) > 0 {
			profiles = strings.Join(ps, ", ")
		}
		fmt.Printf("tool %s (profiles: %s)\n  %s\n", n, profiles, b)
	}
	fmt.Printf("ok: %d tool(s), %d hidden\n", len(names), len(rt.Cfg.Hidden()))
}

func serve(rt *Runtime) error {
	addr := rt.Cfg.Server.Listen
	if err := checkAuth(addr, len(rt.tokens) > 0 || rt.oauth != nil, rt.Cfg.Server.UnsafeNoAuth); err != nil {
		return err
	}
	if rt.Cfg.Server.UnsafeNoAuth && needsToken(addr) {
		log.Printf("WARNING: server.unsafe_no_auth is set, so anyone who can reach %s can call every tool without a token; only use this behind something that authenticates callers", addr)
	}
	srv := &http.Server{Addr: addr, Handler: rt.Handler(), ReadHeaderTimeout: 10 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shut, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(shut)
	}()
	log.Printf("resttomcp %s serving %d tool(s) at http://%s/mcp", version, len(rt.Tools), addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

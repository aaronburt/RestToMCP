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

var version = "dev"

//go:embed default_config.yaml
var defaultConfig []byte

const usage = `usage:
  resttomcp serve [--config tools.yaml] [--listen addr]
  resttomcp check [--config tools.yaml] [--tool name [--args '{"key":"value"}']]
  resttomcp keygen
  resttomcp encrypt [--config tools.yaml] [--out tools.enc] [--key-file tools.key] [--version N]
  resttomcp decrypt [--config tools.enc]

encrypt needs a key: it uses RESTTOMCP_SERVERLESS_KEY if set, else reads
--key-file, and if that file is missing it makes a new key and saves it there.

--config may also be an https URL or a .enc file holding a config made with
encrypt. The server then needs RESTTOMCP_SERVERLESS_KEY, polls for newer
versions and applies them live (for hosts such as Cloud Run with no disk).
Otherwise, if the config file does not exist, serve and check write a default.

check --tool NAME is a dry run: it shows the exact request that tool would send
for --args, with secrets shown as {{ secrets.NAME }}, and calls nothing.`

func main() {
	if len(os.Args) < 2 || !slices.Contains([]string{"serve", "check", "keygen", "encrypt", "decrypt"}, os.Args[1]) {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	fs := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	path := fs.String("config", "tools.yaml", "path to the YAML config")
	listen := fs.String("listen", "", "listen address, overrides the config")
	out := fs.String("out", "tools.enc", "encrypt: where to write the encrypted config")
	tool := fs.String("tool", "", "check: dry run this tool, showing the request it would send")
	toolArgs := fs.String("args", "", "check: JSON object of arguments for --tool")
	keyFile := fs.String("key-file", "tools.key", "encrypt: key file used when "+envKey+" is not set; created with a new key if missing")
	ver := fs.Uint64("version", 0, "encrypt: version to publish as (default: the current time, so it only grows)")
	fs.Parse(os.Args[2:])
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "unexpected argument(s): %s\n\n%s\n", strings.Join(fs.Args(), " "), usage)
		os.Exit(2)
	}

	switch os.Args[1] {
	case "keygen":
		fatal(runKeygen())
		return
	case "encrypt":
		fatal(runEncrypt(*path, *out, *keyFile, *ver, os.Getenv))
		return
	case "decrypt":
		fatal(runDecrypt(*path, os.Getenv))
		return
	}

	var src *encSource
	var cfg *Config
	var version uint64
	var err error
	if isEncryptedSpec(*path) {
		if src, err = newEncSource(*path, os.Getenv); err != nil {
			log.Fatal(err)
		}
		var data []byte
		if data, version, err = src.Fetch(); err != nil {
			log.Fatal(err)
		}
		cfg, err = ParseConfig(data, *path)
	} else {
		if err := ensureConfig(*path); err != nil {
			log.Fatal(err)
		}
		cfg, err = LoadConfig(*path)
	}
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
		if *tool != "" {
			fatal(dryRun(os.Stdout, rt, *tool, *toolArgs))
			return
		}
		if *toolArgs != "" {
			log.Fatal("--args needs --tool")
		}
		check(rt)
		return
	}
	if err := serve(rt, src, version); err != nil {
		log.Fatal(err)
	}
}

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
		r := rt.Tools[n].Cfg.Request
		fmt.Printf("tool %s (profiles: %s)\n  calls %s %s\n  %s\n", n, profiles, r.Method, r.URL, b)
	}
	fmt.Printf("ok: %d tool(s), %d hidden\n", len(names), len(rt.Cfg.Hidden()))
}

func serve(rt *Runtime, src *encSource, cfgVersion uint64) error {
	addr := rt.Cfg.Server.Listen
	if err := checkAuth(addr, len(rt.tokens) > 0 || rt.oauth != nil, rt.Cfg.Server.UnsafeNoAuth); err != nil {
		return err
	}
	if rt.Cfg.Server.UnsafeNoAuth && needsToken(addr) {
		log.Printf("WARNING: server.unsafe_no_auth is set, so anyone who can reach %s can call every tool without a token; only use this behind something that authenticates callers", addr)
	}
	live := NewLive(rt, src, cfgVersion)
	srv := &http.Server{
		Addr:              addr,
		Handler:           live,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if src != nil {
		go live.Watch(ctx.Done())
		log.Printf("config is encrypted (version %d); checking %s for newer versions every %s", cfgVersion, src.spec, src.poll)
	}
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

func fatal(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

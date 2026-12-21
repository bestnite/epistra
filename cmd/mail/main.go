// Command mail runs the single-owner webmail server.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	_ "time/tzdata"

	"mail/internal/api"
	"mail/internal/app"
	"mail/web"
)

// version is overridden at build time with -ldflags "-X main.version=...".
var version = "dev"

func defaultConfigDir() string {
	if dir, err := os.UserConfigDir(); err == nil && dir != "" {
		return filepath.Join(dir, "mail")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".config", "mail")
	}
	return ".config/mail"
}

func main() {
	log.SetFlags(log.LstdFlags | log.LUTC)
	log.SetOutput(os.Stderr)

	configDir := flag.String("config-dir", defaultConfigDir(), "configuration directory for profile.json and master.key")
	listen := flag.String("listen", "", "initial listen address for an uninitialized installation (host:port)")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Printf("epistra %s\n", version)
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	log.Printf("epistra %s starting", version)
	rt, err := app.NewRuntime(ctx, app.Options{
		ConfigDir: *configDir,
		Version:   version,
		Stdout:    os.Stdout,
	})
	if err != nil {
		log.Printf("startup failed: %v", err)
		os.Exit(1)
	}

	apiServer := api.NewServerWithAssets(rt, web.Dist())
	if err := rt.StartHTTP(ctx, apiServer.Handler(), *listen); err != nil {
		_ = rt.Close()
		log.Printf("listener failed: %v", err)
		os.Exit(1)
	}
	if cur, ok := rt.Listener().Current(); ok {
		log.Printf("listening on %s", listenLogAddress(cur.Host, cur.Port))
	}
	switch {
	case !rt.Initialized():
		log.Printf("setup required: enter the setup code from the console")
	case rt.Ready():
		log.Printf("ready")
	default:
		log.Printf("degraded: %s", rt.InitError())
	}

	<-ctx.Done()
	stop()
	if err := rt.Close(); err != nil {
		log.Printf("shutdown failed: %v", err)
	}
	log.Printf("stopped")
}

// listenLogAddress formats the bound address for the startup log without
// replacing wildcard or empty hosts with loopback.
func listenLogAddress(host string, port int) string {
	return net.JoinHostPort(host, strconv.Itoa(port))
}

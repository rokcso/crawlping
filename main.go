// crawlping is a self-hosted IndexNow submitter.
//
// Sites deployed on Cloudflare call it from their own code; it forwards the
// URLs to api.indexnow.org from the machine it runs on, so the egress IP is
// yours rather than a shared platform address.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

var version = "dev"

const configEnv = "CRAWL_PING_CONFIG"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	var err error

	switch os.Args[1] {
	case "init":
		err = cmdInit(os.Args[2:])
	case "serve":
		err = cmdServe(os.Args[2:])
	case "site":
		err = cmdSite(os.Args[2:])
	case "doctor":
		err = cmdDoctor(os.Args[2:])
	case "admin":
		err = cmdAdmin(os.Args[2:])
	case "check":
		err = cmdCheck(os.Args[2:], os.Stdout)
	case "healthcheck":
		err = cmdHealthcheck(os.Args[2:])
	case "version", "-version", "--version":
		fmt.Println(version)
	case "help", "-h", "--help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", os.Args[1])
		usage()
		os.Exit(2)
	}

	if err != nil {
		fmt.Fprintln(os.Stderr, "crawlping:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, usageText())
}

func usageText() string {
	return fmt.Sprintf(`crawlping %s - submit URLs to IndexNow from your own machine

Usage:
  crawlping init         [-dir path] [-host hostname] [-shape docker|binary|tunnel]
                                          write config.yaml and <key>.txt, then print the next steps
  crawlping serve        [-config path]   run the HTTP API
  crawlping site add     [-host hostname] [-key key] [-token token] [-keydir path] [-config path]
                                          add a site, generate its key, write the key file
  crawlping site rm      -host hostname [-config path]
                                          remove a site; the key file is left alone
  crawlping site list    [-config path]   every configured site, token masked
  crawlping check        [-config path]   verify every configured key file
  crawlping doctor       [-config path]   the whole deployment: config, port, egress, keys
  crawlping admin set-password [-config path]
                                          set the web panel's password; reads it without echo
  crawlping healthcheck  [-addr host:port] [-config path]
                                          exit 0 when the local API answers
  crawlping version

The config path defaults to $%s, then ./config.yaml.

init needs -host; every other flag has a default. It refuses to replace an
existing config.yaml or key file without -force. -shape decides the one line
that costs the most to get wrong: docker (the default) binds 0.0.0.0:8080,
because Docker forwards a published port to the container's eth0 and never to
its loopback; binary and tunnel bind 127.0.0.1:8080, where no port is
published.

serve reloads its config on SIGHUP, which is how a site is added without a
restart: crawlping site add -host example.com, then docker kill -s HUP crawlping.
A config that does not load is refused and the running one keeps serving.

site add writes the config atomically and keeps its mode, generates the key and
the token when they are not given, and writes <key>.txt next to the config. It
runs as the uid that owns the file - in a container that means
--user "$(id -u):$(id -g)" - or what it writes will not be readable by the
service. The key file still has to be deployed to the site: that is the one step
no command here can do for you.

admin is the web panel, and set-password is the only thing it does for now: the
first password has to be set from a shell, because a first-run page that accepts
the first password it is given can be claimed by whoever reaches it first, and
this panel holds every site token. The panel needs db_path in the config - that is
where the password hash and the session key live - and admin_listen decides the
address it answers on, on its own listener so the port Workers call never serves
HTML.

healthcheck precedence: -addr wins when it is given. The address is dialed as
is and the config file is never read, so a healthcheck still describes the
running process after someone edits config.yaml underneath it. Without -addr
the listen address comes from the config file.
`, version, configEnv)
}

// The HTTP server's timeouts. Only serverWriteTimeout has arithmetic behind it,
// and it is derived from the two numbers in other files that decide how long an
// answerable request may take.
const (
	// serverReadHeaderTimeout bounds the request line and the headers, so a
	// client that opens a connection and then says nothing cannot hold it.
	serverReadHeaderTimeout = 5 * time.Second
	// serverReadTimeout bounds reading the request: headers included, and it is
	// the first term of serverWriteTimeout below.
	serverReadTimeout = 15 * time.Second
	// serverWriteTimeout bounds the time from the end of the request headers to
	// the last byte of the response, so it wraps work that has nothing to do
	// with writing: the body read (serverReadTimeout, 15s), then the wait for an
	// engine slot (inFlightWait, 2s), then the engine call itself (engineTimeout,
	// 15s). That sum is 32s, so this is 40s rather than 30s: at 30s a slow body
	// plus a slow engine had the connection closed mid-write, which turned an
	// overloaded or engine_error the caller could act on into a dropped
	// connection. It is derived from those three, so raising any of them means
	// raising this one; timeout_test.go pins the sum.
	serverWriteTimeout = 40 * time.Second
	// serverIdleTimeout bounds a kept-alive connection between two requests, so a
	// caller that submits in bursts does not pay for a handshake every time.
	serverIdleTimeout = 60 * time.Second
)

func cmdServe(args []string) error {
	configPath := configFlag("serve", args)

	// Read and parse separately, so the bytes this process was built from are in
	// hand: a reload compares them against the file, which is how a container
	// reading a pinned inode gets told what is wrong instead of reloading the
	// same config in silence.
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return fmt.Errorf("read config: %w", err)
	}
	cfg, err := parseConfig(raw)
	if err != nil {
		return err
	}

	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(log)

	srv := newServerWithSource(cfg, newIndexNowClient(cfg.IndexNowEndpoint), log, raw)

	// The ledger is opened here and not in the server's constructor, because a
	// database that will not open is not a reason to refuse to serve: forwarding
	// is the product and history is the audit. A failure is logged once, loudly
	// enough to be found, and /history answers no_ledger from then on instead of
	// pretending the site never submitted anything.
	if cfg.DBPath != "" {
		opened, err := openLedger(cfg.DBPath, time.Duration(cfg.HistoryDays)*24*time.Hour, log)
		if err != nil {
			log.Warn("submission ledger unavailable, serving without history",
				"path", cfg.DBPath, "error", err)
		} else {
			defer opened.close()
			srv.ledger = opened
			log.Info("submission ledger open",
				"path", cfg.DBPath, "history_days", cfg.HistoryDays)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// SIGHUP reloads the config file, which is how a site is added without a
	// restart. It is deliberately not a file watcher: a signal is something the
	// operator sends on purpose, and it arrives after the write is complete
	// rather than in the middle of one. `docker kill -s HUP crawlping` is the
	// whole interface.
	hangup := make(chan os.Signal, 1)
	signal.Notify(hangup, syscall.SIGHUP)
	defer signal.Stop(hangup)

	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-hangup:
				if err := srv.reload(ctx, configPath); err != nil {
					// The running config keeps serving: a typo in a file that a
					// Worker is already calling must not be able to take the API
					// down. The error names the file and what is wrong with it.
					log.Error("config reload failed, keeping the running config", "error", err)
				}
			}
		}
	}()

	// Addr is deliberately absent: the socket comes from net.Listen below, so
	// there is one place that decides what is bound and one place that can fail.
	httpServer := &http.Server{
		Handler:           srv.routes(),
		ReadHeaderTimeout: serverReadHeaderTimeout,
		ReadTimeout:       serverReadTimeout,
		WriteTimeout:      serverWriteTimeout,
		IdleTimeout:       serverIdleTimeout,
	}

	// Bind before any network check runs. net.Listen returns at once, so a port
	// that is already taken still fails loudly here instead of surfacing from a
	// goroutine, and the process is reachable as soon as this line is done.
	listener, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}

	listenErr := make(chan error, 1)

	go func() {
		if err := httpServer.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			listenErr <- err
		}
	}()

	log.Info("listening", "addr", listener.Addr().String(), "sites", len(cfg.Sites), "version", version)

	// The admin panel, on its own listener. A panel that cannot be built is a
	// template that does not compile, which is a build mistake rather than a
	// deployment one - so it stops the process here instead of surfacing as a 500
	// the first time somebody opens it. The API listener is already up, so the
	// error names the panel and nothing else.
	var adminServer *http.Server

	if cfg.AdminListen != "" {
		panel, err := newUI(srv, log)
		if err != nil {
			return fmt.Errorf("the admin panel could not be built: %w", err)
		}

		adminListener, err := net.Listen("tcp", cfg.AdminListen)
		if err != nil {
			return fmt.Errorf("admin_listen %s: %w", cfg.AdminListen, err)
		}

		adminServer = &http.Server{
			Handler:           panel.routes(),
			ReadHeaderTimeout: serverReadHeaderTimeout,
			ReadTimeout:       serverReadTimeout,
			WriteTimeout:      serverWriteTimeout,
			IdleTimeout:       serverIdleTimeout,
		}

		go func() {
			if err := adminServer.Serve(adminListener); err != nil && !errors.Is(err, http.ErrServerClosed) {
				listenErr <- fmt.Errorf("admin listener: %w", err)
			}
		}()

		log.Info("admin panel listening", "addr", adminListener.Addr().String())
	}

	// Key verification runs after the listener and in the background. Each check
	// may take up to 10s, so doing this first used to delay the first byte by
	// seconds-to-minutes on a slow-but-normal start. A bad key file is reported
	// and reflected in /health, but it does not stop the process: the origin may
	// simply be down, and restarting would not help.
	go srv.verifyAll(ctx)

	select {
	case err := <-listenErr:
		return err
	case <-ctx.Done():
	}

	log.Info("shutting down")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if adminServer != nil {
		// Closed alongside the API so a shutdown does not leave a panel serving a
		// process that has stopped accepting submissions.
		if err := adminServer.Shutdown(shutdownCtx); err != nil {
			log.Warn("admin panel did not shut down cleanly", "error", err)
		}
	}

	return httpServer.Shutdown(shutdownCtx)
}

// checkSiteTimeout bounds one key-file check made by the check subcommand. It is
// a variable rather than a constant for the same reason randReader is: a test
// cannot otherwise reach the timeout path without spending the whole budget, so
// the unreachable case would only ever be exercised against a refused
// connection. Production never writes it.
var checkSiteTimeout = 15 * time.Second

func cmdCheck(args []string, out io.Writer) error {
	configPath := configFlag("check", args)

	cfg, err := loadConfig(configPath)
	if err != nil {
		return err
	}

	client := newIndexNowClient(cfg.IndexNowEndpoint)

	failed := 0
	unknown := 0

	for _, site := range cfg.Sites {
		ctx, cancel := context.WithTimeout(context.Background(), checkSiteTimeout)
		err := client.verifyKey(ctx, site)
		cancel()

		switch keyStateAfterCheck(err) {
		case keyStateVerified:
			fmt.Fprintf(out, "ok    %-32s %s\n", site.Host, site.KeyLocation)
		case keyStateFailed:
			failed++
			fmt.Fprintf(out, "FAIL  %-32s %s\n      %v\n", site.Host, site.KeyLocation, err)
		default:
			// The file was never read, so nothing is known. Reporting this as a
			// failure would blame a key file for an origin that is simply down.
			unknown++
			fmt.Fprintf(out, "????  %-32s %s\n      could not determine: %v\n", site.Host, site.KeyLocation, err)
		}
	}

	switch {
	case failed > 0 && unknown > 0:
		return fmt.Errorf("%d of %d key files failed, %d could not be checked", failed, len(cfg.Sites), unknown)
	case failed > 0:
		return fmt.Errorf("%d of %d key files failed", failed, len(cfg.Sites))
	case unknown > 0:
		return fmt.Errorf("%d of %d key files could not be checked", unknown, len(cfg.Sites))
	}

	return nil
}

func cmdHealthcheck(args []string) error {
	flags := flag.NewFlagSet("healthcheck", flag.ExitOnError)
	addr := flags.String("addr", "", "host:port to probe directly; the config file is not read")
	configPath := flags.String("config", defaultConfigPath(), "path to config.yaml")
	_ = flags.Parse(args)

	// serve reads the config once, at startup. Parsing it here would let the
	// probe drift away from the process it is supposed to describe: an edit to
	// the mounted file changes what this healthcheck looks at, not what the
	// server is listening on. -addr is the way out of that.
	listen := *addr
	if listen == "" {
		cfg, err := loadConfig(*configPath)
		if err != nil {
			return err
		}
		listen = cfg.Listen
	}

	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(localHealthURL(listen))
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("health endpoint returned %d", resp.StatusCode)
	}

	return nil
}

func configFlag(command string, args []string) string {
	flags := flag.NewFlagSet(command, flag.ExitOnError)
	path := flags.String("config", defaultConfigPath(), "path to config.yaml")
	_ = flags.Parse(args)
	return *path
}

func defaultConfigPath() string {
	if path := os.Getenv(configEnv); path != "" {
		return path
	}
	return "config.yaml"
}

// localHealthURL turns the listen address into something the healthcheck
// subcommand can dial from inside the same container.
func localHealthURL(listen string) string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "http://127.0.0.1:8080/health"
	}

	switch host {
	// net.SplitHostPort strips the brackets, so an IPv6 wildcard listen address
	// arrives here as "::" and only that form needs handling.
	case "", "0.0.0.0", "::":
		host = "127.0.0.1"
	}

	return "http://" + net.JoinHostPort(host, port) + "/health"
}

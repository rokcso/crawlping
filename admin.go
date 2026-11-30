package main

// `crawlping admin` is the out-of-band half of the panel: the one thing that
// cannot be done from the browser is the first thing that has to be done before
// the browser is any use.
//
// Setting the password from a terminal rather than from a first-run web form is
// deliberate. A setup page that accepts the first password it is given is a page
// that can be claimed by whoever reaches it first, and this panel holds every
// site token the instance knows. A command that has to be run by someone with a
// shell on the box has no such race.

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/term"
)

func cmdAdmin(args []string) error {
	if len(args) == 0 {
		return errors.New("admin needs a subcommand: set-password")
	}

	switch args[0] {
	case "set-password", "password":
		return cmdAdminSetPassword(args[1:])
	}

	return fmt.Errorf("admin %q is not a subcommand; use set-password", args[0])
}

func cmdAdminSetPassword(args []string) error {
	flags := flag.NewFlagSet("admin set-password", flag.ExitOnError)
	configPath := flags.String("config", defaultConfigPath(), "path to config.yaml")
	_ = flags.Parse(args)

	return runAdminSetPassword(os.Stdin, os.Stdout, *configPath)
}

// runAdminSetPassword takes the password from input and writes its hash.
//
// The password is read twice and compared, because a mistyped password on a
// no-echo prompt is invisible and would lock the operator out of a panel they
// just configured. When input is not a terminal - a pipe, or a test - it is read
// as two plain lines: refusing that would make the command impossible to script,
// and there is nothing to hide from a stream the caller already controls.
func runAdminSetPassword(in io.Reader, out io.Writer, configPath string) error {
	cfg, err := loadConfig(configPath)
	if err != nil {
		return err
	}

	if cfg.DBPath == "" {
		return fmt.Errorf(
			"%s has no db_path; the panel keeps its password hash in the ledger's database, so set db_path first",
			configPath,
		)
	}

	ledger, err := openLedger(cfg.DBPath, historyRetention(cfg), nil)
	if err != nil {
		return fmt.Errorf("open %s: %w", cfg.DBPath, err)
	}
	defer ledger.close()

	password, err := readPassword(in, out, "Password: ")
	if err != nil {
		return err
	}

	confirm, err := readPassword(in, out, "Repeat: ")
	if err != nil {
		return err
	}

	if password != confirm {
		return errors.New("the two passwords do not match; nothing was written")
	}

	hash, err := hashPassword(password)
	if err != nil {
		return err
	}

	if err := ledger.setSetting(settingAdminPassword, hash); err != nil {
		return fmt.Errorf("write the password hash: %w", err)
	}

	// Rotating the session key is what makes the change effective: every cookie
	// signed with the old key stops verifying, so a session opened before the
	// password changed cannot outlive it.
	if err := ledger.setSetting(settingSessionKey, ""); err != nil {
		return fmt.Errorf("reset the session key: %w", err)
	}

	fmt.Fprintf(out, "password set in %s\n", cfg.DBPath)

	if cfg.AdminListen == "" {
		fmt.Fprintf(out, "\nadmin_listen is not set, so the panel is not served. Add it to %s:\n", configPath)
		fmt.Fprintf(out, "  admin_listen: \"127.0.0.1:8081\"\n")
	} else {
		fmt.Fprintf(out, "the panel is at http://%s/admin/login\n", adminURLHost(cfg.AdminListen))
	}

	fmt.Fprintf(out, "\nexisting sessions are now invalid; restart the service so it loads the change\n")

	return nil
}

// readPassword prompts and reads one line without echoing it when input is a
// terminal.
func readPassword(in io.Reader, out io.Writer, prompt string) (string, error) {
	if file, isFile := in.(*os.File); isFile && term.IsTerminal(int(file.Fd())) {
		fmt.Fprint(out, prompt)

		raw, err := term.ReadPassword(int(file.Fd()))
		fmt.Fprintln(out)

		if err != nil {
			return "", fmt.Errorf("read the password: %w", err)
		}

		return string(raw), nil
	}

	// Not a terminal: read one line as it is.
	var line strings.Builder
	buf := make([]byte, 1)
	for {
		n, err := in.Read(buf)
		if n > 0 {
			if buf[0] == '\n' {
				break
			}
			if buf[0] != '\r' {
				line.WriteByte(buf[0])
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) && line.Len() > 0 {
				break
			}
			return "", err
		}
	}

	return line.String(), nil
}

// adminURLHost turns a listen address into something a browser can open, which
// means a wildcard becomes loopback: 0.0.0.0 is a bind address, not a host.
func adminURLHost(listen string) string {
	if strings.HasPrefix(listen, "0.0.0.0:") {
		return "127.0.0.1:" + strings.TrimPrefix(listen, "0.0.0.0:")
	}
	if strings.HasPrefix(listen, ":") {
		return "127.0.0.1" + listen
	}

	return listen
}

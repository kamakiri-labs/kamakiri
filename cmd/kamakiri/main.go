package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/kamakiri-labs/kamakiri/internal/api"
	"github.com/kamakiri-labs/kamakiri/internal/cdn"
	"github.com/kamakiri-labs/kamakiri/internal/cliflags"
	"github.com/kamakiri-labs/kamakiri/internal/config"
	"github.com/kamakiri-labs/kamakiri/internal/core"
	"github.com/kamakiri-labs/kamakiri/internal/deploy"
	"github.com/kamakiri-labs/kamakiri/internal/deploys"
	"github.com/kamakiri-labs/kamakiri/internal/domain"
	"github.com/kamakiri-labs/kamakiri/internal/email"
	"github.com/kamakiri-labs/kamakiri/internal/forms"
	"github.com/kamakiri-labs/kamakiri/internal/freshness"
	"github.com/kamakiri-labs/kamakiri/internal/i18n"
	initcmd "github.com/kamakiri-labs/kamakiri/internal/init"
	"github.com/kamakiri-labs/kamakiri/internal/key"
	"github.com/kamakiri-labs/kamakiri/internal/language"
	"github.com/kamakiri-labs/kamakiri/internal/login"
	"github.com/kamakiri-labs/kamakiri/internal/logout"
	"github.com/kamakiri-labs/kamakiri/internal/rollback"
	"github.com/kamakiri-labs/kamakiri/internal/status"
	"github.com/kamakiri-labs/kamakiri/internal/streamui"
	"github.com/kamakiri-labs/kamakiri/internal/subdomain"
	"github.com/kamakiri-labs/kamakiri/internal/syncwait"
	"github.com/kamakiri-labs/kamakiri/internal/teardown"
	"github.com/kamakiri-labs/kamakiri/internal/upgrade"
	versioncmd "github.com/kamakiri-labs/kamakiri/internal/version"
)

var version = "(dev)"

// nudgeTerminal reports whether the update nudge has a terminal to write to. It
// is a variable rather than a direct call so a test in this package can force it
// on and drive the dispatch end to end; production binds it to the real check
// and nothing else ever reassigns it. Left alone it is also what keeps every
// test that drives the dispatch with buffers silent, since a buffer is not a
// terminal.
var nudgeTerminal = streamui.IsTerminalWriter

const defaultBaseURL = "https://api.kamakiri-labs.jp/cloud"

// app holds the process surface the dispatch reads and writes: the argument
// tail, with the program name already stripped, and the three streams. Taking
// them from a value rather than from the os package is what lets a test drive
// the dispatch with arguments and streams of its own.
type app struct {
	args           []string
	stdin          io.Reader
	stdout, stderr io.Writer
}

// exitRequest is the panic value a.exit raises, carrying the process exit code
// out to run's recover.
type exitRequest int

// exit ends the command with the given code from anywhere in the dispatch. None
// of the helpers that call it has an error return, and each of the ones that
// return anything returns a value its caller needs, so carrying a code out
// through a signature would mean reshaping every one of them and every call
// site. A panic carries it instead: the unwind is immediate, no caller can
// carry on past it by mistake, and it stops at run's recover, which turns the
// code into run's result.
func (a *app) exit(code int) {
	panic(exitRequest(code))
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

// run is the whole dispatch and the seam a test drives in place of the process:
// it takes the argument tail and the three streams instead of reading the os
// package, and reports the exit code instead of calling os.Exit. The result is
// named because the deferred recover below assigns it; an unnamed one could not
// be set from a deferred function, and every helper exit would come out as 0.
func run(args []string, stdin io.Reader, stdout, stderr io.Writer) (code int) {
	a := &app{args: args, stdin: stdin, stdout: stdout, stderr: stderr}

	// The helpers below exit by panicking with an exitRequest, which this turns
	// back into an exit code. Anything else is a genuine runtime panic and is
	// re-raised, so it keeps its stack trace and its exit status. Panic as an
	// exit mechanism is safe on two conditions this file holds to: this recover
	// is the only defer in it, so the unwind skips no cleanup, and none of its
	// functions runs inside another package's frame (no closures over them, no
	// function values of them handed out), so the unwind only ever passes
	// through frames of this file.
	defer func() {
		switch r := recover().(type) {
		case nil:
		case exitRequest:
			code = int(r)
		default:
			panic(r)
		}

		// Only after a command that is exiting 0, and only with a terminal to
		// write to. A command that failed already owns stderr, and a refusal
		// renders upgrade copy of its own; the arm above re-raises before
		// reaching here, so a panicking command never nudges either. Nudge
		// swallows everything, including its own panics, so nothing here can
		// change the code that has just been settled.
		if code == 0 && nudgeTerminal(a.stderr) {
			upgrade.Nudge(a.stderr, version, api.LatestAdvertised())
		}
	}()

	// Ahead of every api.NewClient call below, since each stamps the value
	// current at construction onto the client it returns. A client built before
	// this line states the dev token for its whole life, so a released binary
	// would report itself as an unstamped build for the rest of the command.
	api.SetVersion(version)

	// Ahead of anything that can print, the usage line below included. The
	// saved preference outranks the environment locale the catalog resolved on
	// its own at startup, so a keyed line emitted before this one would render
	// in a language the user has already overridden.
	i18n.Setup(persistedLanguage())

	if len(a.args) < 1 {
		a.printUsage()
		return 1
	}

	// A trailing slash would double the slash in every request path, and the
	// server's deploy address does not accept that for a large upload.
	baseURL := strings.TrimRight(os.Getenv("KAMAKIRI_API_URL"), "/")
	if baseURL == "" {
		baseURL = defaultBaseURL
	}

	switch a.args[0] {
	case "version", "--version", "-v":
		versioncmd.Run(a.stdout, version)
	case "language":
		if err := language.Run(a.args[1:], a.stdout); err != nil {
			fmt.Fprintln(a.stderr, err)
			return 1
		}
	case "upgrade":
		// Placed with the cases that build no API client: an upgrade resolves
		// and downloads from the releases site alone, so it works with no
		// credentials and against a server that has stopped serving this
		// version.
		a.requireNoUpgradeArgs(a.args[1:])
		execPath, err := resolvedExecutable()
		if err != nil {
			// The only error here is the operating system's, with no localized
			// frame of its own, so it takes the prefix that class of error
			// carries everywhere else in this file.
			fmt.Fprintln(a.stderr, i18n.T("cmd.err_prefix"), err)
			return 1
		}
		if err := upgrade.Run(version, execPath, a.stdout); err != nil {
			fmt.Fprintln(a.stderr, err)
			return 1
		}
	case "login":
		var opts login.Options
		for i := 1; i < len(a.args); i++ {
			name, value, hasValue := cliflags.SplitArg(a.args[i])
			switch name {
			case "--name":
				opts.Name, i = a.flagValueOrExit(a.args, i, hasValue, value, "--name", "")
				opts.NameGiven = true
			case "--revoke-others":
				a.requireNoValueOrExit(name, hasValue)
				opts.RevokeOthers = true
			default:
				fmt.Fprintln(a.stderr, i18n.T("cmd.usage_login"))
				fmt.Fprintln(a.stderr, i18n.Tf("cmd.err_unexpected_argument", cliflags.Redact(a.args[i])))
				return 1
			}
		}
		client := api.NewClient(baseURL)
		if err := login.Run(client, a.stdin, a.stdout, opts); err != nil {
			fmt.Fprintln(a.stderr, err)
			return 1
		}
	case "logout":
		if len(a.args) > 1 {
			fmt.Fprintln(a.stderr, i18n.T("cmd.usage_logout"))
			fmt.Fprintln(a.stderr, i18n.Tf("cmd.err_unexpected_argument", cliflags.Redact(a.args[1])))
			return 1
		}
		client := api.NewClient(baseURL)
		// loadAPIKey rather than setAPIKey, because logout needs the credential
		// itself: what it does turns on where the key came from.
		creds, err := a.loadAPIKey(client)
		if err != nil {
			fmt.Fprintln(a.stderr, err)
			return 1
		}
		if err := logout.Run(client, creds, a.stdout); err != nil {
			fmt.Fprintln(a.stderr, err)
			return 1
		}
	case "status":
		var verbose bool
		var recheck bool
		for i := 1; i < len(a.args); i++ {
			name, _, hasValue := cliflags.SplitArg(a.args[i])
			switch name {
			case "--verbose", "-v":
				a.requireNoValueOrExit(name, hasValue)
				verbose = true
			case "--recheck":
				a.requireNoValueOrExit(name, hasValue)
				recheck = true
			default:
				fmt.Fprintln(a.stderr, i18n.T("cmd.usage_status"))
				fmt.Fprintln(a.stderr, i18n.Tf("cmd.err_unexpected_argument", cliflags.Redact(a.args[i])))
				return 1
			}
		}
		client := api.NewClient(baseURL)
		// The page loads the credential for itself and reports what it found, so
		// the load here only arms the client and the stamp; the page's error is
		// the one that decides the exit.
		a.loadAPIKey(client)
		var drift bool
		var err error
		if recheck {
			drift, err = status.RunWithRecheck(a.stdout, a.stderr, version, baseURL, client, verbose)
		} else {
			drift, err = status.Run(a.stdout, version, baseURL, client, verbose)
		}
		// The drift block on the page has the values and the fix; the drift
		// line here is what a script log shows for the exit, so it names the
		// page rather than pointing above. A run can return both, since a
		// failure to describe the key does not stop the page, so the error is
		// printed first and the drift line is not lost behind it.
		if err != nil {
			fmt.Fprintln(a.stderr, err)
		}
		if drift {
			fmt.Fprintln(a.stderr, i18n.T("status.err_drift"))
		}
		if err != nil || drift {
			return 1
		}
	case "init":
		noWait := a.parseNoWait(a.args[1:], i18n.T("cmd.usage_init"))
		client := api.NewClient(baseURL)
		a.setAPIKey(client)
		if err := initcmd.Run(client, noWait, a.stdin, a.stdout); err != nil {
			return a.syncWaitExit(err)
		}
	case "teardown":
		teardownNoWait := a.parseNoWait(a.args[1:], i18n.T("cmd.usage_teardown"))
		client := api.NewClient(baseURL)
		a.setAPIKey(client)
		if err := teardown.Run(client, a.stdin, a.stdout, teardownNoWait); err != nil {
			return a.syncWaitExit(err)
		}
	case "deploy":
		if len(a.args) < 2 {
			fmt.Fprintln(a.stderr, i18n.T("cmd.usage_deploy"))
			return 1
		}
		path := a.args[1]
		deployNoWait := a.parseNoWait(a.args[2:], i18n.T("cmd.usage_deploy"))
		client := api.NewClient(baseURL)
		a.setAPIKey(client)
		a.freshnessExit(deploy.Run(client, path, deployNoWait, a.stdout, a.stderr))
	case "deploys":
		client := api.NewClient(baseURL)
		a.setAPIKey(client)
		if err := deploys.Run(client, a.stdout); err != nil {
			fmt.Fprintln(a.stderr, err)
			return 1
		}
	case "rollback":
		if len(a.args) < 2 {
			fmt.Fprintln(a.stderr, i18n.T("cmd.usage_rollback"))
			return 1
		}
		deployID := a.args[1]
		rollbackNoWait := a.parseNoWait(a.args[2:], i18n.T("cmd.usage_rollback"))
		client := api.NewClient(baseURL)
		a.setAPIKey(client)
		a.freshnessExit(rollback.Run(client, deployID, rollbackNoWait, a.stdout, a.stderr))
	case "cdn":
		client := api.NewClient(baseURL)
		a.setAPIKey(client)
		if len(a.args) < 2 {
			if err := cdn.Status(client, a.stdout); err != nil {
				fmt.Fprintln(a.stderr, err)
				return 1
			}
		} else {
			switch a.args[1] {
			case "status":
				// An explicit alias for the bare `kamakiri cdn` view: someone
				// who reaches for `cdn status` should not hit an error.
				a.requireNoExtraCDNArgs(a.args[2:])
				if err := cdn.Status(client, a.stdout); err != nil {
					fmt.Fprintln(a.stderr, err)
					return 1
				}
			case "cloudflare":
				noWait, extras := a.splitCDNNoWait(a.args[2:])
				a.requireNoExtraCDNArgs(extras)
				a.cdnExit(cdn.SetMode(client, "cloudflare", noWait, a.stdout))
			case "none":
				noWait, extras := a.splitCDNNoWait(a.args[2:])
				a.requireNoExtraCDNArgs(extras)
				a.cdnExit(cdn.SetMode(client, "none", noWait, a.stdout))
			case "cleanup":
				noWait, extras := a.splitCDNNoWait(a.args[2:])
				a.requireNoExtraCleanupArgs(extras)
				a.cdnExit(cdn.Cleanup(client, noWait, a.stdout))
			case "webaccel":
				a.runCDNWebAccel(client)
			case "verify":
				a.requireNoExtraVerifyArgs(a.args[2:])
				a.cdnExit(cdn.Verify(client, a.stdout))
			case "credentials":
				a.runCDNCredentials(client)
			case "purge":
				noWait, extras := a.splitCDNNoWait(a.args[2:])
				a.requireNoExtraPurgeArgs(extras)
				a.cdnExit(cdn.Purge(client, noWait, a.stdout))
			default:
				fmt.Fprintln(a.stderr, i18n.Tf("cmd.err_unknown_cdn_command", cliflags.Redact(a.args[1])))
				fmt.Fprintln(a.stderr, i18n.T("cmd.usage_cdn"))
				return 1
			}
		}
	case "domain":
		if len(a.args) < 2 {
			// Among the site verbs `verify` is listed first because it is the
			// fast path, not because of any alphabetical order.
			fmt.Fprintln(a.stderr, i18n.T("cmd.usage_domain"))
			return 1
		}
		client := api.NewClient(baseURL)
		a.setAPIKey(client)
		switch a.args[1] {
		case "register":
			// Account-scoped: it registers ownership, so it needs no linked
			// project, unlike the site verbs below.
			if len(a.args) < 3 {
				fmt.Fprintln(a.stderr, i18n.T("cmd.usage_domain_register"))
				return 1
			}
			noWait := a.parseNoWait(a.args[3:], i18n.T("cmd.usage_domain_register_line"))
			err := domain.Register(client, a.args[2], noWait, a.stdout)
			if errors.Is(err, domain.ErrWatchInterrupted) {
				return 130
			}
			if err != nil {
				fmt.Fprintln(a.stderr, i18n.T("cmd.err_prefix"), err)
				return 1
			}
		case "unregister":
			if len(a.args) < 3 {
				fmt.Fprintln(a.stderr, i18n.T("cmd.usage_domain_unregister"))
				return 1
			}
			a.parseDomainUnregisterArgs(a.args[3:])
			if err := domain.Unregister(client, a.args[2], a.stdout); err != nil {
				fmt.Fprintln(a.stderr, i18n.T("cmd.err_prefix"), err)
				return 1
			}
		case "verify":
			// Deliberately not routed through domainExit: verify has no
			// our-side sync wait, so it can yield neither syncwait.ErrInterrupted
			// nor ErrOurSideShown, and its stderr carries the plain `Error:`
			// prefix rather than domainExit's bare echo.
			if len(a.args) < 3 {
				fmt.Fprintln(a.stderr, i18n.T("cmd.usage_domain_verify"))
				return 1
			}
			noWait := a.parseNoWait(a.args[3:], i18n.T("cmd.usage_domain_verify_line"))
			err := domain.Verify(client, a.args[2], noWait, a.stdout)
			if errors.Is(err, domain.ErrWatchInterrupted) {
				return 130
			}
			if err != nil {
				fmt.Fprintln(a.stderr, i18n.T("cmd.err_prefix"), err)
				return 1
			}
		case "set":
			// `domain set` carries no CDN flag: the server provisions the
			// per-domain CDN resources on its own.
			if len(a.args) < 3 {
				fmt.Fprintln(a.stderr, i18n.T("cmd.usage_domain_set"))
				return 1
			}
			noWait := a.parseNoWait(a.args[3:], i18n.T("cmd.usage_domain_set_line"))
			a.domainExit(domain.Set(client, a.args[2], noWait, a.stdout))
		case "unset":
			noWait := a.parseNoWait(a.args[2:], i18n.T("cmd.usage_domain_unset"))
			a.domainExit(domain.Unset(client, noWait, a.stdout))
		case "add":
			a.runDomainAdd(client)
		case "remove":
			if len(a.args) < 3 {
				fmt.Fprintln(a.stderr, i18n.T("cmd.usage_domain_remove"))
				return 1
			}
			noWait := a.parseNoWait(a.args[3:], i18n.T("cmd.usage_domain_remove_line"))
			a.domainExit(domain.Remove(client, a.args[2], noWait, a.stdout))
		case "list":
			// Account-scoped, and about registrations only: the per-site
			// domain view lives in `kamakiri status`.
			if err := domain.ListRegistrations(client, a.stdout); err != nil {
				fmt.Fprintln(a.stderr, err)
				return 1
			}
		default:
			fmt.Fprintln(a.stderr, i18n.Tf("cmd.err_unknown_domain_command", cliflags.Redact(a.args[1])))
			return 1
		}
	case "subdomain":
		if len(a.args) < 2 {
			fmt.Fprintln(a.stderr, i18n.T("cmd.usage_subdomain"))
			return 1
		}
		client := api.NewClient(baseURL)
		a.setAPIKey(client)
		switch a.args[1] {
		case "get":
			if err := subdomain.Get(client, a.stdout); err != nil {
				fmt.Fprintln(a.stderr, err)
				return 1
			}
		case "set":
			if len(a.args) < 3 {
				fmt.Fprintln(a.stderr, i18n.T("cmd.usage_subdomain_set"))
				return 1
			}
			var noWait bool
			var positional string
			for i := 2; i < len(a.args); i++ {
				name, _, hasValue := cliflags.SplitArg(a.args[i])
				switch name {
				case "--no-wait":
					a.requireNoValueOrExit(name, hasValue)
					noWait = true
				default:
					if positional != "" {
						fmt.Fprintln(a.stderr, i18n.Tf("cmd.err_unexpected_argument", cliflags.Redact(a.args[i])))
						return 1
					}
					positional = a.args[i]
				}
			}
			if positional == "" {
				fmt.Fprintln(a.stderr, i18n.T("cmd.usage_subdomain_set"))
				return 1
			}
			if err := subdomain.Set(client, positional, noWait, a.stdout); err != nil {
				return a.syncWaitExit(err)
			}
		case "disable":
			noWait := a.parseNoWait(a.args[2:], i18n.Tf("cmd.usage_subdomain_toggle", "disable"))
			if err := subdomain.Disable(client, noWait, a.stdout); err != nil {
				return a.syncWaitExit(err)
			}
		case "enable":
			noWait := a.parseNoWait(a.args[2:], i18n.Tf("cmd.usage_subdomain_toggle", "enable"))
			if err := subdomain.Enable(client, noWait, a.stdout); err != nil {
				return a.syncWaitExit(err)
			}
		default:
			fmt.Fprintln(a.stderr, i18n.Tf("cmd.err_unknown_subdomain_command", cliflags.Redact(a.args[1])))
			return 1
		}
	case "key":
		if len(a.args) < 2 {
			fmt.Fprintln(a.stderr, i18n.T("cmd.usage_key"))
			return 1
		}
		client := api.NewClient(baseURL)
		a.setAPIKey(client)
		switch a.args[1] {
		case "list":
			if len(a.args) > 2 {
				fmt.Fprintln(a.stderr, i18n.T("cmd.usage_key_list"))
				fmt.Fprintln(a.stderr, i18n.Tf("cmd.err_unexpected_argument", cliflags.Redact(a.args[2])))
				return 1
			}
			if err := key.List(client, a.stdout, time.Now()); err != nil {
				fmt.Fprintln(a.stderr, err)
				return 1
			}
		case "rename":
			if len(a.args) < 4 {
				fmt.Fprintln(a.stderr, i18n.T("cmd.usage_key_rename"))
				return 1
			}
			if len(a.args) > 4 {
				fmt.Fprintln(a.stderr, i18n.T("cmd.usage_key_rename"))
				fmt.Fprintln(a.stderr, i18n.Tf("cmd.err_unexpected_argument", cliflags.Redact(a.args[4])))
				return 1
			}
			if err := key.Rename(client, a.args[2], a.args[3], a.stdout); err != nil {
				fmt.Fprintln(a.stderr, err)
				return 1
			}
		case "create":
			a.runKeyCreate(client)
		case "revoke":
			a.runKeyRevoke(client)
		case "rotate":
			a.runKeyRotate(client)
		default:
			fmt.Fprintln(a.stderr, i18n.Tf("cmd.err_unknown_key_command", cliflags.Redact(a.args[1])))
			return 1
		}
	case "forms":
		client := api.NewClient(baseURL)
		a.setAPIKey(client)
		if len(a.args) < 2 {
			a.runFormsList(client, nil)
			break
		}
		switch a.args[1] {
		case "list":
			a.runFormsList(client, a.args[2:])
		case "show":
			a.runFormsShow(client, a.args[2:])
		case "submissions":
			a.runFormsSubmissions(client, a.args[2:])
		case "test":
			a.runFormsTest(client, a.args[2:])
		default:
			a.formsUnknownVerb(a.args[1])
		}
	case "email":
		client := api.NewClient(baseURL)
		a.setAPIKey(client)
		if len(a.args) < 2 {
			a.runEmailList(client, nil)
			break
		}
		switch a.args[1] {
		case "list":
			a.runEmailList(client, a.args[2:])
		case "register":
			a.runEmailRegister(client, a.args[2:])
		default:
			fmt.Fprintln(a.stderr, i18n.Tf("cmd.err_unknown_email_command", formsEcho(a.args[1])))
			return 1
		}
	default:
		fmt.Fprintln(a.stderr, i18n.Tf("cmd.err_unknown_command", cliflags.Redact(a.args[0])))
		return 1
	}

	return 0
}

// runKeyCreate parses `kamakiri key create [--name <name>] [--site <site>]...`
// and dispatches to the key package. Each --site is appended in the order
// typed, so the key lists its sites in that order; --name keeps its last value,
// as every valued flag does. The command takes no positional argument. The key
// package writes the key to stdout and its own lines to stderr, and this arm
// prints only to stderr, so stdout carries the key and nothing else.
func (a *app) runKeyCreate(client *api.Client) {
	var opts key.CreateOptions
	for i := 2; i < len(a.args); i++ {
		name, value, hasValue := cliflags.SplitArg(a.args[i])
		switch name {
		case "--name":
			opts.Name, i = a.flagValueOrExit(a.args, i, hasValue, value, "--name", "")
			opts.NameGiven = true
		case "--site":
			var site string
			site, i = a.flagValueOrExit(a.args, i, hasValue, value, "--site", "")
			opts.Sites = append(opts.Sites, site)
		default:
			fmt.Fprintln(a.stderr, i18n.T("cmd.usage_key_create"))
			fmt.Fprintln(a.stderr, i18n.Tf("cmd.err_unexpected_argument", cliflags.Redact(a.args[i])))
			a.exit(1)
		}
	}

	// The key is shown once, so a reader that has gone away must surface as an
	// error naming the key ID. By default the runtime kills the process with
	// SIGPIPE when a write to a closed stdout or stderr fails, which would hide
	// that line and the exit code. Ignored, the write returns EPIPE instead.
	signal.Ignore(syscall.SIGPIPE)
	if err := key.Create(client, opts, a.stdout, a.stderr); err != nil {
		fmt.Fprintln(a.stderr, err)
		a.exit(1)
	}
}

// runKeyRevoke parses `kamakiri key revoke <id>` and dispatches to the key
// package. A command line that does not name exactly one ID prints the usage
// line, with nothing sent, and names the first argument it does not take. An ID
// never starts with a hyphen, so anything that does is such an argument, even
// alone.
func (a *app) runKeyRevoke(client *api.Client) {
	var id string
	var idGiven bool
	for _, arg := range a.args[2:] {
		if strings.HasPrefix(arg, "-") || idGiven {
			fmt.Fprintln(a.stderr, i18n.T("cmd.usage_key_revoke"))
			fmt.Fprintln(a.stderr, i18n.Tf("cmd.err_unexpected_argument", cliflags.Redact(arg)))
			a.exit(1)
		}
		id, idGiven = arg, true
	}
	if !idGiven {
		fmt.Fprintln(a.stderr, i18n.T("cmd.usage_key_revoke"))
		a.exit(1)
	}

	if err := key.Revoke(client, id, a.stdout); err != nil {
		fmt.Fprintln(a.stderr, err)
		a.exit(1)
	}
}

// runKeyRotate parses `kamakiri key rotate <id>` and dispatches to the key
// package. The command line is held to the rule runKeyRevoke applies: exactly
// one ID, and no argument starting with a hyphen. As with key create, the key
// package writes the key to stdout and its own lines to stderr, and this arm
// prints only to stderr.
func (a *app) runKeyRotate(client *api.Client) {
	var id string
	var idGiven bool
	for _, arg := range a.args[2:] {
		if strings.HasPrefix(arg, "-") || idGiven {
			fmt.Fprintln(a.stderr, i18n.T("cmd.usage_key_rotate"))
			fmt.Fprintln(a.stderr, i18n.Tf("cmd.err_unexpected_argument", cliflags.Redact(arg)))
			a.exit(1)
		}
		id, idGiven = arg, true
	}
	if !idGiven {
		fmt.Fprintln(a.stderr, i18n.T("cmd.usage_key_rotate"))
		a.exit(1)
	}

	// For the reason runKeyCreate gives: the new key is shown once, so a reader
	// that has gone away must surface as the line naming the new key's ID, not
	// as a silent death by SIGPIPE.
	signal.Ignore(syscall.SIGPIPE)
	if err := key.Rotate(client, id, a.stdout, a.stderr); err != nil {
		fmt.Fprintln(a.stderr, err)
		a.exit(1)
	}
}

// formsEcho is an argument as the forms and email arms echo it: a flag's value
// cut off, as every arm cuts it, and then held to the forms display rule, since
// the argument may be a form address or an email address pasted from a page or
// a mail, carrying controls or a line break.
func formsEcho(arg string) string {
	return forms.OneLine(cliflags.Redact(arg))
}

// usageExit prints a command's usage line, then each argument it has no place
// for, echoed through formsEcho, and ends the command.
func (a *app) usageExit(usage string, unexpected ...string) {
	fmt.Fprintln(a.stderr, usage)
	for _, arg := range unexpected {
		fmt.Fprintln(a.stderr, i18n.Tf("cmd.err_unexpected_argument", formsEcho(arg)))
	}
	a.exit(1)
}

// runFormsList parses `kamakiri forms [list [<site>]]` and dispatches to the
// forms package. A site that normalises to nothing names no site, so it is
// refused with the usage line, as a missing argument is, before anything is
// sent.
func (a *app) runFormsList(client *api.Client, args []string) {
	usage := i18n.T("cmd.usage_forms_list")
	var site string
	var siteGiven bool
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") || siteGiven {
			a.usageExit(usage, arg)
		}
		site, siteGiven = arg, true
	}
	if siteGiven && forms.NormalizeSite(site) == "" {
		a.usageExit(usage)
	}
	if err := forms.List(client, site, a.stdout); err != nil {
		fmt.Fprintln(a.stderr, err)
		a.exit(1)
	}
}

// runFormsShow parses `kamakiri forms show <form>`: exactly one form and no
// flag. A form never starts with a hyphen, so anything that does is an
// argument the command does not take, even alone.
func (a *app) runFormsShow(client *api.Client, args []string) {
	usage := i18n.T("cmd.usage_forms_show")
	var form string
	var formGiven bool
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") || formGiven {
			a.usageExit(usage, arg)
		}
		form, formGiven = arg, true
	}
	if !formGiven || form == "" {
		a.usageExit(usage)
	}
	if err := forms.Show(client, form, a.stdout); err != nil {
		fmt.Fprintln(a.stderr, err)
		a.exit(1)
	}
}

// runFormsSubmissions parses `kamakiri forms submissions <form> [--all]
// [--honeypot]`, the two switches in any position and refused with a value.
func (a *app) runFormsSubmissions(client *api.Client, args []string) {
	usage := i18n.T("cmd.usage_forms_submissions")
	var opts forms.SubmissionsOptions
	var form string
	var formGiven bool
	for _, arg := range args {
		name, _, hasValue := cliflags.SplitArg(arg)
		switch {
		case name == "--all":
			a.requireNoValueOrExit(name, hasValue)
			opts.All = true
		case name == "--honeypot":
			a.requireNoValueOrExit(name, hasValue)
			opts.Honeypot = true
		case strings.HasPrefix(arg, "-") || formGiven:
			a.usageExit(usage, arg)
		default:
			form, formGiven = arg, true
		}
	}
	if !formGiven || form == "" {
		a.usageExit(usage)
	}
	if err := forms.Submissions(client, form, opts, a.stdout); err != nil {
		fmt.Fprintln(a.stderr, err)
		a.exit(1)
	}
}

// runFormsTest parses `kamakiri forms test <form>`, held to runFormsShow's
// rule: exactly one form and no flag. It has no --no-wait, the wait being the
// point of the command, so that is refused like any other flag.
func (a *app) runFormsTest(client *api.Client, args []string) {
	usage := i18n.T("cmd.usage_forms_test")
	var form string
	var formGiven bool
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") || formGiven {
			a.usageExit(usage, arg)
		}
		form, formGiven = arg, true
	}
	if !formGiven || form == "" {
		a.usageExit(usage)
	}
	err := forms.Test(client, form, a.stdout)
	code, echo := formsTestExitCode(err)
	if echo {
		fmt.Fprintln(a.stderr, err)
	}
	a.exit(code)
}

// formsUnknownVerb refuses a word that is not a forms command. A word holding a
// dot is likely a site or a form address typed without a verb, so a second line
// names what comes before its first slash as a site to list, unless the word is
// a flag or nothing comes before the slash.
func (a *app) formsUnknownVerb(verb string) {
	fmt.Fprintln(a.stderr, i18n.Tf("cmd.err_unknown_forms_command", formsEcho(verb)))
	site, _, _ := strings.Cut(verb, "/")
	if strings.Contains(verb, ".") && !strings.HasPrefix(verb, "-") && site != "" {
		fmt.Fprintln(a.stderr, i18n.Tf("cmd.hint_forms_list_site", formsEcho(site)))
	}
	a.exit(1)
}

// runEmailList parses `kamakiri email [list]`, which takes no argument: the
// first one given is refused with the usage line, before anything is sent.
func (a *app) runEmailList(client *api.Client, args []string) {
	if len(args) > 0 {
		a.usageExit(i18n.T("cmd.usage_email_list"), args[0])
	}
	if err := email.List(client, a.stdout, time.Now()); err != nil {
		fmt.Fprintln(a.stderr, err)
		a.exit(1)
	}
}

// runEmailRegister parses `kamakiri email register <address> [--resend]
// [--no-wait]`. Each switch is read in any position and refused with a
// value. Any other argument starting with `--` is refused, so a mistyped
// `--name=value` is echoed cut to its name. An argument starting with a
// single `-` is the address when it holds `@`, since an address may start
// with `-` and no flag of the command holds `@`; without one it is refused.
// The address is handed over as given: the email package judges it before
// anything is sent.
func (a *app) runEmailRegister(client *api.Client, args []string) {
	usage := i18n.T("cmd.usage_email_register")
	var address string
	var addressGiven, resend, noWait bool
	for _, arg := range args {
		name, _, hasValue := cliflags.SplitArg(arg)
		switch {
		case name == "--resend":
			a.requireNoValueOrExit(name, hasValue)
			resend = true
		case name == "--no-wait":
			a.requireNoValueOrExit(name, hasValue)
			noWait = true
		case strings.HasPrefix(arg, "--"):
			a.usageExit(usage, arg)
		case strings.HasPrefix(arg, "-") && !strings.Contains(arg, "@"):
			a.usageExit(usage, arg)
		case arg == "" && !addressGiven:
			a.usageExit(usage)
		case addressGiven:
			a.usageExit(usage, arg)
		default:
			address, addressGiven = arg, true
		}
	}
	if address == "" {
		a.usageExit(usage)
	}
	err := email.Register(client, address, resend, noWait, a.stdout)
	code, echo := emailExitCode(err)
	if echo {
		fmt.Fprintln(a.stderr, err)
	}
	a.exit(code)
}

func (a *app) runDomainAdd(client *api.Client) {
	if len(a.args) < 3 {
		fmt.Fprintln(a.stderr, i18n.T("cmd.usage_domain_add"))
		a.exit(1)
	}
	domainName := a.args[2]
	// The role flags are recorded and reconciled after the loop, so the verdict
	// on a conflict does not depend on the order the user typed them in.
	var aliasGiven, redirectGiven, statusGiven bool
	redirectStatus := 301
	noWait := false

	for i := 3; i < len(a.args); i++ {
		name, value, hasValue := cliflags.SplitArg(a.args[i])
		switch name {
		case "--alias":
			a.requireNoValueOrExit(name, hasValue)
			aliasGiven = true
		case "--redirect":
			a.requireNoValueOrExit(name, hasValue)
			redirectGiven = true
		case "--status":
			v, next := a.flagValueOrExit(a.args, i, hasValue, value, "--status", i18n.T("cmd.hint_redirect_status"))
			i = next
			redirectStatus = a.parseRedirectStatus(v)
			statusGiven = true
		case "--no-wait":
			a.requireNoValueOrExit(name, hasValue)
			noWait = true
		default:
			fmt.Fprintln(a.stderr, i18n.Tf("cmd.err_unknown_flag", cliflags.Redact(a.args[i])))
			a.exit(1)
		}
	}

	role := "redirect"
	if aliasGiven {
		if redirectGiven {
			fmt.Fprintln(a.stderr, i18n.T("cmd.err_alias_redirect_exclusive"))
			a.exit(1)
		}
		if statusGiven {
			fmt.Fprintln(a.stderr, i18n.T("cmd.err_alias_status_exclusive"))
			a.exit(1)
		}
		role = "alias"
		redirectStatus = 0
	}

	a.domainExit(domain.Add(client, domainName, role, redirectStatus, noWait, a.stdout))
}

// syncWaitExit maps the result of a command whose whole wait is our own side to
// a process exit code, echoing the error where nothing has reported it yet. It
// is shared by `init`, `teardown` and `subdomain set/disable/enable`, so their
// matrices are identical by construction.
func (a *app) syncWaitExit(err error) int {
	code, echo := syncWaitExitCode(err)
	if echo {
		fmt.Fprintln(a.stderr, err)
	}
	return code
}

// syncWaitExitCode is the pure core of syncWaitExit, returning the exit code
// and whether to echo err to stderr:
//
//	nil                     → 0   the change is applied, or --no-wait queued it
//	syncwait.ErrInterrupted → 130 Ctrl-C; the stop line is already on stdout
//	other                   → 1   the failure, echoed so a CI log keeps it
func syncWaitExitCode(err error) (code int, echoStderr bool) {
	switch {
	case err == nil:
		return 0, false
	case errors.Is(err, syncwait.ErrInterrupted):
		return 130, false
	default:
		return 1, true
	}
}

// formsTestExitCode maps the result of `forms test` to a process exit code
// and whether to echo err to stderr:
//
//	nil                     → 0   the mail was handed to the mail service
//	syncwait.ErrInterrupted → 130 Ctrl-C; the stop line is already on stdout
//	forms.ErrReported       → 1   the ✗ line is already on stdout
//	other                   → 1   a refusal before the post, or a wait whose
//	                              reads kept failing; echoed
func formsTestExitCode(err error) (code int, echoStderr bool) {
	switch {
	case err == nil:
		return 0, false
	case errors.Is(err, syncwait.ErrInterrupted):
		return 130, false
	case errors.Is(err, forms.ErrReported):
		return 1, false
	default:
		return 1, true
	}
}

// emailExitCode maps the result of `email register` to a process exit code
// and whether to echo err to stderr:
//
//	nil                       → 0   registered, confirmed, or the login address
//	email.ErrWatchInterrupted → 130 Ctrl-C; the stop line is already on stdout
//	email.ErrReported         → 1   the ✗ line is already on stdout
//	other                     → 1   a refusal, or a wait whose reads kept
//	                                failing; echoed
func emailExitCode(err error) (code int, echoStderr bool) {
	switch {
	case err == nil:
		return 0, false
	case errors.Is(err, email.ErrWatchInterrupted):
		return 130, false
	case errors.Is(err, email.ErrReported):
		return 1, false
	default:
		return 1, true
	}
}

// domainExit maps a domain-verb result to a process exit code. It is shared by
// `domain set/add/unset/remove`, so their matrices are identical by
// construction:
//
//	nil                     → 0   live, or the --no-wait async submit, where
//	                              DNS not yet live is the expected state
//	ErrWatchInterrupted     → 130 Ctrl-C on an interactive run; the detach or
//	                              teardown stop copy is already on stdout
//	syncwait.ErrInterrupted → 130 Ctrl-C on the plain unset/remove wait a run
//	                              off a terminal gets; its stop copy is on
//	                              stdout too
//	ErrOurSideShown         → 1   pre-watch sync failure; the ✗ reason is
//	                              already on stdout
//	other                   → 1   transport or API error; echo to stderr
func (a *app) domainExit(err error) {
	code, echo := domainExitCode(err)
	if echo {
		fmt.Fprintln(a.stderr, err)
	}
	a.exit(code)
}

// domainExitCode is the pure core of domainExit, returning the exit code and
// whether to echo err to stderr.
func domainExitCode(err error) (code int, echoStderr bool) {
	switch {
	case err == nil:
		return 0, false
	case errors.Is(err, domain.ErrWatchInterrupted), errors.Is(err, syncwait.ErrInterrupted):
		return 130, false
	case errors.Is(err, domain.ErrOurSideShown):
		// The reason is already on stdout, so nonzero without an echo: CI
		// still sees the failure, the user does not read it twice.
		return 1, false
	default:
		return 1, true
	}
}

// parseDomainUnregisterArgs rejects every flag and extra positional. Alone
// among the state-changing verbs, `domain unregister` is synchronous: it drops
// a registration record and tears down no DNS or certificate, so there is
// nothing to wait on.
func (a *app) parseDomainUnregisterArgs(args []string) {
	if len(args) > 0 {
		fmt.Fprintln(a.stderr, i18n.T("cmd.usage_domain_unregister_line"))
		fmt.Fprintln(a.stderr, i18n.Tf("cmd.err_unexpected_argument", cliflags.Redact(args[0])))
		a.exit(1)
	}
}

func (a *app) flagValueOrExit(args []string, i int, hasValue bool, embedded, name, hint string) (string, int) {
	v, next, err := cliflags.Value(args, i, hasValue, embedded, name, hint)
	if err != nil {
		fmt.Fprintln(a.stderr, i18n.T("cmd.err_prefix"), err)
		a.exit(1)
	}
	return v, next
}

// requireNoValueOrExit rejects a value attached to a boolean flag, as in
// `--alias=true`, and exits rather than returning the error.
func (a *app) requireNoValueOrExit(name string, hasValue bool) {
	if err := cliflags.RequireNoValue(name, hasValue); err != nil {
		fmt.Fprintln(a.stderr, i18n.T("cmd.err_prefix"), err)
		a.exit(1)
	}
}

// parseNoWait parses an argument tail whose only accepted flag is `--no-wait`,
// the whole flag surface of most of the state-changing verbs, and reports
// whether it was given. The caller slices off its own positionals first, so the
// knowledge of where they end stays next to where they are read, and passes the
// verb's usage already rendered, since the catalog coverage gate requires a
// literal key at every lookup. Anything other than `--no-wait` ends the command
// rather than returning: the usage and the offending argument go to stderr and
// the process exits 1.
func (a *app) parseNoWait(args []string, usage string) bool {
	var noWait bool
	for i := 0; i < len(args); i++ {
		name, _, hasValue := cliflags.SplitArg(args[i])
		switch name {
		case "--no-wait":
			a.requireNoValueOrExit(name, hasValue)
			noWait = true
		default:
			fmt.Fprintln(a.stderr, usage)
			fmt.Fprintln(a.stderr, i18n.Tf("cmd.err_unexpected_argument", cliflags.Redact(args[i])))
			a.exit(1)
		}
	}
	return noWait
}

func (a *app) parseRedirectStatus(raw string) int {
	n, err := strconv.Atoi(raw)
	if err != nil || !config.ValidStatus(n) {
		fmt.Fprintln(a.stderr, i18n.Tf("cmd.err_invalid_status", raw))
		a.exit(1)
	}
	return n
}

// runCDNWebAccel parses `kamakiri cdn webaccel` (--token, --secret,
// --no-wait) and dispatches to the cdn package. A missing token or secret falls
// back to the environment, then to credentials the server already holds, then
// to an interactive prompt when stdin is a terminal.
func (a *app) runCDNWebAccel(client *api.Client) {
	noWait, args := a.splitCDNNoWait(a.args[2:])
	opts, err := cdn.ParseWebAccelArgs(args)
	if err != nil {
		fmt.Fprintln(a.stderr, err)
		a.exit(1)
	}

	a.cdnExit(cdn.SetWebAccel(client, opts, noWait, a.stdin, a.stdout))
}

// runCDNCredentials parses `kamakiri cdn credentials` (--token, --secret,
// --no-wait) and dispatches to the cdn package. It rejects --domain-id: this
// command rotates authentication and nothing else. A missing token or secret
// falls back to the environment, then to an interactive prompt when stdin is a
// terminal.
func (a *app) runCDNCredentials(client *api.Client) {
	noWait, args := a.splitCDNNoWait(a.args[2:])
	opts, err := cdn.ParseCredentialsArgs(args)
	if err != nil {
		fmt.Fprintln(a.stderr, err)
		a.exit(1)
	}
	a.cdnExit(cdn.RotateCredentials(client, opts, noWait, a.stdin, a.stdout))
}

// cdnExit maps a CDN-verb result to a process exit code, for the verbs that
// wait on their own side, watch the edge converge, or both:
//
//	nil                    → 0   live, queued or disabled
//	ErrCdnWatchInterrupted,      Ctrl-C; the detach or stop copy is already on
//	  domain.ErrWatchInterrupted, stdout. Four sentinels, between them covering
//	  freshness.ErrInterrupted,   every wait that can be interrupted: cdn's own
//	  syncwait.ErrInterrupted     go-live watch; `cdn none`'s own deactivation
//	                       → 130  wait and the domain-package watches after it,
//	                              both surfacing as domain.ErrWatchInterrupted;
//	                              `cdn purge`'s freshness wait; and the own-side
//	                              wait a verb with no watch to stream blocks on.
//	cdn.ErrInterrupted     → 130  Ctrl-C at either WebAccel prompt, which
//	                              reads it as a byte rather than a signal;
//	                              the prompt has closed its line.
//	ErrCdnReported,        → 1   the report is already on stdout: a ✗
//	  freshness.ErrFlushBlocked   breakdown, a failed `cdn none` change, a
//	                              blocked or unreadable cleanup, rejected
//	                              credentials, or a rotation whose outcome the
//	                              wait could not read
//	other                  → 1   transport or API error; echo to stderr
//
// The WebAccel prompts also leave with 143 on SIGTERM, but through os.Exit from
// the prompt's own signal handler, so that exit never reaches this table or run.
func (a *app) cdnExit(err error) {
	code, echo := cdnExitCode(err)
	if echo {
		fmt.Fprintln(a.stderr, err)
	}
	a.exit(code)
}

// cdnExitCode is the pure core of cdnExit, returning the exit code and whether
// to echo err to stderr.
func cdnExitCode(err error) (code int, echoStderr bool) {
	switch {
	case err == nil:
		return 0, false
	case errors.Is(err, cdn.ErrCdnWatchInterrupted), errors.Is(err, domain.ErrWatchInterrupted),
		errors.Is(err, freshness.ErrInterrupted), errors.Is(err, syncwait.ErrInterrupted),
		errors.Is(err, cdn.ErrInterrupted):
		return 130, false
	case errors.Is(err, cdn.ErrCdnReported), errors.Is(err, freshness.ErrFlushBlocked):
		return 1, false
	default:
		return 1, true
	}
}

// freshnessExit maps a freshness-wait result, from `deploy` or `rollback`, to a
// process exit code. It stays separate from domainExit and cdnExit rather than
// merging with them, since one table over the union of all three families'
// sentinels would document none of them:
//
//	nil                       → 0   the site is live, or the --no-wait async
//	                                submit returned
//	freshness.ErrInterrupted  → 130 Ctrl-C; the detach copy is already on stdout
//	freshness.ErrFlushBlocked → 1   a terminal flush block; the actionable ✗
//	                                entry is already on stdout
//	other                     → 1   a failure before the wait, such as a
//	                                transport error or a rejected upload;
//	                                echo to stderr
func (a *app) freshnessExit(err error) {
	code, echo := freshnessExitCode(err)
	if echo {
		fmt.Fprintln(a.stderr, err)
	}
	a.exit(code)
}

// freshnessExitCode is the pure core of freshnessExit, returning the exit code
// and whether to echo err to stderr.
func freshnessExitCode(err error) (code int, echoStderr bool) {
	switch {
	case err == nil:
		return 0, false
	case errors.Is(err, freshness.ErrInterrupted):
		return 130, false
	case errors.Is(err, freshness.ErrFlushBlocked):
		// The actionable reason is already committed to stdout; echoing it would
		// double-report the same failure.
		return 1, false
	default:
		return 1, true
	}
}

// requireNoUpgradeArgs rejects every argument to `upgrade`. The command takes
// the one release the site names as latest and nothing else, so it has no flag
// and no positional to parse.
func (a *app) requireNoUpgradeArgs(extras []string) {
	if len(extras) == 0 {
		return
	}
	fmt.Fprintln(a.stderr, i18n.T("cmd.usage_upgrade"))
	fmt.Fprintln(a.stderr, i18n.Tf("cmd.err_unexpected_argument", cliflags.Redact(extras[0])))
	a.exit(1)
}

// resolvedExecutable returns the path of the running binary, absolute and with
// every symlink followed. Both are the upgrade path's contract rather than
// tidiness: os.Executable does not promise an absolute path, and only following
// the symlinks lands on the real file, which is what decides both how the
// install is recognized and which file is replaced. It is resolved here rather
// than inside the upgrade package so a test can drive that package at a binary
// of its own choosing instead of at the test binary.
func resolvedExecutable() (string, error) {
	path, err := os.Executable()
	if err != nil {
		return "", err
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(path)
}

// requireNoExtraVerifyArgs rejects every argument to `cdn verify`. The command
// re-attaches to a watch and changes nothing, so it takes no flags at all, not
// even --no-wait.
func (a *app) requireNoExtraVerifyArgs(extras []string) {
	if len(extras) == 0 {
		return
	}
	fmt.Fprintln(a.stderr, i18n.T("cmd.usage_cdn_verify"))
	fmt.Fprintln(a.stderr, i18n.Tf("cmd.err_unexpected_argument", cliflags.Redact(extras[0])))
	a.exit(1)
}

// splitCDNNoWait pulls the optional `--no-wait` out of the `cdn` argument tail
// and returns it with the remaining arguments. The split exists because
// ParseWebAccelArgs knows only webaccel's own flags; every other mode requires
// an empty remainder and treats anything left as a usage error.
func (a *app) splitCDNNoWait(args []string) (bool, []string) {
	remainder := make([]string, 0, len(args))
	var noWait bool
	for i := 0; i < len(args); i++ {
		name, _, hasValue := cliflags.SplitArg(args[i])
		if name == "--no-wait" {
			a.requireNoValueOrExit(name, hasValue)
			noWait = true
			continue
		}
		remainder = append(remainder, args[i])
	}
	return noWait, remainder
}

// requireNoExtraCDNArgs exits with the shared cdn usage line when anything is
// left after the `--no-wait` split. The line covers the whole mode surface
// rather than the one mode that was typed, so a mistyped flag on any of them
// shows all three.
func (a *app) requireNoExtraCDNArgs(extras []string) {
	if len(extras) == 0 {
		return
	}
	fmt.Fprintln(a.stderr, i18n.T("cmd.usage_cdn_mode"))
	fmt.Fprintln(a.stderr, i18n.Tf("cmd.err_unexpected_argument", cliflags.Redact(extras[0])))
	a.exit(1)
}

// requireNoExtraPurgeArgs is requireNoExtraCDNArgs for `cdn purge`, whose usage
// hint names its own verb rather than the mode-set line.
func (a *app) requireNoExtraPurgeArgs(extras []string) {
	if len(extras) == 0 {
		return
	}
	fmt.Fprintln(a.stderr, i18n.T("cmd.usage_cdn_purge"))
	fmt.Fprintln(a.stderr, i18n.Tf("cmd.err_unexpected_argument", cliflags.Redact(extras[0])))
	a.exit(1)
}

// requireNoExtraCleanupArgs is requireNoExtraCDNArgs for `cdn cleanup`, which
// takes only `--no-wait`.
func (a *app) requireNoExtraCleanupArgs(extras []string) {
	if len(extras) == 0 {
		return
	}
	fmt.Fprintln(a.stderr, i18n.T("cmd.usage_cdn_cleanup"))
	fmt.Fprintln(a.stderr, i18n.Tf("cmd.err_unexpected_argument", cliflags.Redact(extras[0])))
	a.exit(1)
}

// persistedLanguage returns the language preference saved on this machine, or
// an empty string when there is none to read. Unlike the credential load, it
// cannot fail the command: an unreadable settings file means no preference, and
// the language then falls back to the environment locale.
func persistedLanguage() string {
	if settings := core.LoadSettings(); settings != nil {
		return settings.Language
	}
	return ""
}

// loadAPIKey arms the client and the environment stamp from the run's credential
// and returns the credential it loaded, nil when there is none, beside whatever
// the load failed with. setAPIKey acts on that error by refusing; status calls
// loadAPIKey for the arming alone, since its page loads and reports the
// credential for itself and must not exit before rendering; and logout reports
// the error itself and hands the credential on, since what it does turns on
// where the key came from. The stamp runs on every path, the failed load
// included, so the value never carries over from an earlier load in the same
// process.
func (a *app) loadAPIKey(client *api.Client) (*core.Credentials, error) {
	creds, err := core.LoadCredentials()
	if creds != nil {
		client.APIKey = creds.APIKey
	}
	// The unauthorized copy names the environment variable when the key came
	// from it, and no site that renders it can read the answer off what it
	// holds, so the answer is recorded in the api package rather than carried
	// on the client.
	api.SetKeyFromEnvironment(creds != nil && creds.Source == core.SourceEnvironment)
	return creds, err
}

func (a *app) setAPIKey(client *api.Client) {
	if _, err := a.loadAPIKey(client); err != nil {
		fmt.Fprintln(a.stderr, err)
		a.exit(1)
	}
}

func (a *app) printUsage() {
	fmt.Fprintln(a.stderr, i18n.T("cmd.usage_synopsis"))
	fmt.Fprintln(a.stderr, "")
	fmt.Fprintln(a.stderr, i18n.T("cmd.usage_commands_header"))
	fmt.Fprintln(a.stderr, i18n.T("cmd.usage_command_login"))
	fmt.Fprintln(a.stderr, i18n.T("cmd.usage_command_logout"))
	fmt.Fprintln(a.stderr, i18n.T("cmd.usage_command_key"))
	fmt.Fprintln(a.stderr, i18n.T("cmd.usage_command_status"))
	fmt.Fprintln(a.stderr, i18n.T("cmd.usage_command_init"))
	fmt.Fprintln(a.stderr, i18n.T("cmd.usage_command_deploy"))
	fmt.Fprintln(a.stderr, i18n.T("cmd.usage_command_deploys"))
	fmt.Fprintln(a.stderr, i18n.T("cmd.usage_command_rollback"))
	fmt.Fprintln(a.stderr, i18n.T("cmd.usage_command_teardown"))
	fmt.Fprintln(a.stderr, i18n.T("cmd.usage_command_cdn"))
	fmt.Fprintln(a.stderr, i18n.T("cmd.usage_command_domain"))
	fmt.Fprintln(a.stderr, i18n.T("cmd.usage_command_subdomain"))
	fmt.Fprintln(a.stderr, i18n.T("cmd.usage_command_forms"))
	fmt.Fprintln(a.stderr, i18n.T("cmd.usage_command_email"))
	fmt.Fprintln(a.stderr, i18n.T("cmd.usage_command_version"))
	fmt.Fprintln(a.stderr, i18n.T("cmd.usage_command_language"))
	fmt.Fprintln(a.stderr, i18n.T("cmd.usage_command_upgrade"))
	fmt.Fprintln(a.stderr, "")
	fmt.Fprintln(a.stderr, i18n.T("cmd.usage_env_header"))
	fmt.Fprintln(a.stderr, i18n.T("cmd.usage_env_api_key"))
	fmt.Fprintln(a.stderr, "")
	fmt.Fprintln(a.stderr, i18n.T("cmd.usage_env_cdn"))
}

package forms

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/kamakiri-labs/kamakiri/internal/api"
	"github.com/kamakiri-labs/kamakiri/internal/i18n"
	"github.com/kamakiri-labs/kamakiri/internal/streamui"
	"github.com/kamakiri-labs/kamakiri/internal/syncwait"
	"github.com/kamakiri-labs/kamakiri/internal/testhooks"
)

// ErrReported marks a `forms test` that ended with a ✗ line already on stdout,
// so the command layer exits 1 without echoing anything more.
var ErrReported = errors.New("forms test failed (already reported)")

// EnvTestEdge, when set to a host:port, sends the test post and every request
// of the success-page fetch over plain HTTP to that address, with the Host and
// Origin of the URL as written, for a harness that runs the edge locally. It
// is honoured only in a build made with the testhooks tag: in any other build
// a user's binary would otherwise send a test's token, in the clear, to
// whatever address its environment names.
const EnvTestEdge = "KAMAKIRI_FORMS_TEST_EDGE"

// testMessage is the one field a test post carries. It is data rather than
// copy, so it is the same in every language.
const testMessage = "This is a test submission sent by kamakiri forms test."

// testSubject is the subject the server gives a test submission's mail, built
// from the site's label and the form's name. Like the mail it names, it is
// the same in every language.
const testSubject = "[%[1]s/%[2]s] Test submission from %[1]s / %[1]s からのテスト送信"

// testHeader is the header that marks a post as a test, holding its token.
const testHeader = "Kamakiri-Forms-Test"

// The rules a test post can meet whose numbers its refusal line states. The
// API does not return them, so they are stated from here, as dailyMailLimit is.
const (
	siteRateLimit     = 10  // posts a minute from one IP address to one site's forms
	allSitesRateLimit = 30  // posts a minute from one IP address to all sites' forms
	formStorageCap    = 100 // posts one form stores a day
	siteStorageCap    = 500 // posts one site's forms store a day
)

// answerBodyCap is how much of an answer from the site is read before the
// connection is let go. Only the status counts, so the body is read only far
// enough to let a small answer finish cleanly.
const answerBodyCap = 4 << 10

// maxRedirects is how many redirects the success-page fetch follows.
const maxRedirects = 10

var signalCtx = func() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// The command's seams, each replaced by its tests: the poll cadence of its
// waits, their clock, the terminal check, the transport its requests to the
// site go through (nil for a clone of Go's default), and the deadline over
// the post and over the whole success-page fetch.
var (
	pollSchedule    = syncwait.DefaultSchedule
	now             = time.Now
	isTerminal      = streamui.IsTerminalWriter
	siteTransport   http.RoundTripper
	requestDeadline = 30 * time.Second
)

// The terminal answers a wait's step records, which the caller words once the
// wait has returned. None reaches a user as it is.
var (
	errFormGone       = errors.New("form gone")
	errMailFailed     = errors.New("test mail failed")
	errCannotBeMailed = errors.New("destination cannot be mailed")
)

// Test implements `kamakiri forms test <form>`: it starts a test, posts a test
// submission to the form's real address as a visitor's browser would, reads
// how the server judged it, checks the success page, and waits until the
// submission's mail is handed to the mail service.
//
// A refusal before anything is posted is returned for the caller to print on
// stderr, a deploy key's included, which resolve has the server refuse before
// the form is looked up. From the post on, every line goes to out and a ✗ end
// returns ErrReported; a Ctrl-C prints its stop line and returns
// syncwait.ErrInterrupted. A wait whose reads keep failing returns the last
// error held to the display rule, and a version refusal comes back bare.
//
// The test post carries no credential of the CLI's: it is sent by a client of
// its own, with no cookie jar, following no redirect, to an https URL only.
// The token is put in the post's header and nowhere else.
func Test(client APIClient, arg string, out io.Writer) error {
	deployKey, err := requireCredentials()
	if err != nil {
		return err
	}
	form, named, err := resolve(client, arg, deployKey)
	if err != nil {
		return err
	}
	test, err := client.StartFormTest(form.ID)
	if err != nil {
		return startError(client, form, named, err)
	}

	ctx, stop := signalCtx()
	defer stop()

	r := &formTestRun{
		client: client,
		form:   form,
		test:   test,
		out:    out,
		label:  OneLine(form.Label),
		edge:   testhooks.Getenv(EnvTestEdge),
		tty:    isTerminal(out),
	}
	return r.run(ctx)
}

// startError words a refusal of the start, from its code and never from the
// server's message, except where the CLI has no words of its own for it.
func startError(client APIClient, form *api.Form, named naming, err error) error {
	if errors.Is(err, api.ErrUpgradeRequired) {
		return err
	}
	var apiErr *api.ErrorResponse
	if !errors.As(err, &apiErr) {
		return MapError(err)
	}
	label := OneLine(form.Label)
	switch apiErr.Code {
	case "form_not_found":
		return named.readError(err)
	case "form_test_rate_limited":
		if apiErr.RetryAfter <= 0 {
			return MapError(err)
		}
		minutes := apiErr.RetryAfter / 60
		if apiErr.RetryAfter%60 != 0 {
			minutes++
		}
		if minutes == 1 {
			return errors.New(i18n.T("forms.err_test_rate_limited_one"))
		}
		return errors.New(i18n.Tf("forms.err_test_rate_limited_many", minutes))
	case "form_not_declared":
		undeclared := *form
		undeclared.State = "not_declared"
		if line, ok := inlineStateLine(undeclared); ok {
			return errors.New(i18n.Tf("forms.err_test_cannot_be_tested", label, line))
		}
	case "form_not_served":
		return errors.New(i18n.Tf("forms.err_test_not_served", OneLine(form.Site.Label)))
	case "form_not_mailing":
		if form.State == apiErr.State {
			if line, ok := inlineStateLine(*form); ok {
				return errors.New(i18n.Tf("forms.err_test_cannot_be_tested", label, line))
			}
			return MapError(err)
		}
		// The form changed between the read that named it and the start, so
		// the line is built from a fresh read, never from a state the
		// resolved form does not hold.
		fresh, readErr := client.GetForm(form.ID)
		if readErr != nil {
			if isFormNotFound(readErr) {
				return named.readError(readErr)
			}
			return MapError(err)
		}
		if fresh.State != "ready" {
			if line, ok := inlineStateLine(*fresh); ok {
				return errors.New(i18n.Tf("forms.err_test_cannot_be_tested", label, line))
			}
		}
	}
	return MapError(err)
}

func isFormNotFound(err error) bool {
	var apiErr *api.ErrorResponse
	return errors.As(err, &apiErr) && apiErr.Code == "form_not_found"
}

// formTestRun is one run of the command once the test has started.
type formTestRun struct {
	client APIClient
	form   *api.Form
	test   *api.StartedFormTest
	out    io.Writer
	label  string
	edge   string
	tty    bool

	// target is the test URL as written, which the https check, the Origin,
	// the success page's host and the redirect rule are all judged on, the
	// hook or not.
	target *url.URL
	site   *http.Client
}

// postResult is what the post got: the status of an answer, or the error
// that ended it with none, and whether its request was written.
type postResult struct {
	answered bool
	status   int
	written  bool
	err      error
}

func (r *formTestRun) run(ctx context.Context) error {
	fmt.Fprintln(r.out, i18n.Tf("forms.test_posting", OneLine(r.test.URL)))

	target, ok := postableURL(r.test.URL)
	if !ok {
		fmt.Fprintln(r.out, i18n.Tf("forms.test_not_sent", i18n.T("forms.test_not_https")))
		return ErrReported
	}
	r.target = target
	r.site = newSiteClient()
	defer r.site.CloseIdleConnections()

	post := r.post(ctx)
	var err error
	switch {
	case ctx.Err() != nil:
		fmt.Fprintln(r.out, r.stopLine(false))
		return syncwait.ErrInterrupted
	case post.answered && !mayHaveArrived(post.status):
		err = r.readAnswered(ctx, post)
	case post.answered || post.written:
		err = r.awaitArrival(ctx, post)
	default:
		fmt.Fprintln(r.out, i18n.Tf("forms.test_not_sent", reason(post.err)))
		return ErrReported
	}
	if err != nil {
		return err
	}

	fmt.Fprintln(r.out, i18n.T("forms.test_stored"))
	if r.form.SuccessPath != nil {
		if err := r.checkSuccessPage(ctx, *r.form.SuccessPath); err != nil {
			return err
		}
	}
	return r.awaitMail(ctx)
}

// postableURL parses the test URL and accepts it only as an https URL with a
// host and no user information: Go would send user information as an
// Authorization header, and anything but https would carry the token in the
// clear.
func postableURL(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return nil, false
	}
	return u, true
}

// newSiteClient builds the client every request to the site goes through, a
// new one for each run and never the API client: it has no cookie jar and
// follows no redirect itself.
func newSiteClient() *http.Client {
	transport := siteTransport
	if transport == nil {
		transport = http.DefaultTransport.(*http.Transport).Clone()
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// request builds a request for u as written. Under the test hook it goes to
// the edge over plain HTTP instead, carrying u's host in Host.
func (r *formTestRun) request(ctx context.Context, method string, u *url.URL, body io.Reader) (*http.Request, error) {
	if r.edge == "" {
		return http.NewRequestWithContext(ctx, method, u.String(), body)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+r.edge+u.RequestURI(), body)
	if err != nil {
		return nil, err
	}
	req.Host = u.Host
	return req, nil
}

// post sends the test post once. It counts as written only once Go reports
// the request written with no error (writtenTrace): a failure before that
// could not have reached the site, and one after it may have.
func (r *formTestRun) post(ctx context.Context) postResult {
	ctx, cancel := context.WithTimeout(ctx, requestDeadline)
	defer cancel()

	var written atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, writtenTrace(&written))

	body := url.Values{"message": {testMessage}}.Encode()
	req, err := r.request(ctx, http.MethodPost, r.target, strings.NewReader(body))
	if err != nil {
		return postResult{err: err}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Origin", r.target.Scheme+"://"+r.target.Host)
	req.Header.Set(testHeader, r.test.Token)

	resp, err := r.site.Do(req)
	if err != nil {
		return postResult{written: written.Load(), err: err}
	}
	drain(resp)
	return postResult{answered: true, status: resp.StatusCode, written: true}
}

// writtenTrace records in written that Go has reported the request written
// with no error. Go's HTTP/1.1 transport reports it once the request is in
// the connection's buffer, before the buffer is flushed, so a flush that
// fails after it still counts as written: that errs toward waiting for the
// test, never toward reporting a post that arrived as not sent.
func writtenTrace(written *atomic.Bool) *httptrace.ClientTrace {
	return &httptrace.ClientTrace{
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				written.Store(true)
			}
		},
	}
}

// drain reads a little of an answer's body and closes it. A read that fails
// changes nothing: the status has already arrived.
func drain(resp *http.Response) {
	io.Copy(io.Discard, io.LimitReader(resp.Body, answerBodyCap))
	resp.Body.Close()
}

// mayHaveArrived reports whether a post answered with status may still have
// reached the forms: a timeout answered by something in front of them.
func mayHaveArrived(status int) bool {
	return status == http.StatusRequestTimeout || status == http.StatusGatewayTimeout || status == 524
}

// reason is an error as a line names it: without the `Post "<url>": ` prefix
// Go puts on a request's error, which under the test hook would name the
// edge, and held to the display rule.
func reason(err error) string {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	return OneLine(err.Error())
}

// stopLine is what a Ctrl-C prints: before the test is known to be stored,
// that the post may or may not have arrived, and after, that it will be
// mailed. Both point at `forms submissions`, where the outcome shows.
func (r *formTestRun) stopLine(stored bool) string {
	if stored {
		return i18n.Tf("forms.test_stopped_stored", r.label)
	}
	return i18n.Tf("forms.test_stopped_unanswered", r.label)
}

// waitOptions are the options every wait of the command shares.
func (r *formTestRun) waitOptions(stored bool) syncwait.Options {
	return syncwait.Options{
		Out:      r.out,
		StopLine: r.stopLine(stored),
		Schedule: pollSchedule,
		Now:      now,
		IsTTY:    r.tty,
	}
}

// readAnswered reads how the server judged a post that was answered: the
// first read that succeeds decides.
func (r *formTestRun) readAnswered(ctx context.Context, post postResult) error {
	var read *api.FormTest
	err := syncwait.Poll(ctx, r.waitOptions(false), func() (bool, error) {
		test, err := r.client.GetFormTest(r.form.ID, r.test.ID)
		if err != nil {
			if isFormNotFound(err) {
				return true, errFormGone
			}
			return false, err
		}
		read = test
		return true, nil
	})
	if err != nil {
		return r.waitError(err)
	}
	return r.judge(read, post)
}

// awaitArrival reads the test until it leaves issued, for a post that may
// have reached the forms with no answer reaching this machine. A state this
// CLI does not know keeps it waiting. It has no timer of its own: the token's
// expiry ends the test on the server's side.
func (r *formTestRun) awaitArrival(ctx context.Context, post postResult) error {
	opts := r.waitOptions(false)
	opts.TickText = i18n.T("forms.test_frame_arrival")
	var read *api.FormTest
	err := syncwait.Poll(ctx, opts, func() (bool, error) {
		test, err := r.client.GetFormTest(r.form.ID, r.test.ID)
		if err != nil {
			if isFormNotFound(err) {
				return true, errFormGone
			}
			return false, err
		}
		switch test.State {
		case "stored", "refused", "failed", "expired":
			read = test
			return true, nil
		}
		return false, nil
	})
	if err != nil {
		return r.waitError(err)
	}
	return r.judge(read, post)
}

// waitError ends the command on a wait that did not resolve to a reading:
// the interrupt and the version refusal as they are, a form found gone with
// the torn-down line, and a wait whose reads kept failing with the last
// error held to the display rule, for the caller to print on stderr.
func (r *formTestRun) waitError(err error) error {
	switch {
	case errors.Is(err, syncwait.ErrInterrupted), errors.Is(err, api.ErrUpgradeRequired):
		return err
	case errors.Is(err, errFormGone):
		fmt.Fprintln(r.out, i18n.Tf("forms.test_torn_down", r.label))
		return ErrReported
	}
	return MapError(err)
}

// judge words the outcome of the post from the test: nil when it is stored,
// and otherwise the ✗ line for how it ended, printed, and ErrReported.
func (r *formTestRun) judge(test *api.FormTest, post postResult) error {
	switch test.State {
	case "stored":
		return nil
	case "refused":
		fmt.Fprintln(r.out, r.refusalLine(test.Refusal, post))
	case "failed":
		got := i18n.T("forms.test_no_answer")
		if post.answered {
			got = strconv.Itoa(post.status)
		}
		fmt.Fprintln(r.out, i18n.Tf("forms.test_failed", got, r.label))
	case "expired":
		fmt.Fprintln(r.out, r.unreadLine(post))
	default:
		// Still issued, or a state this CLI does not know, which reads as
		// issued: nothing reached the forms.
		if post.answered && post.status >= 500 && post.status <= 599 {
			fmt.Fprintln(r.out, i18n.Tf("forms.test_answered_5xx", post.status, r.label, OneLine(r.form.ID)))
		} else {
			fmt.Fprintln(r.out, r.unreadLine(post))
		}
	}
	return ErrReported
}

// unreadLine words a post that never became a stored or refused test. A 429
// is named as such, since it can come from a limit in front of the site or
// from ours refusing the test lookup, and the CLI cannot tell which. Any other
// answer, or none, reads as lost on the way.
func (r *formTestRun) unreadLine(post postResult) string {
	if post.answered && post.status == http.StatusTooManyRequests {
		return i18n.T("forms.test_answered_429")
	}
	return i18n.Tf("forms.test_did_not_reach", answerText(post))
}

// answerText is what the post got, as the did-not-reach line names it.
func answerText(post postResult) string {
	if post.answered {
		return i18n.Tf("forms.test_answered", post.status)
	}
	return i18n.Tf("forms.test_no_answer_reason", reason(post.err))
}

// refusalStatus is the status each rule answers a refused post with. A refusal
// line names it whatever answer, if any, reached this machine, since something
// in front of the site may have changed it.
var refusalStatus = map[string]int{
	"body_too_large":           413,
	"rate_limited_all_sites":   429,
	"rate_limited_site":        429,
	"unsupported_content_type": 415,
	"malformed":                400,
	"field_limit":              413,
	"not_declared":             404,
	"foreign_origin":           403,
	"storage_cap_form":         429,
	"storage_cap_site":         429,
	"honeypot_cap":             303,
}

// refusalLine is the ✗ line for a test post a rule refused. The rules a test
// post can meet have lines of their own; the others, which a post this command
// builds should never meet, and any rule this CLI does not know, share one.
func (r *formTestRun) refusalLine(refusal *string, post postResult) string {
	key := ""
	if refusal != nil {
		key = *refusal
	}
	word, known := refusalWord(key)
	rule := ""
	if known {
		rule = i18n.Tf("forms.test_refusal_rule", refusalStatus[key], word)
	}
	site := OneLine(r.form.Site.Label)
	switch key {
	case "rate_limited_site":
		return i18n.Tf("forms.test_refused_rate_limited_site", rule, siteRateLimit, site)
	case "rate_limited_all_sites":
		return i18n.Tf("forms.test_refused_rate_limited_all_sites", rule, allSitesRateLimit)
	case "storage_cap_form":
		return i18n.Tf("forms.test_refused_storage_cap_form", rule, r.label, formStorageCap)
	case "storage_cap_site":
		return i18n.Tf("forms.test_refused_storage_cap_site", rule, site, siteStorageCap)
	case "not_declared":
		return i18n.Tf("forms.test_refused_not_declared", rule, r.label)
	case "foreign_origin":
		return i18n.Tf("forms.test_refused_foreign_origin", rule, OneLine(r.target.Hostname()))
	}
	if !known {
		rule = OneLine(key)
		if post.answered {
			rule = i18n.Tf("forms.test_refusal_rule", post.status, rule)
		}
	}
	return i18n.Tf("forms.test_refused_other", rule, OneLine(r.form.ID))
}

// checkSuccessPage fetches the form's success page as a visitor's browser
// would after posting, and warns when it does not end with a 200. A warning
// changes nothing about the exit.
//
// The redirects are followed here, one request at a time, rather than by Go:
// each Location is resolved against the URL as written, never against an
// address dialled under the test hook, and followed only to an https URL on
// the default port of one of the site's hosts.
func (r *formTestRun) checkSuccessPage(ctx context.Context, path string) error {
	shown := "https://" + r.target.Host + encodeLocation(path)
	first, err := url.Parse(shown)
	if err != nil {
		fmt.Fprintln(r.out, i18n.Tf("forms.test_success_unfetched", OneLine(shown), reason(err)))
		return nil
	}
	// A path that does not start with a slash can turn the joined string into
	// user information, a longer host or another port, so the first request
	// is checked against the host of the post before anything is sent.
	if first.User != nil || first.Host != r.target.Host {
		fmt.Fprintln(r.out, i18n.Tf("forms.test_success_unfetched", OneLine(shown), i18n.T("forms.test_err_success_off_host")))
		return nil
	}

	fetchCtx, cancel := context.WithTimeout(ctx, requestDeadline)
	defer cancel()

	status := 0
	var lastErr error
	current := first
	for followed := 0; ; followed++ {
		code, location, err := r.get(fetchCtx, current)
		if ctx.Err() != nil {
			fmt.Fprintln(r.out, r.stopLine(true))
			return syncwait.ErrInterrupted
		}
		if err != nil {
			lastErr = err
			break
		}
		status = code
		if code < 300 || code > 399 || location == "" || followed == maxRedirects {
			break
		}
		next, err := current.Parse(location)
		if err != nil || !r.onSite(next) {
			break
		}
		current = next
	}

	switch {
	case status == http.StatusOK:
		fmt.Fprintln(r.out, i18n.Tf("forms.test_success_ok", OneLine(shown)))
	case status != 0:
		fmt.Fprintln(r.out, i18n.Tf("forms.test_success_status", OneLine(shown), status))
	default:
		fmt.Fprintln(r.out, i18n.Tf("forms.test_success_unfetched", OneLine(shown), reason(lastErr)))
	}
	return nil
}

// get sends one GET of the success fetch, with no header of the CLI's, and
// returns the status and the Location it answered with.
func (r *formTestRun) get(ctx context.Context, u *url.URL) (int, string, error) {
	req, err := r.request(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, "", err
	}
	resp, err := r.site.Do(req)
	if err != nil {
		return 0, "", err
	}
	drain(resp)
	return resp.StatusCode, resp.Header.Get("Location"), nil
}

// onSite reports whether the success fetch may follow a redirect to u: https,
// no user information, the default port, and a host of the site.
func (r *formTestRun) onSite(u *url.URL) bool {
	if u.Scheme != "https" || u.User != nil {
		return false
	}
	if port := u.Port(); port != "" && port != "443" {
		return false
	}
	return slices.Contains(r.form.Hosts, strings.ToLower(u.Hostname()))
}

// encodeLocation encodes a success path as the form's redirect encodes it in
// its Location: each byte outside 0x21 to 0x7E becomes `%` and two upper-case
// hex digits, and every other byte is kept, `%`, `?` and `#` included.
func encodeLocation(path string) string {
	var b strings.Builder
	for i := 0; i < len(path); i++ {
		c := path[i]
		if c < 0x21 || c > 0x7E {
			b.WriteByte('%')
			b.WriteByte(hexDigits[c>>4])
			b.WriteByte(hexDigits[c&0x0F])
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

// The frames of the mail wait, by what the last read of the test said.
const (
	frameHanding = iota
	frameRetrying
	frameDeployNotice
)

// awaitMail reads the test until its submission's mail is handed to the mail
// service, or can no longer be, or the form is gone. Its row's frame follows
// what each read said.
func (r *formTestRun) awaitMail(ctx context.Context) error {
	// The catalogue is read here rather than in the step, which runs on a
	// goroutine of its own and may outlive the wait after an interrupt.
	frames := [...]string{
		frameHanding:      i18n.T("forms.test_frame_handing"),
		frameRetrying:     i18n.T("forms.test_frame_retrying"),
		frameDeployNotice: i18n.T("forms.test_frame_deploy_notice"),
	}
	frame := frameHanding

	opts := r.waitOptions(true)
	opts.TickTextFunc = func() string { return frames[frame] }

	var mailedTo *api.MailedTo
	var blocked api.Form
	err := syncwait.Poll(ctx, opts, func() (bool, error) {
		test, err := r.client.GetFormTest(r.form.ID, r.test.ID)
		if err != nil {
			if isFormNotFound(err) {
				return true, errFormGone
			}
			return false, err
		}
		frame = frameHanding
		if test.State != "stored" {
			return false, nil
		}
		submission := test.Submission
		if submission == nil {
			return true, errFormGone
		}
		switch submission.MailState {
		case "mailed":
			mailedTo = submission.MailedTo
			return true, nil
		case "failed":
			return true, errMailFailed
		case "retrying":
			frame = frameRetrying
		case "waiting":
			if submission.WaitingFor == nil {
				break
			}
			switch *submission.WaitingFor {
			case "deploy_notice":
				frame = frameDeployNotice
			case "destination":
				fresh, err := r.client.GetForm(r.form.ID)
				if err != nil {
					if isFormNotFound(err) {
						return true, errFormGone
					}
					return false, err
				}
				if state, ok := blockedState(*fresh); ok {
					blocked = *fresh
					blocked.State = state
					return true, errCannotBeMailed
				}
			}
		}
		return false, nil
	})

	switch {
	case err == nil:
		r.printMailed(mailedTo)
		return nil
	case errors.Is(err, errMailFailed):
		fmt.Fprintln(r.out, i18n.T("forms.test_mail_failed"))
		return ErrReported
	case errors.Is(err, errCannotBeMailed):
		line, _ := stateLine(blocked)
		fmt.Fprintln(r.out, i18n.Tf("forms.test_line_failed", line))
		return ErrReported
	}
	return r.waitError(err)
}

// blockedState is the form state a fresh read of the form gives its
// destination when the destination cannot be mailed, and false when it can,
// or when stateLine would have no line for it. A form no longer declared
// still mails what it holds, so for a named address the form's own state is
// not what decides.
func blockedState(form api.Form) (string, bool) {
	if form.To.LoginAddress {
		// Mail to the login address is held back only while it bounces, so a
		// submission that waits on it is waiting on a bounce, whatever the
		// form's own state says: a form no longer declared shows not_declared.
		// A ready form is the exception. A declared form that mails the login
		// address is ready exactly when the address is not bouncing, so the
		// destination became the login address between the read of the test
		// and the read of the form, and the mail will go out.
		if form.State == "ready" {
			return "", false
		}
		return "bouncing", true
	}
	if form.To.Address == "" {
		return "", false
	}
	switch form.To.State {
	case "waiting", "declined", "bouncing":
		return form.To.State, true
	}
	return "", false
}

// printMailed prints the two lines that end a test whose mail was handed
// over: where it went, and where to look for it. A submission whose record of
// where it went is gone falls back to the form's destination.
func (r *formTestRun) printMailed(to *api.MailedTo) {
	subject := fmt.Sprintf(testSubject, OneLine(r.form.Site.Label), OneLine(r.form.Name))
	login := r.form.To.LoginAddress
	address := r.form.To.Address
	if to != nil && (to.LoginAddress || to.Address != nil && *to.Address != "") {
		login = to.LoginAddress
		if to.Address != nil {
			address = *to.Address
		}
	}
	if login {
		fmt.Fprintln(r.out, i18n.T("forms.test_mailed_login"))
		fmt.Fprintln(r.out, i18n.Tf("forms.test_look_for_login", subject))
		return
	}
	address = OneLine(address)
	fmt.Fprintln(r.out, i18n.Tf("forms.test_mailed", address))
	fmt.Fprintln(r.out, i18n.Tf("forms.test_look_for", subject, address))
}

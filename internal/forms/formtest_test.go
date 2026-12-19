package forms

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kamakiri-labs/kamakiri/internal/api"
	"github.com/kamakiri-labs/kamakiri/internal/i18n"
	"github.com/kamakiri-labs/kamakiri/internal/streamui"
	"github.com/kamakiri-labs/kamakiri/internal/syncwait"
)

const (
	testFormID = "f_7Hq2xK9pLm"
	testID     = "t_8Hd3kQ9wZx"
	testURL    = "https://toto.com/_kamakiri/forms/contact"
	// testToken is the started test's token. Every run of the command is
	// swept for it: it may appear in the post's header and nowhere else.
	testToken = "t_8Hd3kQ9wZx.SECRETxTOKENxSECRETxTOKENxSECRETxTOKENxSECR"
)

const (
	postingLine             = "Posting a test submission to https://toto.com/_kamakiri/forms/contact\n"
	storedLine              = "✓ test submission stored\n"
	successLine             = "✓ success page answers 200: https://toto.com/thanks/\n"
	mailedLines             = "✓ mail sent to info@toto.com\n" + lookForLine
	lookForLine             = "Look for \"[toto.com/contact] Test submission from toto.com / toto.com からのテスト送信\" at info@toto.com, in spam too.\n"
	stoppedEarly            = "Stopped. The test post may or may not have arrived; run `kamakiri forms submissions toto.com/contact` to check.\n"
	stoppedStored           = "Stopped watching. The test submission is stored and will be mailed; run `kamakiri forms submissions toto.com/contact` to see its mail state.\n"
	tornDownLine            = "✗ toto.com/contact no longer exists; its site was torn down.\n"
	notHTTPSLine            = "✗ the test post could not be sent: the address the server gave is not an https URL this CLI can post to\n"
	handingFrame            = "⧗ sending the mail…"
	retryingFrame           = "⧗ the mail has not gone out yet; retrying"
	noticeFrame             = "⧗ waiting for this account's deploy notice to go out first"
	arrivalFrame            = "⧗ waiting to see whether the test post reached Kamakiri Forms…"
	answeredRateLimitedLine = "✗ the test post was answered 429 (rate limited) before Kamakiri Forms read it as a test. Run the test again in a minute. If it keeps happening, a CDN in front of the site may be limiting posts.\n"
	didNotReachTail         = ". Something between this machine and our servers may have stopped it, such as a CDN in front of the site that does not forward posts, or a previous host of the site that this machine still reaches.\n"
)

// swap replaces a package seam for one test.
func swap[T any](t *testing.T, p *T, v T) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

// testEnv is what a test of the command holds on to: the signal region it
// can cancel, as a Ctrl-C would, and a channel closed when the test ends,
// which a read held open waits on.
type testEnv struct {
	interrupt context.CancelFunc
	release   chan struct{}
}

// watchdog bounds a hung wait: past it the signal region is interrupted, so
// the command ends and its assertions fail with the cleanups run, instead of
// the package's own timeout killing the binary.
const watchdog = 20 * time.Second

// hold keeps a hook open until the test ends, or until the watchdog.
func (e *testEnv) hold() {
	select {
	case <-e.release:
	case <-time.After(watchdog):
	}
}

// setUpTest logs in and replaces every seam of the command: the signal
// region, a fast poll schedule, a clock that stands still (so no liveness
// token is ever due), no terminal, and a short deadline, so a hung request
// fails the test rather than the suite.
func setUpTest(t *testing.T) *testEnv {
	t.Helper()
	loggedIn(t)
	ctx, cancel := context.WithTimeout(context.Background(), watchdog)
	release := make(chan struct{})
	t.Cleanup(func() {
		close(release)
		cancel()
	})
	swap(t, &signalCtx, func() (context.Context, context.CancelFunc) { return ctx, func() {} })
	swap(t, &pollSchedule, func(time.Duration) time.Duration { return time.Millisecond })
	swap(t, &now, func() time.Time { return time.Date(2026, 12, 10, 5, 0, 0, 0, time.UTC) })
	swap(t, &isTerminal, func(io.Writer) bool { return false })
	swap(t, &requestDeadline, 5*time.Second)
	return &testEnv{interrupt: cancel, release: release}
}

// minuteClock reads a minute later each time it is read, so every poll of a
// wait lands a minute after the one before and draws a token.
func minuteClock(t *testing.T) {
	t.Helper()
	var mu sync.Mutex
	at := time.Date(2026, 12, 10, 5, 0, 0, 0, time.UTC)
	swap(t, &now, func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		at = at.Add(time.Minute)
		return at
	})
}

type siteRequest struct {
	method string
	uri    string
	host   string
	body   string
	header http.Header
	proto  int
	tls    bool
}

// site stands for the form's site: an httptest server every request of the
// command reaches, whatever host its URL names, since the injected transport
// dials the server for every address and verifies its certificate as
// example.com's. It records each request before handing it on.
type site struct {
	mu    sync.Mutex
	reqs  []siteRequest
	trips atomic.Int32
	srv   *httptest.Server
}

func (s *site) requests() []siteRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.reqs)
}

type countingTransport struct {
	inner http.RoundTripper
	n     *atomic.Int32
}

func (c countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.n.Add(1)
	return c.inner.RoundTrip(r)
}

// okSite answers a post with 200 and every other request with 200.
func okSite(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "{}") }

func newSite(t *testing.T, http2 bool, handle http.HandlerFunc) *site {
	t.Helper()
	s := &site{}
	s.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.reqs = append(s.reqs, siteRequest{
			method: r.Method, uri: r.RequestURI, host: r.Host, body: string(body),
			header: r.Header.Clone(), proto: r.ProtoMajor, tls: r.TLS != nil,
		})
		s.mu.Unlock()
		handle(w, r)
	}))
	s.srv.EnableHTTP2 = http2
	s.srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	s.srv.StartTLS()
	t.Cleanup(s.srv.Close)

	tr := s.srv.Client().Transport.(*http.Transport).Clone()
	tr.TLSClientConfig.ServerName = "example.com"
	addr := s.srv.Listener.Addr().String()
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
	swap(t, &siteTransport, http.RoundTripper(countingTransport{inner: tr, n: &s.trips}))
	return s
}

// holdUntilCancelled keeps a request open until the client gives up on it,
// then drops the connection with no answer. Returning instead would write a
// 200, and a client that gives up on a TLS connection sends its close alert
// before it closes the socket, so that 200 can reach it in between and be
// taken for the answer.
func holdUntilCancelled(r *http.Request) {
	select {
	case <-r.Context().Done():
	case <-time.After(20 * time.Second):
	}
	panic(http.ErrAbortHandler)
}

func testForm() api.Form {
	f := mailing(form(testFormID, "toto.com", "contact"), "info@toto.com", "confirmed")
	f.Hosts = []string{"toto.com", "www.toto.com"}
	f.SuccessPath = ptr("/thanks/")
	return f
}

func started(url string) *api.StartedFormTest {
	return &api.StartedFormTest{ID: testID, URL: url, Token: testToken, ExpiresAt: "2026-12-10T05:10:00Z"}
}

func testClient(f api.Form, reads ...fakeTestRead) *fakeClient {
	return &fakeClient{
		lists:     map[string]*api.FormList{"toto.com": {Forms: []api.Form{f}}},
		started:   started(testURL),
		testReads: reads,
	}
}

func testState(state string) fakeTestRead {
	return fakeTestRead{test: &api.FormTest{ID: testID, State: state}}
}

func refusedBy(key string) fakeTestRead {
	return fakeTestRead{test: &api.FormTest{ID: testID, State: "refused", Refusal: ptr(key)}}
}

func storedIn(mailState string, waitingFor *string, mailedTo *api.MailedTo) fakeTestRead {
	return fakeTestRead{test: &api.FormTest{ID: testID, State: "stored", Submission: &api.Submission{
		ID: "s_9Xc2vB7nMq", ReceivedAt: "2026-12-10T05:00:02Z", Host: "toto.com", Origin: ptr("toto.com"),
		Flags: []string{"test"}, MailState: mailState, WaitingFor: waitingFor, MailedTo: mailedTo,
		Fields: []api.SubmissionField{{Name: "message", Value: testMessage}},
	}}}
}

func waiting() fakeTestRead { return storedIn("waiting", nil, nil) }

func mailedTo(address string) fakeTestRead {
	return storedIn("mailed", nil, &api.MailedTo{Address: ptr(address)})
}

func readFails(err error) fakeTestRead { return fakeTestRead{err: err} }

// runTest runs the command and sweeps what it printed and what it returned
// for the token, whatever the path.
func runTest(t *testing.T, client *fakeClient, arg string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := Test(client, arg, &out)
	if strings.Contains(out.String(), testToken) || strings.Contains(out.String(), "SECRETxTOKEN") {
		t.Errorf("stdout holds the token:\n%s", out.String())
	}
	if err != nil && strings.Contains(err.Error(), "SECRETxTOKEN") {
		t.Errorf("error holds the token: %v", err)
	}
	return out.String(), err
}

func assertOut(t *testing.T, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("stdout:\n%s\nwant:\n%s\n(got %q)", got, want, got)
	}
}

func assertReported(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, ErrReported) {
		t.Errorf("error = %v, want ErrReported", err)
	}
}

func TestTestHappyPathByteForByte(t *testing.T) {
	for _, tc := range []struct {
		name  string
		form  func() api.Form
		reads []fakeTestRead
		want  string
		gets  []string
	}{
		{
			name:  "a named address",
			form:  testForm,
			reads: []fakeTestRead{testState("stored"), waiting(), mailedTo("info@toto.com")},
			want:  postingLine + storedLine + successLine + mailedLines,
			gets:  []string{"/thanks/"},
		},
		{
			name: "the login address",
			form: func() api.Form {
				f := testForm()
				f.To = api.FormTo{LoginAddress: true, State: "login_address"}
				return f
			},
			reads: []fakeTestRead{testState("stored"), storedIn("mailed", nil, &api.MailedTo{LoginAddress: true})},
			want: postingLine + storedLine + successLine +
				"✓ mail sent to your login address\n" +
				"Look for \"[toto.com/contact] Test submission from toto.com / toto.com からのテスト送信\" in your login address's inbox, in spam too.\n",
			gets: []string{"/thanks/"},
		},
		{
			name: "no success path",
			form: func() api.Form {
				f := testForm()
				f.SuccessPath = nil
				return f
			},
			reads: []fakeTestRead{testState("stored"), mailedTo("info@toto.com")},
			want:  postingLine + storedLine + mailedLines,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setUpTest(t)
			s := newSite(t, false, okSite)
			client := testClient(tc.form(), tc.reads...)

			out, err := runTest(t, client, "toto.com/contact")
			if err != nil {
				t.Fatalf("error = %v, want nil", err)
			}
			assertOut(t, out, tc.want)

			var gets []string
			reqs := s.requests()
			for _, r := range reqs[1:] {
				gets = append(gets, r.method+" "+r.uri)
			}
			if reqs[0].method != "POST" || reqs[0].uri != "/_kamakiri/forms/contact" {
				t.Errorf("first request = %s %s, want the post", reqs[0].method, reqs[0].uri)
			}
			var want []string
			for _, g := range tc.gets {
				want = append(want, "GET "+g)
			}
			if !slices.Equal(gets, want) {
				t.Errorf("requests after the post = %q, want %q", gets, want)
			}
			calls := client.recorded()
			if calls[0] != `ListForms "toto.com"` || calls[1] != "StartFormTest "+testFormID {
				t.Errorf("calls = %q, want the listing then the start", calls)
			}
			for _, call := range calls[2:] {
				if call != "GetFormTest "+testFormID+" "+testID {
					t.Errorf("call %q, want only reads of the test after the start", call)
				}
			}
		})
	}
}

// The post carries the form's fields and our headers and nothing of the
// CLI's: no API key, no cookie, no User-Agent of ours. A cookie the post's
// answer sets is not sent by the success fetch, which sends no header of ours
// at all.
func TestTestPostHeadersAndBody(t *testing.T) {
	setUpTest(t)
	s := newSite(t, false, func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "session", Value: "abc", Path: "/"})
		io.WriteString(w, "{}")
	})
	client := testClient(testForm(), testState("stored"), mailedTo("info@toto.com"))

	if _, err := runTest(t, client, "toto.com/contact"); err != nil {
		t.Fatalf("error = %v", err)
	}
	reqs := s.requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want the post and the success fetch", len(reqs))
	}

	post := reqs[0]
	if post.method != "POST" || post.uri != "/_kamakiri/forms/contact" || post.host != "toto.com" || !post.tls {
		t.Errorf("post = %s %s to %s (TLS %v), want POST /_kamakiri/forms/contact to toto.com over TLS", post.method, post.uri, post.host, post.tls)
	}
	if want := "message=This+is+a+test+submission+sent+by+kamakiri+forms+test."; post.body != want {
		t.Errorf("post body = %q, want %q", post.body, want)
	}
	for name, want := range map[string]string{
		"Content-Type":        "application/x-www-form-urlencoded",
		"Accept":              "application/json",
		"Origin":              "https://toto.com",
		"Kamakiri-Forms-Test": testToken,
	} {
		if got := post.header.Values(name); len(got) != 1 || got[0] != want {
			t.Errorf("post header %s = %q, want %q", name, got, want)
		}
	}
	if ua := post.header.Get("User-Agent"); !strings.HasPrefix(ua, "Go-http-client/") {
		t.Errorf("post User-Agent = %q, want Go's default", ua)
	}
	allowed := []string{"Accept", "Accept-Encoding", "Content-Length", "Content-Type", "Kamakiri-Forms-Test", "Origin", "User-Agent"}
	for name := range post.header {
		if !slices.Contains(allowed, name) {
			t.Errorf("post carries header %s: %q", name, post.header[name])
		}
	}

	fetch := reqs[1]
	if fetch.method != "GET" || fetch.uri != "/thanks/" || fetch.host != "toto.com" || fetch.body != "" {
		t.Errorf("fetch = %s %s to %s with body %q, want GET /thanks/ to toto.com", fetch.method, fetch.uri, fetch.host, fetch.body)
	}
	for name := range fetch.header {
		if !slices.Contains([]string{"Accept-Encoding", "User-Agent"}, name) {
			t.Errorf("success fetch carries header %s: %q", name, fetch.header[name])
		}
	}
}

// The Origin names the URL's scheme and host as written, its port included.
func TestTestPostOriginKeepsThePort(t *testing.T) {
	setUpTest(t)
	s := newSite(t, false, okSite)
	client := testClient(testForm(), testState("stored"), mailedTo("info@toto.com"))
	client.started = started("https://toto.com:8443/_kamakiri/forms/contact")

	if _, err := runTest(t, client, "toto.com/contact"); err != nil {
		t.Fatalf("error = %v", err)
	}
	post := s.requests()[0]
	if got := post.header.Get("Origin"); got != "https://toto.com:8443" {
		t.Errorf("Origin = %q, want https://toto.com:8443", got)
	}
	if post.host != "toto.com:8443" {
		t.Errorf("Host = %q, want toto.com:8443", post.host)
	}
}

// A redirect answer to the post is not followed: the outcome is read from the
// test, and the site sees the post alone.
func TestTestPostRedirectIsNotFollowed(t *testing.T) {
	setUpTest(t)
	s := newSite(t, false, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://toto.com/elsewhere", http.StatusSeeOther)
	})
	f := testForm()
	f.SuccessPath = nil
	client := testClient(f, testState("stored"), mailedTo("info@toto.com"))

	out, err := runTest(t, client, "toto.com/contact")
	if err != nil {
		t.Fatalf("error = %v", err)
	}
	assertOut(t, out, postingLine+storedLine+mailedLines)
	if reqs := s.requests(); len(reqs) != 1 {
		t.Errorf("site saw %d requests, want the post alone", len(reqs))
	}
}

func apiRefusal(code, message string) *api.ErrorResponse {
	return &api.ErrorResponse{Code: code, Message: message}
}

// Each refusal of the start is one line on stderr, worded from its code, and
// nothing is posted.
func TestTestStartRefusals(t *testing.T) {
	declared := testForm()
	notDeclared := testForm()
	notDeclared.Declared, notDeclared.State, notDeclared.Hosts = false, "not_declared", []string{}
	declinedForm := mailing(testForm(), "info@toto.com", "declined")
	declinedForm.State = "declined"
	waitingForm := mailing(testForm(), "info@toto.com", "waiting")
	waitingForm.State = "waiting"
	bouncingForm := mailing(testForm(), "info@toto.com", "bouncing")
	bouncingForm.State = "bouncing"
	bouncingLogin := testForm()
	bouncingLogin.To = api.FormTo{LoginAddress: true, State: "bouncing"}
	bouncingLogin.State = "bouncing"

	notMailing := func(state string) *api.ErrorResponse {
		e := apiRefusal("form_not_mailing", "The form cannot mail.")
		e.State = state
		return e
	}
	rateLimited := func(seconds int) *api.ErrorResponse {
		e := apiRefusal("form_test_rate_limited", "Too many form tests. \x1b[31m")
		e.RetryAfter = seconds
		return e
	}

	const declinedLine = "toto.com/contact cannot be tested: info@toto.com declined, so posts are stored but not mailed. Name another address in to= and deploy."
	for _, tc := range []struct {
		name      string
		form      api.Form
		arg       string
		startErr  error
		formReads []fakeFormRead
		want      string
		gets      int
	}{
		{name: "form gone, by address", form: declared, arg: "toto.com/contact", startErr: formNotFound(),
			want: `toto.com has no form named contact. Run "kamakiri forms list toto.com" to see its forms`},
		{name: "form gone, by ID", form: declared, arg: testFormID, startErr: formNotFound(),
			want: "no form with ID f_7Hq2xK9pLm in this account"},
		{name: "rate limited for a second", form: declared, startErr: rateLimited(1),
			want: "you've run many form tests recently. Try again in about 1 minute"},
		{name: "rate limited for a minute", form: declared, startErr: rateLimited(60),
			want: "you've run many form tests recently. Try again in about 1 minute"},
		{name: "rate limited past a minute", form: declared, startErr: rateLimited(61),
			want: "you've run many form tests recently. Try again in about 2 minutes"},
		{name: "rate limited at the top of an int", form: declared, startErr: rateLimited(math.MaxInt),
			want: "you've run many form tests recently. Try again in about " + strconv.Itoa(math.MaxInt/60+1) + " minutes"},
		{name: "rate limited for an hour", form: declared, startErr: rateLimited(3600),
			want: "you've run many form tests recently. Try again in about 60 minutes"},
		{name: "rate limited with no usable wait", form: declared, startErr: rateLimited(0),
			want: `Too many form tests. \x1B[31m`},
		{name: "not declared", form: notDeclared, startErr: apiRefusal("form_not_declared", "Not declared."),
			want: "toto.com/contact cannot be tested: this form is no longer declared by the live deploy of toto.com, so posts to it are refused. Its stored submissions are kept until they are 14 days old."},
		{name: "not served", form: declared, startErr: apiRefusal("form_not_served", "Not served."),
			want: `no host of toto.com is serving, so the form cannot be posted to. Run "kamakiri status" in the site's directory to see its domains`},
		{name: "not mailing, declined", form: declinedForm, startErr: notMailing("declined"), want: declinedLine},
		{name: "not mailing, waiting", form: waitingForm, startErr: notMailing("waiting"),
			want: "toto.com/contact cannot be tested: info@toto.com has not confirmed yet; posts are stored, and mailed once it does. Run `kamakiri email register info@toto.com` to follow it, with --resend if its link was lost."},
		{name: "not mailing, bouncing", form: bouncingForm, startErr: notMailing("bouncing"),
			want: "toto.com/contact cannot be tested: mail to info@toto.com bounced, so posts are stored but not mailed. Run `kamakiri email register info@toto.com --resend` to send a new confirmation link, or name another address in to= and deploy."},
		{name: "not mailing, the login address bouncing", form: bouncingLogin, startErr: notMailing("bouncing"),
			want: "toto.com/contact cannot be tested: form mail to your login address bounced, so posts are stored but not mailed. It clears the next time you log in with `kamakiri login`."},
		{name: "not mailing, the state changed since the form was read", form: declared, startErr: notMailing("declined"),
			formReads: []fakeFormRead{{form: &declinedForm}}, want: declinedLine, gets: 1},
		{name: "not mailing, the fresh read says ready", form: declared, startErr: notMailing("declined"),
			formReads: []fakeFormRead{{form: &declared}}, want: "The form cannot mail.", gets: 1},
		{name: "not mailing, the fresh read fails", form: declared, startErr: notMailing("declined"),
			formReads: []fakeFormRead{{err: errors.New("connection reset")}}, want: "The form cannot mail.", gets: 1},
		{name: "not mailing, the form is gone on the fresh read", form: declared, startErr: notMailing("declined"),
			formReads: []fakeFormRead{{err: formNotFound()}},
			want:      `toto.com has no form named contact. Run "kamakiri forms list toto.com" to see its forms`, gets: 1},
		{name: "a deploy key", form: declared, startErr: deployKeyRefused(), want: deployKeyLine},
		{name: "an unknown refusal", form: declared, startErr: apiRefusal("brand_new", "Something \x1b[2J new."),
			want: `Something \x1B[2J new.`},
		{name: "no answer", form: declared, startErr: errors.New("request failed: dial tcp: \x07 refused"),
			want: `request failed: dial tcp: \x07 refused`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setUpTest(t)
			s := newSite(t, false, okSite)
			client := testClient(tc.form)
			client.forms = map[string]*api.Form{testFormID: &tc.form}
			client.startErr = tc.startErr
			client.formReads = tc.formReads
			arg := tc.arg
			if arg == "" {
				arg = "toto.com/contact"
			}

			out, err := runTest(t, client, arg)
			if err == nil || err.Error() != tc.want {
				t.Errorf("error = %v, want %q", err, tc.want)
			}
			if errors.Is(err, ErrReported) {
				t.Errorf("error is marked as reported, but nothing was printed")
			}
			assertOut(t, out, "")
			if n := s.trips.Load(); n != 0 {
				t.Errorf("%d requests reached the site, want none", n)
			}
			gets := 0
			for _, call := range client.recorded() {
				if call == "GetForm "+testFormID {
					gets++
				}
			}
			if arg == testFormID {
				gets-- // the read that resolved the ID
			}
			if gets != tc.gets {
				t.Errorf("fresh reads of the form = %d, want %d", gets, tc.gets)
			}
		})
	}
}

// A version refusal is returned bare, so the command layer prints the upgrade
// line as every command does.
func TestTestStartVersionRefusalIsReturnedBare(t *testing.T) {
	setUpTest(t)
	client := testClient(testForm())
	client.startErr = api.ErrUpgradeRequired
	if _, err := runTest(t, client, "toto.com/contact"); err != api.ErrUpgradeRequired {
		t.Errorf("error = %v, want api.ErrUpgradeRequired bare", err)
	}
}

// A test URL the CLI cannot post to safely is refused before anything is
// sent, so the token never leaves the machine.
func TestTestRefusesAURLItCannotPostTo(t *testing.T) {
	for _, url := range []string{
		"http://toto.com/_kamakiri/forms/contact",
		"https:///_kamakiri/forms/contact",
		"https://:443/_kamakiri/forms/contact",
		"https:toto.com/_kamakiri/forms/contact",
		"https://user:pass@toto.com/_kamakiri/forms/contact",
		"https://toto.com/%zz",
		"ftp://toto.com/x",
		"",
	} {
		t.Run(url, func(t *testing.T) {
			setUpTest(t)
			s := newSite(t, false, okSite)
			client := testClient(testForm())
			client.started = started(url)

			out, err := runTest(t, client, "toto.com/contact")
			assertReported(t, err)
			assertOut(t, out, "Posting a test submission to "+url+"\n"+notHTTPSLine)
			if n := s.trips.Load(); n != 0 {
				t.Errorf("%d requests reached the site, want none", n)
			}
		})
	}
}

// The URL is echoed under the display rule before it is checked.
func TestTestEchoesTheURLEscaped(t *testing.T) {
	setUpTest(t)
	newSite(t, false, okSite)
	client := testClient(testForm())
	client.started = started("https://toto.com/\x1b[31m\n")

	out, err := runTest(t, client, "toto.com/contact")
	assertReported(t, err)
	assertOut(t, out, `Posting a test submission to https://toto.com/\x1B[31m\x0A`+"\n"+notHTTPSLine)
}

// Each outcome of a post that was answered, read once from the test.
func TestTestOutcomeOfAnAnsweredPost(t *testing.T) {
	const otherLine = "A test post should never meet that rule; please contact us with the form's ID, f_7Hq2xK9pLm.\n"
	for _, tc := range []struct {
		name   string
		status int
		read   fakeTestRead
		want   string
	}{
		{"rate limited", 429, refusedBy("rate_limited_site"),
			"✗ the test post was refused (429, rate limited): more than 10 posts from this machine's IP address reached the forms of toto.com in the last minute. Run the test again in a minute.\n"},
		{"rate limited, all sites", 429, refusedBy("rate_limited_all_sites"),
			"✗ the test post was refused (429, rate limited (all sites)): more than 30 posts from this machine's IP address reached the forms of all sites in the last minute. Run the test again in a minute.\n"},
		{"form storage cap", 429, refusedBy("storage_cap_form"),
			"✗ the test post was refused (429, storage limit (form)): toto.com/contact has stored 100 posts today. It accepts posts again after 00:00 JST.\n"},
		{"site storage cap", 429, refusedBy("storage_cap_site"),
			"✗ the test post was refused (429, storage limit (site)): toto.com has stored 500 posts today across its forms. They accept posts again after 00:00 JST.\n"},
		{"not declared", 404, refusedBy("not_declared"),
			"✗ the test post was refused (404, form not declared): a deploy or rollback stopped declaring toto.com/contact while the test ran.\n"},
		{"foreign origin", 403, refusedBy("foreign_origin"),
			"✗ the test post was refused (403, foreign origin): toto.com stopped being a host of the site while the test ran. Run the test again to post through a host it has now.\n"},
		{"the rule's own status, whatever the post got", 200, refusedBy("foreign_origin"),
			"✗ the test post was refused (403, foreign origin): toto.com stopped being a host of the site while the test ran. Run the test again to post through a host it has now.\n"},
		{"body too large", 413, refusedBy("body_too_large"), "✗ the test post was refused (413, body too large). " + otherLine},
		{"wrong content type", 415, refusedBy("unsupported_content_type"), "✗ the test post was refused (415, wrong content type). " + otherLine},
		{"malformed", 400, refusedBy("malformed"), "✗ the test post was refused (400, malformed). " + otherLine},
		{"field limit", 413, refusedBy("field_limit"), "✗ the test post was refused (413, field too large or too many). " + otherLine},
		{"honeypot limit", 303, refusedBy("honeypot_cap"), "✗ the test post was refused (303, honeypot limit). " + otherLine},
		{"an unknown rule", 418, refusedBy("brand_new\x1b"), `✗ the test post was refused (418, brand_new\x1B). ` + otherLine},
		{"failed on our side", 503, testState("failed"),
			"✗ the test post failed on our side (503) and nothing was stored. Run `kamakiri forms test toto.com/contact` again in a moment.\n"},
		{"still issued after a 5xx", 502, testState("issued"),
			"✗ the test post was answered 502 and nothing reached Kamakiri Forms. Run `kamakiri forms test toto.com/contact` again in a moment; if it keeps failing, please contact us with the form's ID, f_7Hq2xK9pLm.\n"},
		{"an unknown state after a 5xx", 500, testState("pondering"),
			"✗ the test post was answered 500 and nothing reached Kamakiri Forms. Run `kamakiri forms test toto.com/contact` again in a moment; if it keeps failing, please contact us with the form's ID, f_7Hq2xK9pLm.\n"},
		{"still issued after another answer", 200, testState("issued"),
			"✗ the test post did not reach Kamakiri Forms (answered 200)" + didNotReachTail},
		{"expired", 403, testState("expired"),
			"✗ the test post did not reach Kamakiri Forms (answered 403)" + didNotReachTail},
		{"still issued after a 429", 429, testState("issued"), answeredRateLimitedLine},
		{"expired after a 429", 429, testState("expired"), answeredRateLimitedLine},
		{"an unknown state after a 429", 429, testState("pondering"), answeredRateLimitedLine},
		{"still issued after another 4xx", 403, testState("issued"),
			"✗ the test post did not reach Kamakiri Forms (answered 403)" + didNotReachTail},
		{"the site torn down", 200, readFails(formNotFound()), tornDownLine},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setUpTest(t)
			newSite(t, false, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(tc.status) })
			client := testClient(testForm(), tc.read)

			out, err := runTest(t, client, "toto.com/contact")
			assertReported(t, err)
			assertOut(t, out, postingLine+tc.want)
			if n := len(client.recorded()); n != 3 {
				t.Errorf("calls = %q, want one read of the test", client.recorded())
			}
		})
	}
}

// A post answered 408, 504 or 524 may have reached us, so the command waits
// until the test leaves issued, through a state it does not know too.
func TestTestWaitsForArrivalOnTheStatusesThatMayHaveArrived(t *testing.T) {
	for i, tc := range []struct {
		status int
		reads  []fakeTestRead
		want   string
	}{
		{504, []fakeTestRead{testState("issued"), testState("pondering"), testState("issued"), testState("stored"), mailedTo("info@toto.com")},
			storedLine + successLine + mailedLines},
		{504, []fakeTestRead{testState("issued"), testState("expired")},
			"✗ the test post did not reach Kamakiri Forms (answered 504)" + didNotReachTail},
		{408, []fakeTestRead{testState("failed")},
			"✗ the test post failed on our side (408) and nothing was stored. Run `kamakiri forms test toto.com/contact` again in a moment.\n"},
		{524, []fakeTestRead{testState("issued"), testState("failed")},
			"✗ the test post failed on our side (524) and nothing was stored. Run `kamakiri forms test toto.com/contact` again in a moment.\n"},
		{504, []fakeTestRead{testState("issued"), refusedBy("rate_limited_all_sites")},
			"✗ the test post was refused (429, rate limited (all sites)): more than 30 posts from this machine's IP address reached the forms of all sites in the last minute. Run the test again in a minute.\n"},
		{504, []fakeTestRead{testState("issued"), refusedBy("brand_new")},
			"✗ the test post was refused (504, brand_new). A test post should never meet that rule; please contact us with the form's ID, f_7Hq2xK9pLm.\n"},
		{504, []fakeTestRead{testState("issued"), readFails(formNotFound())}, tornDownLine},
	} {
		t.Run(fmt.Sprintf("%d, case %d", tc.status, i), func(t *testing.T) {
			setUpTest(t)
			newSite(t, false, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "POST" {
					w.WriteHeader(tc.status)
				}
			})
			client := testClient(testForm(), tc.reads...)

			out, err := runTest(t, client, "toto.com/contact")
			if strings.HasPrefix(tc.want, "✓") {
				if err != nil {
					t.Fatalf("error = %v", err)
				}
			} else {
				assertReported(t, err)
			}
			assertOut(t, out, postingLine+tc.want)
		})
	}
}

// A post whose body was sent but whose answer never came, the deadline
// passing, is waited on; the reason it got no answer is named.
func TestTestWaitsForArrivalAfterATimeoutPastTheBody(t *testing.T) {
	for i, tc := range []struct {
		reads []fakeTestRead
		want  string
	}{
		{[]fakeTestRead{testState("issued"), testState("expired")},
			"✗ the test post did not reach Kamakiri Forms (no answer: context deadline exceeded)" + didNotReachTail},
		{[]fakeTestRead{testState("failed")},
			"✗ the test post failed on our side (no answer) and nothing was stored. Run `kamakiri forms test toto.com/contact` again in a moment.\n"},
		{[]fakeTestRead{testState("issued"), refusedBy("brand_new")},
			"✗ the test post was refused (brand_new). A test post should never meet that rule; please contact us with the form's ID, f_7Hq2xK9pLm.\n"},
	} {
		t.Run(fmt.Sprintf("case %d", i), func(t *testing.T) {
			setUpTest(t)
			swap(t, &requestDeadline, 300*time.Millisecond)
			s := newSite(t, false, func(w http.ResponseWriter, r *http.Request) { holdUntilCancelled(r) })
			client := testClient(testForm(), tc.reads...)

			start := time.Now()
			out, err := runTest(t, client, "toto.com/contact")
			assertReported(t, err)
			assertOut(t, out, postingLine+tc.want)
			if elapsed := time.Since(start); elapsed < 300*time.Millisecond || elapsed > 5*time.Second {
				t.Errorf("the post took %s, want the 300ms deadline", elapsed)
			}
			if reqs := s.requests(); len(reqs) != 1 || reqs[0].body == "" {
				t.Errorf("site saw %d requests, want the post with its body", len(reqs))
			}
		})
	}
}

// The deadline covers the whole exchange, the connection included: a post
// held before its request is written could not be sent.
func TestTestDeadlineBeforeTheRequestIsWritten(t *testing.T) {
	setUpTest(t)
	swap(t, &requestDeadline, 300*time.Millisecond)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	t.Cleanup(func() {
		ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, conn := range conns {
			conn.Close()
		}
	})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, conn)
			mu.Unlock()
		}
	}()
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, ln.Addr().String())
	}
	swap(t, &siteTransport, http.RoundTripper(tr))
	client := testClient(testForm())

	out, err := runTest(t, client, "toto.com/contact")
	assertReported(t, err)
	assertOut(t, out, postingLine+"✗ the test post could not be sent: context deadline exceeded\n")
	assertCalls(t, client, `ListForms "toto.com"`, "StartFormTest "+testFormID)
}

// A post that fails before anything is written could not be sent, and the
// test is not read.
func TestTestPostThatCouldNotBeSent(t *testing.T) {
	t.Run("a refused connection", func(t *testing.T) {
		setUpTest(t)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := ln.Addr().String()
		ln.Close()
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		}
		swap(t, &siteTransport, http.RoundTripper(tr))
		client := testClient(testForm())

		out, err := runTest(t, client, "toto.com/contact")
		assertReported(t, err)
		want := postingLine + "✗ the test post could not be sent: dial tcp " + addr + ": connect: connection refused\n"
		assertOut(t, out, want)
		assertCalls(t, client, `ListForms "toto.com"`, "StartFormTest "+testFormID)
	})

	for _, http2 := range []bool{false, true} {
		t.Run(fmt.Sprintf("a certificate not trusted, HTTP/2 %v", http2), func(t *testing.T) {
			setUpTest(t)
			s := newSite(t, http2, okSite)
			tr := siteTransport.(countingTransport).inner.(*http.Transport).Clone()
			tr.TLSClientConfig.RootCAs = nil
			swap(t, &siteTransport, http.RoundTripper(tr))
			client := testClient(testForm())

			out, err := runTest(t, client, "toto.com/contact")
			assertReported(t, err)
			const prefix = postingLine + "✗ the test post could not be sent: tls: failed to verify certificate: x509: "
			if !strings.HasPrefix(out, prefix) || strings.Count(out, "\n") != 2 {
				t.Errorf("stdout:\n%s\nwant two lines starting %q", out, prefix)
			}
			if len(s.requests()) != 0 {
				t.Errorf("site saw a request")
			}
			assertCalls(t, client, `ListForms "toto.com"`, "StartFormTest "+testFormID)
		})
	}
}

// failingWrites is a connection whose writes all fail once it is handed to
// the transport, after its TLS handshake.
type failingWrites struct{ net.Conn }

func (failingWrites) Write([]byte) (int, error) { return 0, errors.New("write refused") }

// Go's HTTP/1.1 transport reports a small request written once it is in the
// connection's buffer, before the buffer is flushed, so a flush that then
// fails reads as a post that may have arrived and is waited on: the safe
// side, since a post that did arrive is never reported as not sent.
func TestTestPostWhoseFlushFailedIsWaitedOn(t *testing.T) {
	setUpTest(t)
	s := newSite(t, false, okSite)
	tr := siteTransport.(countingTransport).inner.(*http.Transport).Clone()
	addr := s.srv.Listener.Addr().String()
	tlsConfig := tr.TLSClientConfig.Clone()
	tr.DialTLSContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		raw, err := d.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		conn := tls.Client(raw, tlsConfig)
		if err := conn.HandshakeContext(ctx); err != nil {
			raw.Close()
			return nil, err
		}
		return failingWrites{conn}, nil
	}
	swap(t, &siteTransport, http.RoundTripper(tr))
	client := testClient(testForm(), testState("issued"), testState("expired"))

	out, err := runTest(t, client, "toto.com/contact")
	assertReported(t, err)
	assertOut(t, out, postingLine+"✗ the test post did not reach Kamakiri Forms (no answer: write refused)"+didNotReachTail)
}

// The trace counts a request as written only when Go reports it written with
// no error; a write that failed was not written.
func TestWrittenTraceIgnoresAFailedWrite(t *testing.T) {
	var written atomic.Bool
	trace := writtenTrace(&written)
	trace.WroteRequest(httptrace.WroteRequestInfo{Err: errors.New("broken pipe")})
	if written.Load() {
		t.Fatal("a write that failed counted as written")
	}
	trace.WroteRequest(httptrace.WroteRequestInfo{})
	if !written.Load() {
		t.Fatal("a write with no error did not count as written")
	}
}

// Whether a post that got no answer may have arrived is decided by whether
// its request was written, over HTTP/1.1 and HTTP/2 alike: a post reset after
// its body was read is waited on.
func TestTestWrittenPostWithNoAnswerIsWaitedOn(t *testing.T) {
	for _, http2 := range []bool{false, true} {
		t.Run(fmt.Sprintf("HTTP/2 %v", http2), func(t *testing.T) {
			setUpTest(t)
			s := newSite(t, http2, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "POST" {
					panic(http.ErrAbortHandler)
				}
			})
			client := testClient(testForm(), testState("issued"), testState("issued"), testState("stored"), mailedTo("info@toto.com"))

			out, err := runTest(t, client, "toto.com/contact")
			if err != nil {
				t.Fatalf("error = %v\nstdout:\n%s", err, out)
			}
			assertOut(t, out, postingLine+storedLine+successLine+mailedLines)
			wantProto := 1
			if http2 {
				wantProto = 2
			}
			if reqs := s.requests(); reqs[0].proto != wantProto || reqs[0].body == "" {
				t.Errorf("post went over HTTP/%d with body %q, want HTTP/%d with the body", reqs[0].proto, reqs[0].body, wantProto)
			}
		})
	}
}

// The success fetch: the page is fetched with no credential, the redirects
// followed one at a time while each stays on a host of the site over https,
// and anything but a 200 at the end is a warning that changes nothing.
func TestTestSuccessPageFetch(t *testing.T) {
	type answer struct {
		status   int
		location string
	}
	for _, tc := range []struct {
		name    string
		path    string
		answers map[string]answer
		line    string
		gets    []string
	}{
		{"200", "/thanks/", nil, "✓ success page answers 200: https://toto.com/thanks/", []string{"/thanks/"}},
		{"404", "/thanks/", map[string]answer{"/thanks/": {404, ""}},
			"! the success page https://toto.com/thanks/ answered 404. Check success= in your _forms.", []string{"/thanks/"}},
		{"a relative redirect", "/thanks", map[string]answer{"/thanks": {301, "/thanks/"}},
			"✓ success page answers 200: https://toto.com/thanks", []string{"/thanks", "/thanks/"}},
		{"a redirect to another host of the site", "/thanks/", map[string]answer{"/thanks/": {302, "https://WWW.Toto.com:443/merci/"}},
			"✓ success page answers 200: https://toto.com/thanks/", []string{"/thanks/", "/merci/"}},
		{"an off-site redirect", "/thanks/", map[string]answer{"/thanks/": {302, "https://elsewhere.example/thanks/"}},
			"! the success page https://toto.com/thanks/ answered 302. Check success= in your _forms.", []string{"/thanks/"}},
		{"a plain-HTTP redirect", "/thanks/", map[string]answer{"/thanks/": {301, "http://toto.com/thanks/"}},
			"! the success page https://toto.com/thanks/ answered 301. Check success= in your _forms.", []string{"/thanks/"}},
		{"a redirect to another port", "/thanks/", map[string]answer{"/thanks/": {307, "https://toto.com:8443/thanks/"}},
			"! the success page https://toto.com/thanks/ answered 307. Check success= in your _forms.", []string{"/thanks/"}},
		{"a redirect carrying user information", "/thanks/", map[string]answer{"/thanks/": {302, "https://user@toto.com/thanks/"}},
			"! the success page https://toto.com/thanks/ answered 302. Check success= in your _forms.", []string{"/thanks/"}},
		{"a redirect with no location", "/thanks/", map[string]answer{"/thanks/": {304, ""}},
			"! the success page https://toto.com/thanks/ answered 304. Check success= in your _forms.", []string{"/thanks/"}},
		{"a path the encoding escapes", "/merci/é\x1b?a b#top", nil,
			"✓ success page answers 200: https://toto.com/merci/%C3%A9%1B?a%20b#top", []string{"/merci/%C3%A9%1B?a%20b"}},
		{"a path that does not parse", "/a%zz", nil,
			`! the success page https://toto.com/a%zz could not be fetched: invalid URL escape "%zz"`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setUpTest(t)
			s := newSite(t, false, func(w http.ResponseWriter, r *http.Request) {
				if a, ok := tc.answers[r.RequestURI]; ok && r.Method == "GET" {
					if a.location != "" {
						w.Header().Set("Location", a.location)
					}
					w.WriteHeader(a.status)
				}
			})
			f := testForm()
			f.SuccessPath = ptr(tc.path)
			client := testClient(f, testState("stored"), mailedTo("info@toto.com"))

			out, err := runTest(t, client, "toto.com/contact")
			if err != nil {
				t.Fatalf("error = %v", err)
			}
			assertOut(t, out, postingLine+storedLine+tc.line+"\n"+mailedLines)
			var gets []string
			for _, r := range s.requests()[1:] {
				gets = append(gets, r.uri)
				if host := strings.TrimSuffix(strings.ToLower(r.host), ":443"); host != "toto.com" && host != "www.toto.com" {
					t.Errorf("fetch went to host %q", r.host)
				}
			}
			if !slices.Equal(gets, tc.gets) {
				t.Errorf("fetched %q, want %q", gets, tc.gets)
			}
		})
	}
}

// At most 10 redirects are followed; the eleventh ends the fetch.
func TestTestSuccessPageStopsAtTheEleventhRedirect(t *testing.T) {
	setUpTest(t)
	s := newSite(t, false, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			var n int
			fmt.Sscanf(r.RequestURI, "/r/%d", &n)
			http.Redirect(w, r, fmt.Sprintf("/r/%d", n+1), http.StatusFound)
		}
	})
	f := testForm()
	f.SuccessPath = ptr("/r/0")
	client := testClient(f, testState("stored"), mailedTo("info@toto.com"))

	out, err := runTest(t, client, "toto.com/contact")
	if err != nil {
		t.Fatalf("error = %v", err)
	}
	assertOut(t, out, postingLine+storedLine+
		"! the success page https://toto.com/r/0 answered 302. Check success= in your _forms.\n"+mailedLines)
	if gets := len(s.requests()) - 1; gets != 11 {
		t.Errorf("fetched %d times, want the first request and 10 redirects followed", gets)
	}
}

// A fetch that gets no answer warns with the reason, and one deadline covers
// the whole fetch.
func TestTestSuccessPageThatGetsNoAnswer(t *testing.T) {
	setUpTest(t)
	swap(t, &requestDeadline, 300*time.Millisecond)
	newSite(t, false, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			holdUntilCancelled(r)
		}
	})
	client := testClient(testForm(), testState("stored"), mailedTo("info@toto.com"))

	out, err := runTest(t, client, "toto.com/contact")
	if err != nil {
		t.Fatalf("error = %v", err)
	}
	assertOut(t, out, postingLine+storedLine+
		"! the success page https://toto.com/thanks/ could not be fetched: context deadline exceeded\n"+mailedLines)
}

// One deadline covers the whole fetch: two on-site redirects that each take
// part of it and a third hop that hangs end on the shortened deadline, with
// the line for the last status the fetch got. A deadline per hop would let the
// fetch run longer.
func TestTestSuccessPageDeadlineCoversTheRedirects(t *testing.T) {
	setUpTest(t)
	swap(t, &requestDeadline, 300*time.Millisecond)
	s := newSite(t, false, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method != "GET":
			return
		case r.RequestURI == "/thanks/":
			time.Sleep(200 * time.Millisecond)
			http.Redirect(w, r, "/merci/", http.StatusFound)
		case r.RequestURI == "/merci/":
			time.Sleep(200 * time.Millisecond)
			http.Redirect(w, r, "/danke/", http.StatusFound)
		default:
			holdUntilCancelled(r)
		}
	})
	client := testClient(testForm(), testState("stored"), mailedTo("info@toto.com"))

	out, err := runTest(t, client, "toto.com/contact")
	if err != nil {
		t.Fatalf("error = %v", err)
	}
	assertOut(t, out, postingLine+storedLine+
		"! the success page https://toto.com/thanks/ answered 302. Check success= in your _forms.\n"+mailedLines)
	for _, req := range s.requests() {
		if req.uri == "/danke/" {
			t.Errorf("the third hop was requested after the deadline would have ended the second")
		}
	}
}

// The first request of the fetch goes to the host of the post and nowhere
// else, whatever the success path holds; a path that would move it prints the
// could-not-be-fetched line and sends nothing.
func TestTestSuccessPageOffHost(t *testing.T) {
	for _, tc := range []struct {
		name, path, shown string
	}{
		{"user information", "@evil.example/x", "https://toto.com@evil.example/x"},
		{"user information on the same host", "x@toto.com/y", "https://toto.comx@toto.com/y"},
		{"a longer host", ".evil.example/x", "https://toto.com.evil.example/x"},
		{"another port", ":8443/x", "https://toto.com:8443/x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setUpTest(t)
			s := newSite(t, false, okSite)
			f := testForm()
			f.SuccessPath = ptr(tc.path)
			client := testClient(f, testState("stored"), mailedTo("info@toto.com"))

			out, err := runTest(t, client, "toto.com/contact")
			if err != nil {
				t.Fatalf("error = %v", err)
			}
			assertOut(t, out, postingLine+storedLine+
				"! the success page "+tc.shown+" could not be fetched: the success path does not name a page on this host\n"+mailedLines)
			if reqs := s.requests(); len(reqs) != 1 || reqs[0].method != "POST" {
				t.Errorf("requests = %+v, want only the post", reqs)
			}
		})
	}
}

func ptrTo(s string) *string { return &s }

// Each frame of the mail wait, off a terminal: each token line carries the
// frame of the read before it.
func TestTestMailWaitFramesWithoutATerminal(t *testing.T) {
	setUpTest(t)
	minuteClock(t)
	newSite(t, false, okSite)
	recovered := testForm()
	client := testClient(testForm(),
		testState("stored"),
		waiting(),
		storedIn("retrying", nil, nil),
		storedIn("waiting", ptrTo("deploy_notice"), nil),
		storedIn("held", nil, nil),
		storedIn("pondering", nil, nil),
		storedIn("waiting", ptrTo("destination"), nil),
		storedIn("waiting", ptrTo("something_new"), nil),
		testState("issued"),
		mailedTo("info@toto.com"))
	client.formReads = []fakeFormRead{{form: &recovered}}

	out, err := runTest(t, client, "toto.com/contact")
	if err != nil {
		t.Fatalf("error = %v", err)
	}
	assertOut(t, out, postingLine+storedLine+successLine+
		handingFrame+" (1m)\n"+
		retryingFrame+" (2m)\n"+
		noticeFrame+" (3m)\n"+
		handingFrame+" (4m)\n"+
		handingFrame+" (5m)\n"+
		handingFrame+" (6m)\n"+
		handingFrame+" (7m)\n"+
		handingFrame+" (8m)\n"+
		mailedLines)
}

// On a terminal the row is rewritten in place with the frame of each read,
// and taken off screen before the last lines.
func TestTestMailWaitFramesOnATerminal(t *testing.T) {
	setUpTest(t)
	minuteClock(t)
	swap(t, &isTerminal, func(io.Writer) bool { return true })
	newSite(t, false, okSite)
	client := testClient(testForm(),
		testState("stored"),
		waiting(),
		storedIn("retrying", nil, nil),
		storedIn("waiting", ptrTo("deploy_notice"), nil),
		mailedTo("info@toto.com"))

	out, err := runTest(t, client, "toto.com/contact")
	if err != nil {
		t.Fatalf("error = %v", err)
	}
	row := func(s string) string { return "\r\033[K" + s }
	assertOut(t, out, postingLine+storedLine+successLine+
		row(handingFrame+" (1m)")+
		row(retryingFrame+" (2m)")+
		row(noticeFrame+" (3m)")+
		row("")+
		mailedLines)
}

// The wait for arrival shows its own frame.
func TestTestArrivalWaitFrame(t *testing.T) {
	setUpTest(t)
	minuteClock(t)
	newSite(t, false, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			w.WriteHeader(http.StatusGatewayTimeout)
		}
	})
	client := testClient(testForm(), testState("issued"), testState("issued"), testState("stored"), mailedTo("info@toto.com"))

	out, err := runTest(t, client, "toto.com/contact")
	if err != nil {
		t.Fatalf("error = %v", err)
	}
	assertOut(t, out, postingLine+arrivalFrame+" (1m)\n"+arrivalFrame+" (2m)\n"+storedLine+successLine+mailedLines)
}

// On a terminal the wait for arrival rewrites its row in place and takes it
// off screen before the next line.
func TestTestArrivalWaitFrameOnATerminal(t *testing.T) {
	setUpTest(t)
	minuteClock(t)
	swap(t, &isTerminal, func(io.Writer) bool { return true })
	newSite(t, false, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			w.WriteHeader(http.StatusGatewayTimeout)
		}
	})
	client := testClient(testForm(), testState("issued"), testState("issued"), testState("stored"), mailedTo("info@toto.com"))

	out, err := runTest(t, client, "toto.com/contact")
	if err != nil {
		t.Fatalf("error = %v", err)
	}
	row := func(s string) string { return "\r\033[K" + s }
	assertOut(t, out, postingLine+row(arrivalFrame+" (1m)")+row(arrivalFrame+" (2m)")+row("")+storedLine+successLine+mailedLines)
}

// The deadline of the post and of the success fetch is 30 seconds.
func TestTestRequestDeadlineDefault(t *testing.T) {
	if requestDeadline != 30*time.Second {
		t.Errorf("requestDeadline = %v, want 30s", requestDeadline)
	}
}

// Each frame and its token fit one terminal row in both languages, since the
// row is rewritten from column zero.
func TestTestFramesFitOneRow(t *testing.T) {
	for _, lang := range []string{"en", "ja"} {
		useLanguage(t, lang)
		token := i18n.Tf("syncwait.tick_suffix", streamui.HumanizeElapsed(99*time.Hour+59*time.Minute))
		for _, key := range []string{"forms.test_frame_handing", "forms.test_frame_retrying", "forms.test_frame_deploy_notice", "forms.test_frame_arrival"} {
			if w := i18n.Width(i18n.T(key) + token); w > 80 {
				t.Errorf("%s %s with its token is %d columns, want at most 80", lang, key, w)
			}
		}
	}
}

// Each end of the mail wait.
func TestTestMailWaitEnds(t *testing.T) {
	destination := ptrTo("destination")
	withTo := func(to api.FormTo, state string) *api.Form {
		f := testForm()
		f.To, f.State = to, state
		return &f
	}
	named := func(state string) api.FormTo { return api.FormTo{Address: "info@toto.com", State: state} }
	login := api.FormTo{LoginAddress: true, State: "login_address"}
	bouncingLogin := api.FormTo{LoginAddress: true, State: "bouncing"}
	gone := fakeTestRead{test: &api.FormTest{ID: testID, State: "stored"}}

	for _, tc := range []struct {
		name      string
		form      func(api.Form) api.Form
		reads     []fakeTestRead
		formReads []fakeFormRead
		want      string
		ok        bool
	}{
		{name: "failed", reads: []fakeTestRead{storedIn("failed", nil, nil)},
			want: "✗ sending the test mail kept failing for 24 hours, so it was not sent. Run the test again later; if it fails the same way, please contact us.\n"},
		{name: "the destination waiting", reads: []fakeTestRead{storedIn("waiting", destination, nil)},
			formReads: []fakeFormRead{{form: withTo(named("waiting"), "waiting")}},
			want:      "✗ info@toto.com has not confirmed yet; posts are stored, and mailed once it does. Run `kamakiri email register info@toto.com` to follow it, with --resend if its link was lost.\n"},
		{name: "the destination declined", reads: []fakeTestRead{storedIn("waiting", destination, nil)},
			formReads: []fakeFormRead{{form: withTo(named("declined"), "declined")}},
			want:      "✗ info@toto.com declined, so posts are stored but not mailed. Name another address in to= and deploy.\n"},
		{name: "the destination bouncing", reads: []fakeTestRead{storedIn("waiting", destination, nil)},
			formReads: []fakeFormRead{{form: withTo(named("bouncing"), "bouncing")}},
			want:      "✗ Mail to info@toto.com bounced, so posts are stored but not mailed. Run `kamakiri email register info@toto.com --resend` to send a new confirmation link, or name another address in to= and deploy.\n"},
		{name: "the destination of a form no longer declared declined", reads: []fakeTestRead{storedIn("waiting", destination, nil)},
			formReads: []fakeFormRead{{form: withTo(named("declined"), "not_declared")}},
			want:      "✗ info@toto.com declined, so posts are stored but not mailed. Name another address in to= and deploy.\n"},
		{name: "the login address bouncing", reads: []fakeTestRead{storedIn("waiting", destination, nil)},
			formReads: []fakeFormRead{{form: withTo(bouncingLogin, "bouncing")}},
			want:      "✗ Form mail to your login address bounced, so posts are stored but not mailed. It clears the next time you log in with `kamakiri login`.\n"},
		{name: "the login address bouncing, on a form no longer declared", reads: []fakeTestRead{storedIn("waiting", destination, nil)},
			formReads: []fakeFormRead{{form: withTo(bouncingLogin, "not_declared")}},
			want:      "✗ Form mail to your login address bounced, so posts are stored but not mailed. It clears the next time you log in with `kamakiri login`.\n"},
		{name: "a destination changed by a deploy to the login address keeps waiting", reads: []fakeTestRead{storedIn("waiting", destination, nil), mailedTo("info@toto.com")},
			formReads: []fakeFormRead{{form: withTo(login, "ready")}},
			want:      mailedLines, ok: true},
		{name: "a destination changed by a deploy to one not yet confirmed", reads: []fakeTestRead{storedIn("waiting", destination, nil)},
			formReads: []fakeFormRead{{form: withTo(api.FormTo{Address: "new@toto.com", State: "waiting"}, "waiting")}},
			want:      "✗ new@toto.com has not confirmed yet; posts are stored, and mailed once it does. Run `kamakiri email register new@toto.com` to follow it, with --resend if its link was lost.\n"},
		{name: "the destination recovers", reads: []fakeTestRead{storedIn("waiting", destination, nil), storedIn("waiting", destination, nil), mailedTo("info@toto.com")},
			formReads: []fakeFormRead{{form: withTo(named("confirmed"), "ready")}, {form: withTo(named("confirmed"), "not_declared")}},
			want:      mailedLines, ok: true},
		{name: "mailed to the login address", reads: []fakeTestRead{storedIn("mailed", nil, &api.MailedTo{LoginAddress: true})},
			want: "✓ mail sent to your login address\n" +
				"Look for \"[toto.com/contact] Test submission from toto.com / toto.com からのテスト送信\" in your login address's inbox, in spam too.\n",
			ok: true},
		{name: "mailed to another address than the form named", reads: []fakeTestRead{mailedTo("new@toto.com")},
			want: "✓ mail sent to new@toto.com\n" +
				"Look for \"[toto.com/contact] Test submission from toto.com / toto.com からのテスト送信\" at new@toto.com, in spam too.\n",
			ok: true},
		{name: "mailed with no record of where", reads: []fakeTestRead{storedIn("mailed", nil, nil)}, want: mailedLines, ok: true},
		{name: "mailed to neither the login address nor an address", reads: []fakeTestRead{storedIn("mailed", nil, &api.MailedTo{})},
			want: mailedLines, ok: true},
		{name: "mailed to an empty address", reads: []fakeTestRead{storedIn("mailed", nil, &api.MailedTo{Address: ptrTo("")})},
			want: mailedLines, ok: true},
		{name: "a destination with no address keeps waiting", reads: []fakeTestRead{storedIn("waiting", destination, nil), mailedTo("info@toto.com")},
			formReads: []fakeFormRead{{form: withTo(api.FormTo{State: "waiting"}, "waiting")}},
			want:      mailedLines, ok: true},
		{name: "mailed with no record of where, to the login address",
			form: func(f api.Form) api.Form {
				f.To = login
				return f
			},
			reads: []fakeTestRead{storedIn("mailed", nil, nil)},
			want: "✓ mail sent to your login address\n" +
				"Look for \"[toto.com/contact] Test submission from toto.com / toto.com からのテスト送信\" in your login address's inbox, in spam too.\n",
			ok: true},
		{name: "the form gone on a read of the test", reads: []fakeTestRead{waiting(), readFails(formNotFound())}, want: tornDownLine},
		{name: "the form gone on a read of the form", reads: []fakeTestRead{storedIn("waiting", destination, nil)},
			formReads: []fakeFormRead{{err: formNotFound()}}, want: tornDownLine},
		{name: "the submission gone", reads: []fakeTestRead{waiting(), gone}, want: tornDownLine},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setUpTest(t)
			newSite(t, false, okSite)
			f := testForm()
			f.SuccessPath = nil
			if tc.form != nil {
				f = tc.form(f)
			}
			client := testClient(f, append([]fakeTestRead{testState("stored")}, tc.reads...)...)
			client.formReads = tc.formReads

			out, err := runTest(t, client, "toto.com/contact")
			if tc.ok {
				if err != nil {
					t.Fatalf("error = %v", err)
				}
			} else {
				assertReported(t, err)
			}
			assertOut(t, out, postingLine+storedLine+tc.want)
		})
	}
}

// The torn-down line is reached from the first read of the test too, before
// anything is known to be stored, and names the form under the display rule.
func TestTestTornDownLineEscapesTheLabel(t *testing.T) {
	setUpTest(t)
	newSite(t, false, okSite)
	f := testForm()
	f.Label = "toto.com/contact\x1b[2J"
	client := testClient(f, readFails(formNotFound()))

	out, err := runTest(t, client, "toto.com/contact")
	assertReported(t, err)
	assertOut(t, out, postingLine+`✗ toto.com/contact\x1B[2J no longer exists; its site was torn down.`+"\n")
}

// Six failed reads in a row end each wait with the last error, held to the
// display rule and returned for stderr.
func TestTestSixFailedReadsEndTheWait(t *testing.T) {
	failing := func(n int) []fakeTestRead {
		reads := make([]fakeTestRead, n)
		for i := range reads {
			reads[i] = readFails(fmt.Errorf("read %d failed \x1b[31m", i+1))
		}
		return reads
	}
	for _, tc := range []struct {
		name   string
		status int
		before []fakeTestRead
		want   string
	}{
		{"the read of an answered post", 200, nil, postingLine},
		{"the wait for arrival", 504, []fakeTestRead{testState("issued")}, postingLine},
		{"the mail wait", 200, []fakeTestRead{testState("stored"), waiting()}, postingLine + storedLine},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setUpTest(t)
			newSite(t, false, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(tc.status) })
			f := testForm()
			f.SuccessPath = nil
			client := testClient(f, append(tc.before, failing(6)...)...)

			out, err := runTest(t, client, "toto.com/contact")
			if err == nil || err.Error() != `read 6 failed \x1B[31m` || errors.Is(err, ErrReported) {
				t.Errorf("error = %v, want the sixth failure escaped, not marked as reported", err)
			}
			assertOut(t, out, tc.want)
		})
	}

	t.Run("five failures are absorbed", func(t *testing.T) {
		setUpTest(t)
		newSite(t, false, okSite)
		f := testForm()
		f.SuccessPath = nil
		client := testClient(f, append(append(failing(5), testState("stored")), mailedTo("info@toto.com"))...)
		out, err := runTest(t, client, "toto.com/contact")
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		assertOut(t, out, postingLine+storedLine+mailedLines)
	})
}

// A version refusal on any read ends the command with it, bare.
func TestTestVersionRefusalOnARead(t *testing.T) {
	setUpTest(t)
	newSite(t, false, okSite)
	client := testClient(testForm(), testState("stored"), readFails(api.ErrUpgradeRequired))
	out, err := runTest(t, client, "toto.com/contact")
	if err != api.ErrUpgradeRequired {
		t.Errorf("error = %v, want api.ErrUpgradeRequired bare", err)
	}
	assertOut(t, out, postingLine+storedLine+successLine)
}

// Ctrl-C at each point: the stop line for a test not yet known to be stored
// before the outcome is read, the stored one after, and 130 either way.
func TestTestCtrlC(t *testing.T) {
	interruptOnRead := func(env *testEnv, client *fakeClient, at int) {
		client.onTestRead = func(n int) {
			if n == at {
				env.interrupt()
				env.hold()
			}
		}
	}
	for _, tc := range []struct {
		name  string
		setUp func(t *testing.T, env *testEnv, client *fakeClient)
		want  string
	}{
		{"during the post", func(t *testing.T, env *testEnv, client *fakeClient) {
			swap(t, &requestDeadline, 30*time.Second)
			newSite(t, false, func(w http.ResponseWriter, r *http.Request) {
				env.interrupt()
				holdUntilCancelled(r)
			})
		}, postingLine + stoppedEarly},
		{"during the read of an answered post", func(t *testing.T, env *testEnv, client *fakeClient) {
			newSite(t, false, okSite)
			interruptOnRead(env, client, 1)
		}, postingLine + stoppedEarly},
		{"during the wait for arrival", func(t *testing.T, env *testEnv, client *fakeClient) {
			newSite(t, false, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(504) })
			client.testReads = []fakeTestRead{testState("issued"), testState("issued")}
			interruptOnRead(env, client, 2)
		}, postingLine + stoppedEarly},
		{"during the success fetch", func(t *testing.T, env *testEnv, client *fakeClient) {
			swap(t, &requestDeadline, 30*time.Second)
			newSite(t, false, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" {
					env.interrupt()
					holdUntilCancelled(r)
				}
			})
		}, postingLine + storedLine + stoppedStored},
		{"during the mail wait", func(t *testing.T, env *testEnv, client *fakeClient) {
			newSite(t, false, okSite)
			interruptOnRead(env, client, 3)
		}, postingLine + storedLine + successLine + stoppedStored},
		{"during the mail wait's read of the form", func(t *testing.T, env *testEnv, client *fakeClient) {
			newSite(t, false, okSite)
			client.testReads = []fakeTestRead{testState("stored"), storedIn("waiting", ptrTo("destination"), nil)}
			f := testForm()
			client.formReads = []fakeFormRead{{form: &f}}
			client.onFormRead = func(int) {
				env.interrupt()
				env.hold()
			}
		}, postingLine + storedLine + successLine + stoppedStored},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := setUpTest(t)
			client := testClient(testForm(), testState("stored"), waiting(), waiting(), mailedTo("info@toto.com"))
			tc.setUp(t, env, client)

			begun := time.Now()
			out, err := runTest(t, client, "toto.com/contact")
			if !errors.Is(err, syncwait.ErrInterrupted) {
				t.Errorf("error = %v, want syncwait.ErrInterrupted", err)
			}
			assertOut(t, out, tc.want)
			// A request whose context did not derive from the signal context
			// would run to its own deadline, 30 seconds where one was set.
			if took := time.Since(begun); took > 2*time.Second {
				t.Errorf("the interrupt took %v to end the command, want under 2s", took)
			}
		})
	}
}

// The comparator that sorts the refused rows holds for counts at the limits
// of an int, where a difference overflows whichever way round the two rows
// are compared.
func TestShowRefusedRowsSortAtTheIntLimits(t *testing.T) {
	f := showForm()
	f.Refused.ByReason = map[string]int{"malformed": -2, "foreign_origin": math.MaxInt}
	want := "Refused posts, last 14 days:\n" +
		fmt.Sprintf("  foreign origin  %d\n", math.MaxInt) +
		"  malformed       -2\n"
	if got := showTail(t, f); !strings.HasSuffix(got, want) {
		t.Errorf("refused rows:\n%s\nwant to end with:\n%s", got, want)
	}
}

// In Japanese the lines keep their shape, and the subject, which is the
// mail's own, stays as the mail writes it.
func TestTestHappyPathInJapanese(t *testing.T) {
	setUpTest(t)
	useLanguage(t, "ja")
	newSite(t, false, okSite)
	client := testClient(testForm(), testState("stored"), mailedTo("info@toto.com"))

	out, err := runTest(t, client, "toto.com/contact")
	if err != nil {
		t.Fatalf("error = %v", err)
	}
	assertOut(t, out, "https://toto.com/_kamakiri/forms/contact にテスト送信をしています\n"+
		"✓ テスト送信を保存しました\n"+
		"✓ 送信後のページが200を返しました: https://toto.com/thanks/\n"+
		"✓ info@toto.com 宛てにメールを送信しました\n"+
		"info@toto.com で「[toto.com/contact] Test submission from toto.com / toto.com からのテスト送信」を探してください。迷惑メールフォルダも確認してください。\n")
}

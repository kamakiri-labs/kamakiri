package forms

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/kamakiri-labs/kamakiri/internal/api"
	"github.com/kamakiri-labs/kamakiri/internal/core"
	"github.com/kamakiri-labs/kamakiri/internal/i18n"
)

// testLang is the catalog every test here renders against. A test that switches
// away restores this rather than a literal of its own.
const testLang = "en"

// The catalog is pinned so the assertions below hold whatever locale the suite
// runs under. Load rather than Setup: nothing here reports which language is in
// force, only renders in it. None of the tests is parallel, since the catalog
// is an unsynchronized map.
//
// KAMAKIRI_API_KEY is cleared because it outranks the credentials file: on a
// machine that exports it, a test stating there is no credential would find
// one. There is no *testing.T here, hence os.Unsetenv rather than t.Setenv.
func TestMain(m *testing.M) {
	i18n.Load(testLang)
	os.Unsetenv(core.EnvAPIKey)
	os.Exit(m.Run())
}

// fakeClient answers the forms calls from fixed values and records each call,
// so a test can hold both what was printed and what was sent. Listings are
// keyed by the site argument, forms by ID, and submission pages are handed out
// in order, one per call.
type fakeClient struct {
	lists   map[string]*api.FormList
	listErr error
	// listErrs, when it holds the site argument, answers that listing with
	// its error, ahead of listErr.
	listErrs map[string]error
	forms    map[string]*api.Form
	getErr   error
	pages    []fakePage

	// started and startErr answer StartFormTest. testReads answer
	// GetFormTest and formReads, when set, GetForm, one per call in order,
	// the last repeating. onTestRead and onFormRead, when set, run with the
	// 1-based call number before the answer is given.
	started    *api.StartedFormTest
	startErr   error
	testReads  []fakeTestRead
	formReads  []fakeFormRead
	onTestRead func(n int)
	onFormRead func(n int)

	// mu guards calls and the read counters: a read that a Ctrl-C abandoned
	// keeps running after the command has returned.
	mu        sync.Mutex
	calls     []string
	testCalls int
	formCalls int
}

type fakeTestRead struct {
	test *api.FormTest
	err  error
}

type fakeFormRead struct {
	form *api.Form
	err  error
}

func (f *fakeClient) record(call string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
}

func (f *fakeClient) recorded() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *fakeClient) StartFormTest(id string) (*api.StartedFormTest, error) {
	f.record("StartFormTest " + id)
	if f.startErr != nil {
		return nil, f.startErr
	}
	return f.started, nil
}

func (f *fakeClient) GetFormTest(id, testID string) (*api.FormTest, error) {
	f.record("GetFormTest " + id + " " + testID)
	f.mu.Lock()
	f.testCalls++
	n := f.testCalls
	hook := f.onTestRead
	f.mu.Unlock()
	if hook != nil {
		hook(n)
	}
	if len(f.testReads) == 0 {
		return nil, errors.New("no test read scripted")
	}
	read := f.testReads[min(n, len(f.testReads))-1]
	return read.test, read.err
}

type fakePage struct {
	page *api.SubmissionPage
	err  error
}

func (f *fakeClient) ListForms(site string) (*api.FormList, error) {
	f.record(fmt.Sprintf("ListForms %q", site))
	if err, ok := f.listErrs[site]; ok {
		return nil, err
	}
	if f.listErr != nil {
		return nil, f.listErr
	}
	if list, ok := f.lists[site]; ok {
		return list, nil
	}
	return &api.FormList{}, nil
}

func (f *fakeClient) GetForm(id string) (*api.Form, error) {
	f.record("GetForm " + id)
	if len(f.formReads) > 0 {
		f.mu.Lock()
		f.formCalls++
		n := f.formCalls
		hook := f.onFormRead
		f.mu.Unlock()
		if hook != nil {
			hook(n)
		}
		read := f.formReads[min(n, len(f.formReads))-1]
		return read.form, read.err
	}
	if f.getErr != nil {
		return nil, f.getErr
	}
	if form, ok := f.forms[id]; ok {
		return form, nil
	}
	return nil, formNotFound()
}

func (f *fakeClient) ListSubmissions(id, before string, limit int, honeypot bool) (*api.SubmissionPage, error) {
	f.record(fmt.Sprintf("ListSubmissions %s %q %d %v", id, before, limit, honeypot))
	if len(f.pages) == 0 {
		return &api.SubmissionPage{}, nil
	}
	next := f.pages[0]
	f.pages = f.pages[1:]
	return next.page, next.err
}

func assertCalls(t *testing.T, f *fakeClient, want ...string) {
	t.Helper()
	if calls := f.recorded(); !slices.Equal(calls, want) {
		t.Errorf("calls = %q, want %q", calls, want)
	}
}

func loggedIn(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := core.SaveCredentials("kk_live_test", "test@example.com"); err != nil {
		t.Fatal(err)
	}
}

func useLanguage(t *testing.T, lang string) {
	t.Helper()
	i18n.Load(lang)
	t.Cleanup(func() { i18n.Load(testLang) })
}

func formNotFound() error {
	return &api.ErrorResponse{Code: "form_not_found", Message: "Form not found."}
}

func deployKeyRefused() error {
	return &api.ErrorResponse{
		Code:    "deploy_key_refused",
		Message: "This is a deploy key.",
		Key:     &api.KeyInfo{ID: "c3e94b70-1a2d-4e5f-b6c7-8d9e0f1a2b3c", Name: "github-ci"},
		Sites:   []api.LabeledSite{{ID: "site-a", Label: "toto.com"}},
	}
}

const deployKeyLine = `this is a deploy key ("github-ci"): it can deploy to toto.com and nothing else. Use a login key for this command`

func ptr(s string) *string { return &s }

// form builds a form with every field the commands read, ready, declared and
// holding nothing, for a test to change what it is about.
func form(id, site, name string) api.Form {
	label := site + "/" + name
	return api.Form{
		ID:       id,
		Name:     name,
		Label:    label,
		Site:     api.LabeledSite{ID: "site-" + site, Label: site},
		Path:     "/_kamakiri/forms/" + name,
		Declared: true,
		State:    "ready",
		To:       api.FormTo{LoginAddress: true, State: "login_address"},
		Hosts:    []string{site},
		Refused:  api.FormRefused{ByReason: map[string]int{}},
	}
}

func mailing(f api.Form, address, state string) api.Form {
	f.To = api.FormTo{Address: address, State: state}
	return f
}

// contractForms are the four forms the listing tests render, in the server's
// order.
func contractForms() []api.Form {
	signup := form("f_2Rt6yU8iOp", "blog.example.jp", "signup")

	contact := mailing(form("f_7Hq2xK9pLm", "toto.com", "contact"), "info@toto.com", "waiting")
	contact.State = "waiting"
	contact.Stored.Total = 3

	newsletter := form("f_3Wd8nB5kQs", "toto.com", "newsletter")
	newsletter.Stored.Total = 12

	old := mailing(form("f_9Pm4wQ2zRt", "toto.com", "old-contact"), "info@toto.com", "confirmed")
	old.Declared, old.State, old.Hosts = false, "not_declared", []string{}
	old.Stored.Total = 2

	return []api.Form{signup, contact, newsletter, old}
}

func TestListRendersTheContractTableByteForByte(t *testing.T) {
	loggedIn(t)
	client := &fakeClient{lists: map[string]*api.FormList{"": {Forms: contractForms()}}}

	var out bytes.Buffer
	if err := List(client, "", &out); err != nil {
		t.Fatalf("List() error = %v", err)
	}

	want := "" +
		"FORM                    ID            TO             STATE                     STORED\n" +
		"blog.example.jp/signup  f_2Rt6yU8iOp  login address  ready                     0\n" +
		"toto.com/contact        f_7Hq2xK9pLm  info@toto.com  waiting for confirmation  3\n" +
		"toto.com/newsletter     f_3Wd8nB5kQs  login address  ready                     12\n" +
		"toto.com/old-contact    f_9Pm4wQ2zRt  info@toto.com  not declared              2\n"
	if got := out.String(); got != want {
		t.Errorf("List() printed:\n%s\nwant:\n%s", got, want)
	}
	assertCalls(t, client, `ListForms ""`)
}

// columnStarts is the terminal column each cell of a table line starts at,
// found by the two-space gaps the table puts between its cells.
func columnStarts(line string) []int {
	starts := []int{0}
	for i := 0; i+2 < len(line); i++ {
		if line[i] == ' ' && line[i+1] == ' ' && line[i+2] != ' ' {
			starts = append(starts, i18n.Width(line[:i+2]))
		}
	}
	return starts
}

// The same listing in Japanese: one line per row, the header's cells and every
// row's starting in the same terminal columns, and each state's Japanese word.
func TestListInJapaneseKeepsItsColumnsAligned(t *testing.T) {
	loggedIn(t)
	useLanguage(t, "ja")
	client := &fakeClient{lists: map[string]*api.FormList{"": {Forms: contractForms()}}}

	var out bytes.Buffer
	if err := List(client, "", &out); err != nil {
		t.Fatalf("List() error = %v", err)
	}

	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != 5 {
		t.Fatalf("List() printed %d lines, want 5:\n%s", len(lines), out.String())
	}
	header := columnStarts(lines[0])
	if len(header) != 5 {
		t.Fatalf("header %q has %d cells, want 5", lines[0], len(header))
	}
	for _, line := range lines[1:] {
		if got := columnStarts(line); !slices.Equal(got, header) {
			t.Errorf("row %q starts its cells at %v, want %v", line, got, header)
		}
	}
	for i, word := range []string{"受信・送信可", "確認待ち", "受信・送信可", "宣言なし"} {
		if !strings.Contains(lines[i+1], "  "+word+"  ") {
			t.Errorf("row %q does not show the state %q", lines[i+1], word)
		}
	}
	if !strings.Contains(lines[1], "  ログインアドレス  ") {
		t.Errorf("row %q does not name the login address", lines[1])
	}
	if cells := strings.Fields(lines[0]); !slices.Equal(cells, []string{"フォーム", "フォームID", "送信先", "状態", "保存数"}) {
		t.Errorf("header cells = %q", cells)
	}
}

func TestListWithNothingToList(t *testing.T) {
	loggedIn(t)

	t.Run("the account", func(t *testing.T) {
		client := &fakeClient{}
		var out bytes.Buffer
		if err := List(client, "", &out); err != nil {
			t.Fatalf("List() error = %v", err)
		}
		if got, want := out.String(), "No forms yet. A site gets forms from a _forms file at the root of its deploy.\n"; got != want {
			t.Errorf("List() printed %q, want %q", got, want)
		}
	})

	t.Run("one site, named by the answer", func(t *testing.T) {
		client := &fakeClient{lists: map[string]*api.FormList{"toto": {Site: &api.LabeledSite{ID: "site-a", Label: "toto.com"}}}}
		var out bytes.Buffer
		if err := List(client, " Toto. ", &out); err != nil {
			t.Fatalf("List() error = %v", err)
		}
		if got, want := out.String(), "toto.com has no forms. A site gets forms from a _forms file at the root of its deploy.\n"; got != want {
			t.Errorf("List() printed %q, want %q", got, want)
		}
		assertCalls(t, client, `ListForms "toto"`)
	})

	t.Run("one site the answer does not label", func(t *testing.T) {
		client := &fakeClient{}
		var out bytes.Buffer
		if err := List(client, "Toto.com", &out); err != nil {
			t.Fatalf("List() error = %v", err)
		}
		if got, want := out.String(), "toto.com has no forms. A site gets forms from a _forms file at the root of its deploy.\n"; got != want {
			t.Errorf("List() printed %q, want %q", got, want)
		}
	})
}

// The site is trimmed, lower-cased and stripped of trailing dots before it is
// sent, and the listing shows only what the answer holds, in its order.
func TestListForASiteSendsItNormalised(t *testing.T) {
	loggedIn(t)
	contact := contractForms()[1]
	client := &fakeClient{lists: map[string]*api.FormList{"toto.com": {Forms: []api.Form{contact}, Site: &contact.Site}}}

	var out bytes.Buffer
	if err := List(client, "  ToTo.COM.. ", &out); err != nil {
		t.Fatalf("List() error = %v", err)
	}
	want := "" +
		"FORM              ID            TO             STATE                     STORED\n" +
		"toto.com/contact  f_7Hq2xK9pLm  info@toto.com  waiting for confirmation  3\n"
	if got := out.String(); got != want {
		t.Errorf("List() printed:\n%s\nwant:\n%s", got, want)
	}
	assertCalls(t, client, `ListForms "toto.com"`)
}

func TestNormalizeSite(t *testing.T) {
	for in, want := range map[string]string{
		"toto.com":        "toto.com",
		" \tToTo.Com..\n": "toto.com",
		"TOTO":            "toto",
		"...":             "",
		"  ":              "",
		"Ａ.com":           "ａ.com",
		"T\xffO.":         "t\xffo",
	} {
		if got := NormalizeSite(in); got != want {
			t.Errorf("NormalizeSite(%q) = %q, want %q", in, got, want)
		}
	}
}

// Each way a site can match nothing gets the one line, echoing the site as the
// server normalised it, or as this side did when the server did not say.
func TestListSiteRefusals(t *testing.T) {
	loggedIn(t)
	long := strings.Repeat("a", 250) + ".com"

	for _, tc := range []struct {
		name  string
		site  string
		err   error
		want  string
		calls []string
	}{
		{
			name:  "the server's reference",
			site:  "Toto",
			err:   &api.ErrorResponse{Code: "site_not_found", Message: "No site.", Reference: "toto.kamakiri-pages.jp"},
			want:  "no site of this account matches toto.kamakiri-pages.jp. Name a site by its subdomain, one of its domains, or its site ID",
			calls: []string{`ListForms "toto"`},
		},
		{
			name:  "no reference in the answer",
			site:  "Toto",
			err:   &api.ErrorResponse{Code: "site_not_found", Message: "No site."},
			want:  "no site of this account matches toto.kamakiri-pages.jp. Name a site by its subdomain, one of its domains, or its site ID",
			calls: []string{`ListForms "toto"`},
		},
		{
			name:  "a reference to escape",
			site:  "evil.com",
			err:   &api.ErrorResponse{Code: "site_not_found", Message: "No site.", Reference: "evil\x1b[31m.com"},
			want:  `no site of this account matches evil\x1B[31m.com. Name a site by its subdomain, one of its domains, or its site ID`,
			calls: []string{`ListForms "evil.com"`},
		},
		{
			name:  "a site the server cannot take",
			site:  "toto.com",
			err:   &api.ErrorResponse{Code: "invalid_request", Message: "site must be a site reference."},
			want:  "no site of this account matches toto.com. Name a site by its subdomain, one of its domains, or its site ID",
			calls: []string{`ListForms "toto.com"`},
		},
		{
			name: "too long to send",
			site: long,
			want: "no site of this account matches " + long + ". Name a site by its subdomain, one of its domains, or its site ID",
		},
		{
			name: "a NUL byte",
			site: "to\x00to.com",
			want: `no site of this account matches to\x00to.com. Name a site by its subdomain, one of its domains, or its site ID`,
		},
		{
			name: "not UTF-8",
			site: "to\xffto.com",
			want: `no site of this account matches to\xFFto.com. Name a site by its subdomain, one of its domains, or its site ID`,
		},
		{
			name:  "a deploy key",
			site:  "toto.com",
			err:   deployKeyRefused(),
			want:  deployKeyLine,
			calls: []string{`ListForms "toto.com"`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakeClient{listErr: tc.err}
			var out bytes.Buffer
			err := List(client, tc.site, &out)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("List() error = %v, want %q", err, tc.want)
			}
			if out.Len() != 0 {
				t.Errorf("List() printed %q, want nothing", out.String())
			}
			assertCalls(t, client, tc.calls...)
		})
	}
}

func TestListWithADeployKeyForTheAccount(t *testing.T) {
	loggedIn(t)
	client := &fakeClient{listErr: deployKeyRefused()}
	err := List(client, "", &bytes.Buffer{})
	if err == nil || err.Error() != deployKeyLine {
		t.Fatalf("List() error = %v, want %q", err, deployKeyLine)
	}
}

func TestEveryCommandNeedsACredentialFirst(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	const want = `not logged in. Run "kamakiri login", or set KAMAKIRI_API_KEY to an API key`
	for name, call := range map[string]func(*fakeClient) error{
		"list": func(c *fakeClient) error { return List(c, "", &bytes.Buffer{}) },
		"show": func(c *fakeClient) error { return Show(c, "f_7Hq2xK9pLm", &bytes.Buffer{}) },
		"submissions": func(c *fakeClient) error {
			return Submissions(c, "toto.com/contact", SubmissionsOptions{}, &bytes.Buffer{})
		},
		"test": func(c *fakeClient) error { return Test(c, "f_7Hq2xK9pLm", &bytes.Buffer{}) },
	} {
		t.Run(name, func(t *testing.T) {
			client := &fakeClient{}
			if err := call(client); err == nil || err.Error() != want {
				t.Errorf("error = %v, want %q", err, want)
			}
			assertCalls(t, client)
		})
	}
}

func TestEveryCommandReturnsTheCredentialsLoadError(t *testing.T) {
	for name, call := range map[string]func(*fakeClient) error{
		"show": func(c *fakeClient) error { return Show(c, "f_7Hq2xK9pLm", &bytes.Buffer{}) },
		"submissions": func(c *fakeClient) error {
			return Submissions(c, "toto.com/contact", SubmissionsOptions{}, &bytes.Buffer{})
		},
		"test": func(c *fakeClient) error { return Test(c, "f_7Hq2xK9pLm", &bytes.Buffer{}) },
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", dir)
			if err := os.MkdirAll(filepath.Join(dir, "kamakiri"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "kamakiri", "credentials.json"), []byte("not json"), 0o600); err != nil {
				t.Fatal(err)
			}
			want := core.RequireCredentials()
			if want == nil {
				t.Fatal("RequireCredentials() error = nil, want a load error")
			}
			client := &fakeClient{}
			if err := call(client); err == nil || err.Error() != want.Error() {
				t.Errorf("error = %v, want %q", err, want)
			}
			assertCalls(t, client)
		})
	}
}

// labelEscapes is a form whose every value from its `_forms` file and its
// site holds a terminal escape, a bidi override or a line break.
func labelEscapes() api.Form {
	f := form("f_7Hq2xK9pLm", "toto.com", "contact")
	f.Label = "toto.com/con\x1b[31mtact"
	f.Name = "contact"
	f.Path = "/_kamakiri/forms/con\u202etact"
	f.Hosts = []string{"toto.com\nwww.evil.com", "\x1b]0;x\x07toto.kamakiri-pages.jp"}
	f.SuccessPath = ptr("/thanks/\r\nLocation: evil")
	f.To = api.FormTo{Address: "info@toto.com\u2028x", State: "declined"}
	f.State = "declined"
	return f
}

func TestListEscapesEveryValueItShows(t *testing.T) {
	loggedIn(t)
	f := labelEscapes()
	f.ID = "f_\x1b[2J"
	f.State = "weird\nstate"
	client := &fakeClient{lists: map[string]*api.FormList{"": {Forms: []api.Form{f}}}}

	var out bytes.Buffer
	if err := List(client, "", &out); err != nil {
		t.Fatalf("List() error = %v", err)
	}
	want := "" +
		"FORM                      ID         TO                          STATE           STORED\n" +
		`toto.com/con\x1B[31mtact  f_\x1B[2J  info@toto.com\xE2\x80\xA8x  weird\x0Astate  0` + "\n"
	if got := out.String(); got != want {
		t.Errorf("List() printed:\n%s\nwant:\n%s", got, want)
	}
}

// showForm is the form the `forms show` block tests render.
func showForm() api.Form {
	f := mailing(form("f_7Hq2xK9pLm", "toto.com", "contact"), "info@toto.com", "declined")
	f.State = "declined"
	f.Hosts = []string{"toto.com", "www.toto.com", "toto.kamakiri-pages.jp"}
	f.SuccessPath = ptr("/thanks/")
	f.Stored = api.FormStored{Total: 3, Honeypot: 5, ByMailState: api.MailStateCounts{Mailed: 1, Waiting: 2}}
	f.Refused = api.FormRefused{Total: 6, ByReason: map[string]int{"rate_limited_site": 2, "foreign_origin": 4}}
	return f
}

func showOutput(t *testing.T, f api.Form) string {
	t.Helper()
	loggedIn(t)
	client := &fakeClient{forms: map[string]*api.Form{f.ID: &f}}
	var out bytes.Buffer
	if err := Show(client, f.ID, &out); err != nil {
		t.Fatalf("Show() error = %v", err)
	}
	assertCalls(t, client, "GetForm "+f.ID)
	return out.String()
}

func TestShowRendersTheContractBlockByteForByte(t *testing.T) {
	want := "" +
		"Form:          toto.com/contact (f_7Hq2xK9pLm)\n" +
		"Action:        /_kamakiri/forms/contact (method=\"post\")\n" +
		"Accepts from:  toto.com, www.toto.com, toto.kamakiri-pages.jp\n" +
		"To:            info@toto.com\n" +
		"State:         declined\n" +
		"Success path:  /thanks/\n" +
		"Stored:        3 submissions (2 waiting), 5 honeypot hits\n" +
		"Mailed today:  0 of 50\n" +
		"\n" +
		"info@toto.com declined, so posts are stored but not mailed. Name another address in to= and deploy.\n" +
		"\n" +
		"Refused posts, last 14 days:\n" +
		"  foreign origin  4\n" +
		"  rate limited    2\n"
	if got := showOutput(t, showForm()); got != want {
		t.Errorf("Show() printed:\n%s\nwant:\n%s", got, want)
	}
}

// A ready form that mails the login address, has no success page, no host
// serving, nothing stored and nothing refused: no line after the rows, and the
// refused heading alone.
func TestShowAReadyFormWithNothingInIt(t *testing.T) {
	f := form("f_3Wd8nB5kQs", "toto.com", "newsletter")
	f.Hosts = []string{}
	f.MailedToday = 1
	want := "" +
		"Form:          toto.com/newsletter (f_3Wd8nB5kQs)\n" +
		"Action:        /_kamakiri/forms/newsletter (method=\"post\")\n" +
		"Accepts from:  (no host is serving)\n" +
		"To:            login address\n" +
		"State:         ready\n" +
		"Success path:  (thank-you page)\n" +
		"Stored:        0 submissions\n" +
		"Mailed today:  1 of 50\n" +
		"\n" +
		"Refused posts, last 14 days: none\n"
	if got := showOutput(t, f); got != want {
		t.Errorf("Show() printed:\n%s\nwant:\n%s", got, want)
	}
}

// A form no longer declared loses its Action and Accepts from rows and gets the
// line for its state, naming its site's label.
func TestShowAFormNoLongerDeclared(t *testing.T) {
	f := mailing(form("f_9Pm4wQ2zRt", "toto.com", "old-contact"), "info@toto.com", "confirmed")
	f.Declared, f.State, f.Hosts = false, "not_declared", []string{}
	f.Stored = api.FormStored{Total: 1, Honeypot: 1, ByMailState: api.MailStateCounts{Mailed: 1}}
	want := "" +
		"Form:          toto.com/old-contact (f_9Pm4wQ2zRt)\n" +
		"To:            info@toto.com\n" +
		"State:         not declared\n" +
		"Success path:  (thank-you page)\n" +
		"Stored:        1 submission, 1 honeypot hit\n" +
		"Mailed today:  0 of 50\n" +
		"\n" +
		"This form is no longer declared by the live deploy of toto.com, so posts to it are refused. Its stored submissions are kept until they are 14 days old.\n" +
		"\n" +
		"Refused posts, last 14 days: none\n"
	if got := showOutput(t, f); got != want {
		t.Errorf("Show() printed:\n%s\nwant:\n%s", got, want)
	}
}

// showTail is what Show prints after the Mailed today row.
func showTail(t *testing.T, f api.Form) string {
	t.Helper()
	got := showOutput(t, f)
	_, tail, ok := strings.Cut(got, "Mailed today:")
	if !ok {
		t.Fatalf("Show() printed no Mailed today row:\n%s", got)
	}
	_, tail, _ = strings.Cut(tail, "\n")
	return tail
}

// Every state gets its word on the State row and its line after the rows; a
// ready form, and an unknown state shown as the server sent it, get none.
func TestShowEveryStateWordAndLine(t *testing.T) {
	for _, tc := range []struct {
		name  string
		form  func(api.Form) api.Form
		word  string
		line  string
		noRow bool
	}{
		{
			name: "ready",
			form: func(f api.Form) api.Form { return f },
			word: "ready",
		},
		{
			name: "waiting for confirmation",
			form: func(f api.Form) api.Form { f = mailing(f, "info@toto.com", "waiting"); f.State = "waiting"; return f },
			word: "waiting for confirmation",
			line: "info@toto.com has not confirmed yet; posts are stored, and mailed once it does. Run `kamakiri email register info@toto.com` to follow it, with --resend if its link was lost.",
		},
		{
			name: "declined",
			form: func(f api.Form) api.Form { f = mailing(f, "info@toto.com", "declined"); f.State = "declined"; return f },
			word: "declined",
			line: "info@toto.com declined, so posts are stored but not mailed. Name another address in to= and deploy.",
		},
		{
			name: "bouncing",
			form: func(f api.Form) api.Form { f = mailing(f, "info@toto.com", "bouncing"); f.State = "bouncing"; return f },
			word: "not mailing (bouncing)",
			line: "Mail to info@toto.com bounced, so posts are stored but not mailed. Run `kamakiri email register info@toto.com --resend` to send a new confirmation link, or name another address in to= and deploy.",
		},
		{
			name: "bouncing to the login address",
			form: func(f api.Form) api.Form { f.To.State, f.State = "bouncing", "bouncing"; return f },
			word: "not mailing (bouncing)",
			line: "Form mail to your login address bounced, so posts are stored but not mailed. It clears the next time you log in with `kamakiri login`.",
		},
		{
			name: "not declared",
			form: func(f api.Form) api.Form { f.Declared, f.State = false, "not_declared"; return f },
			word: "not declared",
			line: "This form is no longer declared by the live deploy of toto.com, so posts to it are refused. Its stored submissions are kept until they are 14 days old.",
		},
		{
			name: "waiting on the login address, which the server never sends",
			form: func(f api.Form) api.Form { f.State = "waiting"; return f },
			word: "waiting for confirmation",
		},
		{
			name: "declined by an escaped address",
			form: func(f api.Form) api.Form { f = mailing(f, "a@b\x1b[0m", "declined"); f.State = "declined"; return f },
			word: "declined",
			line: `a@b\x1B[0m declined, so posts are stored but not mailed. Name another address in to= and deploy.`,
		},
		{
			name: "a state this CLI does not know",
			form: func(f api.Form) api.Form { f.State = "paused\u202e"; return f },
			word: `paused\xE2\x80\xAE`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.form(form("f_7Hq2xK9pLm", "toto.com", "contact"))
			got := showOutput(t, f)
			if !strings.Contains(got, "\nState:         "+tc.word+"\n") {
				t.Errorf("Show() printed no State row %q:\n%s", tc.word, got)
			}
			tail := showTail(t, f)
			want := "\nRefused posts, last 14 days: none\n"
			if tc.line != "" {
				want = "\n" + tc.line + "\n" + want
			}
			if tail != want {
				t.Errorf("after the rows Show() printed:\n%s\nwant:\n%s", tail, want)
			}
		})
	}
}

// The deploy-notice line follows the state line, each on its own line after
// one blank line.
func TestShowTheDeployNoticeLine(t *testing.T) {
	const notice = "Mail from this form waits until the notice about a recent deploy has gone out to your login address; a notice gathered with those of other deploys goes out within the hour."

	ready := form("f_7Hq2xK9pLm", "toto.com", "contact")
	ready.Stored = api.FormStored{Total: 2, ByMailState: api.MailStateCounts{Waiting: 2}, WaitingForNotice: 2}
	if got, want := showTail(t, ready), "\n"+notice+"\n\nRefused posts, last 14 days: none\n"; got != want {
		t.Errorf("a ready form printed:\n%s\nwant:\n%s", got, want)
	}

	waiting := mailing(ready, "info@toto.com", "waiting")
	waiting.State = "waiting"
	want := "\ninfo@toto.com has not confirmed yet; posts are stored, and mailed once it does. Run `kamakiri email register info@toto.com` to follow it, with --resend if its link was lost.\n" + notice + "\n\nRefused posts, last 14 days: none\n"
	if got := showTail(t, waiting); got != want {
		t.Errorf("a waiting form printed:\n%s\nwant:\n%s", got, want)
	}
}

// The Stored row: the count, a parenthesis listing each mail state other than
// mailed that holds any (waiting for a deploy notice counted apart from
// waiting), and the honeypot hits, singular for one.
func TestShowTheStoredRow(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stored api.FormStored
		want   string
	}{
		{"nothing", api.FormStored{}, "0 submissions"},
		{"one mailed", api.FormStored{Total: 1, ByMailState: api.MailStateCounts{Mailed: 1}}, "1 submission"},
		{"every one mailed", api.FormStored{Total: 4, Honeypot: 1, ByMailState: api.MailStateCounts{Mailed: 4}}, "4 submissions, 1 honeypot hit"},
		{"waiting", api.FormStored{Total: 3, Honeypot: 5, ByMailState: api.MailStateCounts{Mailed: 1, Waiting: 2}}, "3 submissions (2 waiting), 5 honeypot hits"},
		{
			"every state",
			api.FormStored{Total: 15, Honeypot: 2, ByMailState: api.MailStateCounts{Mailed: 1, Waiting: 5, Retrying: 3, Failed: 2, Held: 4}, WaitingForNotice: 1},
			"15 submissions (4 waiting, 1 waiting (deploy notice), 3 retrying, 2 failed, 4 held), 2 honeypot hits",
		},
		{
			"every waiting one waits for the notice",
			api.FormStored{Total: 2, ByMailState: api.MailStateCounts{Waiting: 2}, WaitingForNotice: 2},
			"2 submissions (2 waiting (deploy notice))",
		},
		{"held only", api.FormStored{Total: 1, ByMailState: api.MailStateCounts{Held: 1}}, "1 submission (1 held)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := form("f_7Hq2xK9pLm", "toto.com", "contact")
			f.Stored = tc.stored
			got := showOutput(t, f)
			if !strings.Contains(got, "\nStored:        "+tc.want+"\n") {
				t.Errorf("Show() printed:\n%s\nwant the Stored row %q", got, tc.want)
			}
		})
	}
}

// The Stored row in Japanese names the honeypot hits only when there are any.
func TestShowTheStoredRowInJapanese(t *testing.T) {
	useLanguage(t, "ja")
	for _, tc := range []struct {
		name   string
		stored api.FormStored
		want   string
	}{
		{"no hit", api.FormStored{Total: 3, ByMailState: api.MailStateCounts{Mailed: 1, Waiting: 2}}, "送信3件（待機中2件）"},
		{"nothing stored", api.FormStored{}, "送信0件"},
		{"one hit", api.FormStored{Total: 4, Honeypot: 1, ByMailState: api.MailStateCounts{Mailed: 4}}, "送信4件、ハニーポット1件"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := form("f_7Hq2xK9pLm", "toto.com", "contact")
			f.Stored = tc.stored
			got := showOutput(t, f)
			if !strings.Contains(got, "保存:") || !strings.Contains(got, "  "+tc.want+"\n") {
				t.Errorf("Show() printed:\n%s\nwant the Stored row %q", got, tc.want)
			}
		})
	}
}

// The refused rows: by count, most first; a tie in the order a post meets the
// rules; a key this CLI does not know after the known ones of its count, as
// the server sent it; every count right after the widest rule shown.
func TestShowTheRefusedRows(t *testing.T) {
	f := form("f_7Hq2xK9pLm", "toto.com", "contact")
	f.Refused = api.FormRefused{Total: 22, ByReason: map[string]int{
		"honeypot_cap":           3,
		"body_too_large":         3,
		"foreign_origin":         9,
		"zz_new\x1b":             3,
		"aa_new":                 3,
		"rate_limited_all_sites": 1,
		"malformed":              0,
		"storage_cap_site":       3,
	}}
	want := "\nRefused posts, last 14 days:\n" +
		"  foreign origin            9\n" +
		"  body too large            3\n" +
		"  storage limit (site)      3\n" +
		"  honeypot limit            3\n" +
		"  aa_new                    3\n" +
		`  zz_new\x1B                3` + "\n" +
		"  rate limited (all sites)  1\n"
	if got := showTail(t, f); got != want {
		t.Errorf("Show() printed:\n%s\nwant:\n%s", got, want)
	}
}

// Every known rule is worded, in the order a post meets them when the counts
// tie.
func TestShowEveryRefusalRule(t *testing.T) {
	f := form("f_7Hq2xK9pLm", "toto.com", "contact")
	f.Refused.ByReason = map[string]int{}
	for _, key := range []string{"body_too_large", "rate_limited_all_sites", "rate_limited_site", "unsupported_content_type", "malformed", "field_limit", "not_declared", "foreign_origin", "storage_cap_form", "storage_cap_site", "honeypot_cap"} {
		f.Refused.ByReason[key] = 1
	}
	want := "\nRefused posts, last 14 days:\n" +
		"  body too large               1\n" +
		"  rate limited (all sites)     1\n" +
		"  rate limited                 1\n" +
		"  wrong content type           1\n" +
		"  malformed                    1\n" +
		"  field too large or too many  1\n" +
		"  form not declared            1\n" +
		"  foreign origin               1\n" +
		"  storage limit (form)         1\n" +
		"  storage limit (site)         1\n" +
		"  honeypot limit               1\n"
	if got := showTail(t, f); got != want {
		t.Errorf("Show() printed:\n%s\nwant:\n%s", got, want)
	}
}

func TestShowEscapesEveryValueItShows(t *testing.T) {
	f := labelEscapes()
	want := "" +
		`Form:          toto.com/con\x1B[31mtact (f_7Hq2xK9pLm)` + "\n" +
		`Action:        /_kamakiri/forms/con\xE2\x80\xAEtact (method="post")` + "\n" +
		`Accepts from:  toto.com\x0Awww.evil.com, \x1B]0;x\x07toto.kamakiri-pages.jp` + "\n" +
		`To:            info@toto.com\xE2\x80\xA8x` + "\n" +
		"State:         declined\n" +
		`Success path:  /thanks/\x0D\x0ALocation: evil` + "\n" +
		"Stored:        0 submissions\n" +
		"Mailed today:  0 of 50\n" +
		"\n" +
		`info@toto.com\xE2\x80\xA8x declined, so posts are stored but not mailed. Name another address in to= and deploy.` + "\n" +
		"\n" +
		"Refused posts, last 14 days: none\n"
	if got := showOutput(t, f); got != want {
		t.Errorf("Show() printed:\n%s\nwant:\n%s", got, want)
	}
}

// The block of showForm in Japanese: as many lines, the values in one column
// by terminal width, and the state's Japanese word.
func TestShowInJapaneseKeepsItsShape(t *testing.T) {
	useLanguage(t, "ja")
	got := showOutput(t, showForm())
	lines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
	if len(lines) != 14 {
		t.Fatalf("Show() printed %d lines, want 14:\n%s", len(lines), got)
	}
	values := []string{"toto.com/contact (f_7Hq2xK9pLm)", "/_kamakiri/forms/contact", "toto.com、www.toto.com、toto.kamakiri-pages.jp", "info@toto.com", "拒否済み", "/thanks/"}
	column := -1
	for i, value := range values {
		at := strings.Index(lines[i], value)
		if at < 0 {
			t.Fatalf("row %q does not hold %q", lines[i], value)
		}
		width := i18n.Width(lines[i][:at])
		if column < 0 {
			column = width
		}
		if width != column || !strings.HasSuffix(lines[i][:at], "  ") {
			t.Errorf("row %q starts its value at column %d, want %d after two spaces", lines[i], width, column)
		}
	}
	if lines[8] != "" || lines[10] != "" || !strings.HasPrefix(lines[12], "  ") || !strings.HasPrefix(lines[13], "  ") {
		t.Errorf("Show() printed the wrong shape:\n%s", got)
	}

	for i, row := range []struct{ label, value string }{
		{"フォーム:", "toto.com/contact (f_7Hq2xK9pLm)"},
		{"アクション:", `/_kamakiri/forms/contact (method="post")`},
		{"受け付けるホスト:", "toto.com、www.toto.com、toto.kamakiri-pages.jp"},
		{"送信先:", "info@toto.com"},
		{"状態:", "拒否済み"},
		{"送信後のパス:", "/thanks/"},
		{"保存:", "送信3件（待機中2件）、ハニーポット5件"},
		{"本日のメール送信:", "50件中0件"},
	} {
		line := lines[i]
		rest, ok := strings.CutPrefix(line, row.label)
		if !ok || strings.TrimLeft(rest, " ") != row.value {
			t.Errorf("row %d = %q, want the label %q then the value %q", i, line, row.label, row.value)
			continue
		}
		before := line[:len(line)-len(row.value)]
		if width := i18n.Width(before); width != column || !strings.HasSuffix(before, "  ") {
			t.Errorf("row %q starts its value at column %d, want %d after two spaces", line, width, column)
		}
	}
	if lines[9] != "info@toto.com が受信を拒否したため、送信は保存されますがメールでは届けられません。to= に別のアドレスを指定してデプロイしてください。" {
		t.Errorf("state line = %q", lines[9])
	}
	if want := []string{"受け付けなかった送信（過去14日間）:", "  外部のオリジン  4", "  送信数の制限    2"}; !slices.Equal(lines[11:], want) {
		t.Errorf("refused rows = %q, want %q", lines[11:], want)
	}
}

// The Japanese State row holds each state's Japanese word.
func TestShowEveryStateWordInJapanese(t *testing.T) {
	useLanguage(t, "ja")
	for _, tc := range []struct {
		name string
		form func(api.Form) api.Form
		word string
	}{
		{"ready", func(f api.Form) api.Form { return f }, "受信・送信可"},
		{"waiting", func(f api.Form) api.Form { f = mailing(f, "info@toto.com", "waiting"); f.State = "waiting"; return f }, "確認待ち"},
		{"declined", func(f api.Form) api.Form { f = mailing(f, "info@toto.com", "declined"); f.State = "declined"; return f }, "拒否済み"},
		{"bouncing", func(f api.Form) api.Form { f = mailing(f, "info@toto.com", "bouncing"); f.State = "bouncing"; return f }, "送信なし（不達）"},
		{"bouncing to the login address", func(f api.Form) api.Form { f.To.State, f.State = "bouncing", "bouncing"; return f }, "送信なし（不達）"},
		{"not declared", func(f api.Form) api.Form { f.Declared, f.State = false, "not_declared"; return f }, "宣言なし"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := showOutput(t, tc.form(form("f_7Hq2xK9pLm", "toto.com", "contact")))
			var row string
			for _, line := range strings.Split(got, "\n") {
				if rest, ok := strings.CutPrefix(line, "状態:"); ok {
					row = strings.TrimLeft(rest, " ")
				}
			}
			if row != tc.word {
				t.Errorf("State row = %q, want %q in:\n%s", row, tc.word, got)
			}
		})
	}
}

// A form is named by its ID or its address; each wrong name gets its line, and
// a name that cannot be one sends nothing.
func TestNamingAFormRefusals(t *testing.T) {
	loggedIn(t)
	contact := contractForms()[1]
	lists := map[string]*api.FormList{"toto.com": {Forms: []api.Form{contact}, Site: &contact.Site}}

	for _, tc := range []struct {
		name    string
		arg     string
		listErr error
		getErr  error
		want    string
		calls   []string
	}{
		{
			name: "an ID that is not shaped as one",
			arg:  "f_7Hq2xK9pL",
			want: "no form with ID f_7Hq2xK9pL in this account",
		},
		{
			name: "an ID with a character outside the alphabet",
			arg:  "f_7Hq2xK9pL-",
			want: "no form with ID f_7Hq2xK9pL- in this account",
		},
		{
			name: "an ID to escape",
			arg:  "f_\x1b[31m",
			want: `no form with ID f_\x1B[31m in this account`,
		},
		{
			name:  "an ID the account has no form for",
			arg:   "f_0000000000",
			want:  "no form with ID f_0000000000 in this account",
			calls: []string{"GetForm f_0000000000"},
		},
		{
			name:   "an ID with a deploy key",
			arg:    "f_7Hq2xK9pLm",
			getErr: deployKeyRefused(),
			want:   deployKeyLine,
			calls:  []string{"GetForm f_7Hq2xK9pLm"},
		},
		{
			name: "no slash",
			arg:  "contact",
			want: `contact is not a form. Name a form by its address, such as toto.com/contact, or its ID, such as f_7Hq2xK9pLm; run "kamakiri forms" to see yours`,
		},
		{
			name: "two slashes",
			arg:  "toto.com/forms/contact",
			want: `toto.com/forms/contact is not a form. Name a form by its address, such as toto.com/contact, or its ID, such as f_7Hq2xK9pLm; run "kamakiri forms" to see yours`,
		},
		{
			name: "a name the form-name rule refuses",
			arg:  "toto.com/Contact",
			want: `toto.com/Contact is not a form. Name a form by its address, such as toto.com/contact, or its ID, such as f_7Hq2xK9pLm; run "kamakiri forms" to see yours`,
		},
		{
			name: "a name too long",
			arg:  "toto.com/" + strings.Repeat("a", 33),
			want: "toto.com/" + strings.Repeat("a", 33) + ` is not a form. Name a form by its address, such as toto.com/contact, or its ID, such as f_7Hq2xK9pLm; run "kamakiri forms" to see yours`,
		},
		{
			name: "no name",
			arg:  "toto.com/",
			want: `toto.com/ is not a form. Name a form by its address, such as toto.com/contact, or its ID, such as f_7Hq2xK9pLm; run "kamakiri forms" to see yours`,
		},
		{
			name: "a site that normalises to nothing",
			arg:  " ../contact",
			want: ` ../contact is not a form. Name a form by its address, such as toto.com/contact, or its ID, such as f_7Hq2xK9pLm; run "kamakiri forms" to see yours`,
		},
		{
			name: "an argument to escape",
			arg:  "con\u202etact\n",
			want: `con\xE2\x80\xAEtact\x0A is not a form. Name a form by its address, such as toto.com/contact, or its ID, such as f_7Hq2xK9pLm; run "kamakiri forms" to see yours`,
		},
		{
			name: "a site too long to send",
			arg:  strings.Repeat("a", 254) + "/contact",
			want: "no site of this account matches " + strings.Repeat("a", 254) + ".kamakiri-pages.jp. Name a site by its subdomain, one of its domains, or its site ID",
		},
		{
			name:    "a site that matches nothing",
			arg:     "Tata/contact",
			listErr: &api.ErrorResponse{Code: "site_not_found", Message: "No site.", Reference: "tata.kamakiri-pages.jp"},
			want:    "no site of this account matches tata.kamakiri-pages.jp. Name a site by its subdomain, one of its domains, or its site ID",
			calls:   []string{`ListForms "tata"`},
		},
		{
			name:    "a site with a deploy key",
			arg:     "toto.com/contact",
			listErr: deployKeyRefused(),
			want:    deployKeyLine,
			calls:   []string{`ListForms "toto.com"`},
		},
		{
			name:  "a name the site has no form for",
			arg:   "TOTO.com./newsletter",
			want:  `toto.com has no form named newsletter. Run "kamakiri forms list toto.com" to see its forms`,
			calls: []string{`ListForms "toto.com"`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakeClient{lists: lists, listErr: tc.listErr, getErr: tc.getErr}
			var out bytes.Buffer
			err := Show(client, tc.arg, &out)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("Show() error = %v, want %q", err, tc.want)
			}
			if out.Len() != 0 {
				t.Errorf("Show() printed %q, want nothing", out.String())
			}
			assertCalls(t, client, tc.calls...)
		})
	}
}

// An address names the form of that name in the site's listing, which already
// holds everything Show prints, so nothing else is read.
func TestShowByAddressReadsTheSitesListing(t *testing.T) {
	loggedIn(t)
	f := showForm()
	other := form("f_3Wd8nB5kQs", "toto.com", "newsletter")
	client := &fakeClient{lists: map[string]*api.FormList{"toto.com": {Forms: []api.Form{other, f}, Site: &f.Site}}}

	var out bytes.Buffer
	if err := Show(client, " Toto.com./contact", &out); err != nil {
		t.Fatalf("Show() error = %v", err)
	}
	if !strings.HasPrefix(out.String(), "Form:          toto.com/contact (f_7Hq2xK9pLm)\n") {
		t.Errorf("Show() printed:\n%s", out.String())
	}
	assertCalls(t, client, `ListForms "toto.com"`)
}

// contractSubmissions is the page the `forms submissions` block tests render.
func contractSubmissions() []api.Submission {
	return []api.Submission{
		{
			ID: "s_4Kd9wE2rTy", ReceivedAt: "2026-11-25T05:02:11Z", Host: "www.toto.com", Origin: ptr("www.toto.com"),
			Flags: []string{}, MailState: "waiting", WaitingFor: ptr("destination"),
			Fields: []api.SubmissionField{{Name: "email", Value: "hanako@example.jp"}, {Name: "message", Value: "こんにちは。\n見積もりをお願いします。"}},
		},
		{
			ID: "s_2Lm8nB4vCx", ReceivedAt: "2026-11-25T04:40:59Z", Host: "toto.com",
			Flags: []string{"no_origin"}, MailState: "waiting", WaitingFor: ptr("destination"),
			Fields: []api.SubmissionField{{Name: "email", Value: "taro@example.jp"}, {Name: "message", Value: "Hello"}},
		},
		{
			ID: "s_7Pq3rS9tUv", ReceivedAt: "2026-11-24T00:12:00Z", Host: "toto.com", Origin: ptr("toto.com"),
			Flags: []string{"test"}, MailState: "mailed", MailedTo: &api.MailedTo{Address: ptr("info@toto.com")},
			Fields: []api.SubmissionField{{Name: "message", Value: "This is a test submission sent by kamakiri forms test."}},
		},
	}
}

func submissionsForm() api.Form {
	f := mailing(form("f_7Hq2xK9pLm", "toto.com", "contact"), "info@toto.com", "waiting")
	f.State = "waiting"
	f.Stored = api.FormStored{Total: 3, Honeypot: 5, ByMailState: api.MailStateCounts{Mailed: 1, Waiting: 2}}
	return f
}

func runSubmissions(t *testing.T, client *fakeClient, arg string, opts SubmissionsOptions) (string, error) {
	t.Helper()
	loggedIn(t)
	var out bytes.Buffer
	err := Submissions(client, arg, opts, &out)
	return out.String(), err
}

const contractSubmissionsBlock = "" +
	"2026-11-25 14:02 JST  waiting  from www.toto.com\n" +
	"  field: email\n" +
	"  > hanako@example.jp\n" +
	"  field: message\n" +
	"  > こんにちは。\n" +
	"  > 見積もりをお願いします。\n" +
	"\n" +
	"2026-11-25 13:40 JST  waiting  no origin\n" +
	"  field: email\n" +
	"  > taro@example.jp\n" +
	"  field: message\n" +
	"  > Hello\n" +
	"\n" +
	"2026-11-24 09:12 JST  mailed  from toto.com, test\n" +
	"  field: message\n" +
	"  > This is a test submission sent by kamakiri forms test.\n"

func TestSubmissionsRendersTheContractBlockByteForByte(t *testing.T) {
	f := submissionsForm()
	client := &fakeClient{
		lists: map[string]*api.FormList{"toto.com": {Forms: []api.Form{f}}},
		pages: []fakePage{{page: &api.SubmissionPage{Submissions: contractSubmissions()}}},
	}
	got, err := runSubmissions(t, client, "toto.com/contact", SubmissionsOptions{})
	if err != nil {
		t.Fatalf("Submissions() error = %v", err)
	}
	want := "toto.com/contact: 3 submissions stored, kept 14 days from arrival. Newest first.\n" +
		"\n" +
		contractSubmissionsBlock +
		"\n" +
		"Not shown: 5 honeypot hits. Run with --honeypot to include them.\n"
	if got != want {
		t.Errorf("Submissions() printed:\n%s\nwant:\n%s", got, want)
	}
	assertCalls(t, client, `ListForms "toto.com"`, `ListSubmissions f_7Hq2xK9pLm "" 20 false`)
}

func honeypotHeaderFor(t *testing.T, total, hits int, lang string) string {
	t.Helper()
	if lang != "" {
		useLanguage(t, lang)
	}
	f := submissionsForm()
	f.Stored.Total, f.Stored.Honeypot = total, hits
	client := &fakeClient{
		forms: map[string]*api.Form{f.ID: &f},
		pages: []fakePage{{page: &api.SubmissionPage{Submissions: contractSubmissions()}}},
	}
	got, err := runSubmissions(t, client, f.ID, SubmissionsOptions{Honeypot: true})
	if err != nil {
		t.Fatalf("Submissions() error = %v", err)
	}
	return strings.SplitN(got, "\n", 2)[0]
}

func TestSubmissionsHoneypotHeaderCountsBothForEachPairing(t *testing.T) {
	label := "toto.com/contact"
	for _, tc := range []struct {
		total, hits int
		want        string
	}{
		{1, 1, label + ": 1 submission and 1 honeypot hit stored, kept 14 days from arrival. Newest first."},
		{1, 5, label + ": 1 submission and 5 honeypot hits stored, kept 14 days from arrival. Newest first."},
		{30, 1, label + ": 30 submissions and 1 honeypot hit stored, kept 14 days from arrival. Newest first."},
		{30, 5, label + ": 30 submissions and 5 honeypot hits stored, kept 14 days from arrival. Newest first."},
		{3, 0, label + ": 3 submissions and 0 honeypot hits stored, kept 14 days from arrival. Newest first."},
		{1, 0, label + ": 1 submission and 0 honeypot hits stored, kept 14 days from arrival. Newest first."},
	} {
		if got := honeypotHeaderFor(t, tc.total, tc.hits, ""); got != tc.want {
			t.Errorf("header for %d and %d = %q, want %q", tc.total, tc.hits, got, tc.want)
		}
	}
}

func TestSubmissionsHoneypotHeaderInJapanese(t *testing.T) {
	want := "toto.com/contact: 送信30件とハニーポット5件を保存しています（受信から14日間保存）。新しい順に表示します。"
	if got := honeypotHeaderFor(t, 30, 5, "ja"); got != want {
		t.Errorf("header = %q, want %q", got, want)
	}
}

// A form with 30 submissions and 5 honeypot hits stored, listed with
// --honeypot, shows one page of 20 rows, so the whole output runs from the
// header counting 30 and 5 to a closing line saying 15 are not shown.
func TestSubmissionsHoneypotWholeOutputAddsUp(t *testing.T) {
	f := submissionsForm()
	f.Stored.Total, f.Stored.Honeypot = 30, 5
	next := "cursor"
	client := &fakeClient{
		lists: map[string]*api.FormList{"toto.com": {Forms: []api.Form{f}}},
		pages: []fakePage{{page: &api.SubmissionPage{Submissions: numbered(0, 20), Next: &next}}},
	}
	got, err := runSubmissions(t, client, "toto.com/contact", SubmissionsOptions{Honeypot: true})
	if err != nil {
		t.Fatalf("Submissions() error = %v", err)
	}
	want := "toto.com/contact: 30 submissions and 5 honeypot hits stored, kept 14 days from arrival. Newest first.\n\n"
	for i := 0; i < 20; i++ {
		want += fmt.Sprintf("2026-11-25 14:02 JST  mailed  from toto.com\n  field: n\n  > %d\n", i)
		if i < 19 {
			want += "\n"
		}
	}
	want += "\n15 older submissions not shown. Run with --all to show every one.\n"
	if got != want {
		t.Errorf("Submissions() printed:\n%s\nwant:\n%s", got, want)
	}
}

func TestSubmissionsHoneypotKeepsTheEmptyAndPlainHeaders(t *testing.T) {
	f := submissionsForm()
	client := &fakeClient{
		lists: map[string]*api.FormList{"toto.com": {Forms: []api.Form{f}}},
		pages: []fakePage{{page: &api.SubmissionPage{Submissions: []api.Submission{}}}},
	}
	got, err := runSubmissions(t, client, "toto.com/contact", SubmissionsOptions{Honeypot: true})
	if err != nil {
		t.Fatalf("Submissions() error = %v", err)
	}
	if want := "No submissions stored for toto.com/contact. Submissions are kept 14 days from arrival.\n"; !strings.HasPrefix(got, want) {
		t.Errorf("empty page with --honeypot printed %q, want it to start %q", got, want)
	}

	client = &fakeClient{
		lists: map[string]*api.FormList{"toto.com": {Forms: []api.Form{f}}},
		pages: []fakePage{{page: &api.SubmissionPage{Submissions: contractSubmissions()}}},
	}
	got, err = runSubmissions(t, client, "toto.com/contact", SubmissionsOptions{})
	if err != nil {
		t.Fatalf("Submissions() error = %v", err)
	}
	if want := "toto.com/contact: 3 submissions stored, kept 14 days from arrival. Newest first.\n"; !strings.HasPrefix(got, want) {
		t.Errorf("page without --honeypot printed %q, want it to start %q", got, want)
	}
}

// The same page in Japanese keeps its lines: the bilingual markers and the time
// are the same bytes, and the mail state and the origin part are in Japanese.
func TestSubmissionsInJapaneseKeepsItsShape(t *testing.T) {
	useLanguage(t, "ja")
	f := submissionsForm()
	client := &fakeClient{
		forms: map[string]*api.Form{f.ID: &f},
		pages: []fakePage{{page: &api.SubmissionPage{Submissions: contractSubmissions()}}},
	}
	got, err := runSubmissions(t, client, f.ID, SubmissionsOptions{})
	if err != nil {
		t.Fatalf("Submissions() error = %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
	english := strings.Split(strings.TrimSuffix(contractSubmissionsBlock, "\n"), "\n")
	if len(lines) != len(english)+4 {
		t.Fatalf("Submissions() printed %d lines, want %d:\n%s", len(lines), len(english)+4, got)
	}
	for i, line := range english {
		if strings.Contains(line, "JST") {
			continue
		}
		if lines[i+2] != line {
			t.Errorf("line %d = %q, want %q", i+2, lines[i+2], line)
		}
	}
	if want := "toto.com/contact: 送信3件を保存しています（受信から14日間保存）。新しい順に表示します。"; lines[0] != want || lines[1] != "" {
		t.Errorf("first lines = %q, want %q then an empty line", lines[:2], want)
	}
	if n := len(lines); lines[n-2] != "" || lines[n-1] != "ハニーポット5件は表示していません。含めるには --honeypot を付けて実行してください。" {
		t.Errorf("closing lines = %q", lines[len(lines)-2:])
	}
	for i, prefix := range map[int]string{2: "2026-11-25 14:02 JST  待機中  ", 9: "2026-11-25 13:40 JST  待機中  オリジンなし", 15: "2026-11-24 09:12 JST  送信済み  "} {
		if !strings.HasPrefix(lines[i], prefix) {
			t.Errorf("line %d = %q, want it to start %q", i, lines[i], prefix)
		}
	}
}

func TestSubmissionsWithNoneStored(t *testing.T) {
	f := form("f_7Hq2xK9pLm", "toto.com", "contact")

	client := &fakeClient{forms: map[string]*api.Form{f.ID: &f}}
	got, err := runSubmissions(t, client, f.ID, SubmissionsOptions{})
	if err != nil {
		t.Fatalf("Submissions() error = %v", err)
	}
	if want := "No submissions stored for toto.com/contact. Submissions are kept 14 days from arrival.\n"; got != want {
		t.Errorf("Submissions() printed %q, want %q", got, want)
	}

	f.Stored.Honeypot = 1
	client = &fakeClient{forms: map[string]*api.Form{f.ID: &f}}
	got, err = runSubmissions(t, client, f.ID, SubmissionsOptions{})
	if err != nil {
		t.Fatalf("Submissions() error = %v", err)
	}
	want := "No submissions stored for toto.com/contact. Submissions are kept 14 days from arrival.\n" +
		"\n" +
		"Not shown: 1 honeypot hit. Run with --honeypot to include it.\n"
	if got != want {
		t.Errorf("Submissions() printed %q, want %q", got, want)
	}
}

func numbered(from, count int) []api.Submission {
	page := make([]api.Submission, count)
	for i := range page {
		page[i] = api.Submission{
			ID: fmt.Sprintf("s_%010d", from+i), ReceivedAt: "2026-11-25T05:02:11Z", Origin: ptr("toto.com"),
			Flags: []string{}, MailState: "mailed",
			Fields: []api.SubmissionField{{Name: "n", Value: fmt.Sprint(from + i)}},
		}
	}
	return page
}

func countRows(out string) int { return strings.Count(out, "\n  field: n\n") }

// Without --all one page of 20 is shown, then a line naming how many stored
// submissions are not, honeypot hits counted only when they are asked for.
func TestSubmissionsShowsTwentyThenTheOlderLine(t *testing.T) {
	f := form("f_7Hq2xK9pLm", "toto.com", "contact")
	f.Stored = api.FormStored{Total: 37, Honeypot: 4}

	for _, tc := range []struct {
		name     string
		honeypot bool
		want     string
	}{
		{"without honeypot hits", false, "\n17 older submissions not shown. Run with --all to show every one.\nNot shown: 4 honeypot hits. Run with --honeypot to include them.\n"},
		{"with honeypot hits", true, "\n21 older submissions not shown. Run with --all to show every one.\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakeClient{forms: map[string]*api.Form{f.ID: &f}, pages: []fakePage{{page: &api.SubmissionPage{Submissions: numbered(0, 20), Next: ptr("c_1")}}}}
			got, err := runSubmissions(t, client, f.ID, SubmissionsOptions{Honeypot: tc.honeypot})
			if err != nil {
				t.Fatalf("Submissions() error = %v", err)
			}
			header := "toto.com/contact: 37 submissions stored, kept 14 days from arrival. Newest first.\n\n"
			if tc.honeypot {
				header = "toto.com/contact: 37 submissions and 4 honeypot hits stored, kept 14 days from arrival. Newest first.\n\n"
			}
			if !strings.HasPrefix(got, header) {
				t.Errorf("Submissions() printed the wrong first line:\n%s", got)
			}
			if rows := countRows(got); rows != 20 {
				t.Errorf("Submissions() printed %d submissions, want 20", rows)
			}
			if !strings.HasSuffix(got, "  > 19\n"+tc.want) {
				t.Errorf("Submissions() ended:\n%s\nwant it to end:\n%s", got[max(0, len(got)-300):], tc.want)
			}
			assertCalls(t, client, "GetForm f_7Hq2xK9pLm", fmt.Sprintf(`ListSubmissions f_7Hq2xK9pLm "" 20 %v`, tc.honeypot))
		})
	}
}

func TestSubmissionsSingularLines(t *testing.T) {
	f := form("f_7Hq2xK9pLm", "toto.com", "contact")
	f.Stored = api.FormStored{Total: 2}
	client := &fakeClient{forms: map[string]*api.Form{f.ID: &f}, pages: []fakePage{{page: &api.SubmissionPage{Submissions: numbered(0, 1), Next: ptr("c_1")}}}}
	got, err := runSubmissions(t, client, f.ID, SubmissionsOptions{})
	if err != nil {
		t.Fatalf("Submissions() error = %v", err)
	}
	if !strings.HasPrefix(got, "toto.com/contact: 2 submissions stored") || !strings.HasSuffix(got, "\n\n1 older submission not shown. Run with --all to show it.\n") {
		t.Errorf("Submissions() printed:\n%s", got)
	}

	f.Stored = api.FormStored{Total: 1}
	client = &fakeClient{forms: map[string]*api.Form{f.ID: &f}, pages: []fakePage{{page: &api.SubmissionPage{Submissions: numbered(0, 1)}}}}
	got, err = runSubmissions(t, client, f.ID, SubmissionsOptions{})
	if err != nil {
		t.Fatalf("Submissions() error = %v", err)
	}
	if want := "toto.com/contact: 1 submission stored, kept 14 days from arrival. Newest first.\n\n2026-11-25 14:02 JST  mailed  from toto.com\n  field: n\n  > 0\n"; got != want {
		t.Errorf("Submissions() printed %q, want %q", got, want)
	}
}

// No older line when the page has no next, and none when the counts say
// nothing is left, whatever the cursor says.
func TestSubmissionsOlderLineOnlyWhenSomeAreLeft(t *testing.T) {
	f := form("f_7Hq2xK9pLm", "toto.com", "contact")
	for _, tc := range []struct {
		name  string
		total int
		next  *string
	}{
		{"no next", 40, nil},
		{"a next but nothing left", 20, ptr("c_1")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.Stored = api.FormStored{Total: tc.total}
			client := &fakeClient{forms: map[string]*api.Form{f.ID: &f}, pages: []fakePage{{page: &api.SubmissionPage{Submissions: numbered(0, 20), Next: tc.next}}}}
			got, err := runSubmissions(t, client, f.ID, SubmissionsOptions{})
			if err != nil {
				t.Fatalf("Submissions() error = %v", err)
			}
			if !strings.HasSuffix(got, "  > 19\n") {
				t.Errorf("Submissions() ended:\n%s", got[max(0, len(got)-200):])
			}
		})
	}
}

// --all reads pages of 100 by their cursors, in order, printing each as it
// arrives, until a page has no next.
func TestSubmissionsAllWalksEveryPage(t *testing.T) {
	f := form("f_7Hq2xK9pLm", "toto.com", "contact")
	f.Stored = api.FormStored{Total: 250, Honeypot: 2}
	client := &fakeClient{forms: map[string]*api.Form{f.ID: &f}, pages: []fakePage{
		{page: &api.SubmissionPage{Submissions: numbered(0, 100), Next: ptr("c_1")}},
		{page: &api.SubmissionPage{Submissions: numbered(100, 100), Next: ptr("c_2")}},
		{page: &api.SubmissionPage{Submissions: numbered(200, 50)}},
	}}
	got, err := runSubmissions(t, client, f.ID, SubmissionsOptions{All: true})
	if err != nil {
		t.Fatalf("Submissions() error = %v", err)
	}
	if rows := countRows(got); rows != 250 {
		t.Errorf("Submissions() printed %d submissions, want 250", rows)
	}
	for i := 0; i < 250; i++ {
		if !strings.Contains(got, fmt.Sprintf("  > %d\n", i)) {
			t.Fatalf("submission %d is missing", i)
		}
	}
	if !strings.Contains(got, "  > 99\n\n2026-11-25 14:02 JST  mailed  from toto.com\n  field: n\n  > 100\n") {
		t.Error("the second page does not follow the first")
	}
	if !strings.HasSuffix(got, "  > 249\n\nNot shown: 2 honeypot hits. Run with --honeypot to include them.\n") {
		t.Errorf("Submissions() ended:\n%s", got[max(0, len(got)-300):])
	}
	assertCalls(t, client, "GetForm f_7Hq2xK9pLm",
		`ListSubmissions f_7Hq2xK9pLm "" 100 false`,
		`ListSubmissions f_7Hq2xK9pLm "c_1" 100 false`,
		`ListSubmissions f_7Hq2xK9pLm "c_2" 100 false`)
}

// The walk also ends on an empty page and on a cursor already sent, the empty
// one included, any of which would otherwise loop for as long as the server
// answers.
func TestSubmissionsAllStopsOnAPageThatGoesNowhere(t *testing.T) {
	f := form("f_7Hq2xK9pLm", "toto.com", "contact")
	f.Stored = api.FormStored{Total: 150}

	for _, tc := range []struct {
		name  string
		pages []fakePage
		calls []string
		rows  int
	}{
		{
			name: "an empty page",
			pages: []fakePage{
				{page: &api.SubmissionPage{Submissions: numbered(0, 100), Next: ptr("c_1")}},
				{page: &api.SubmissionPage{Next: ptr("c_2")}},
				{page: &api.SubmissionPage{Submissions: numbered(100, 50)}},
			},
			calls: []string{"GetForm f_7Hq2xK9pLm", `ListSubmissions f_7Hq2xK9pLm "" 100 true`, `ListSubmissions f_7Hq2xK9pLm "c_1" 100 true`},
			rows:  100,
		},
		{
			name: "a repeated cursor",
			pages: []fakePage{
				{page: &api.SubmissionPage{Submissions: numbered(0, 100), Next: ptr("c_1")}},
				{page: &api.SubmissionPage{Submissions: numbered(100, 50), Next: ptr("c_1")}},
				{page: &api.SubmissionPage{Submissions: numbered(150, 50)}},
			},
			calls: []string{"GetForm f_7Hq2xK9pLm", `ListSubmissions f_7Hq2xK9pLm "" 100 true`, `ListSubmissions f_7Hq2xK9pLm "c_1" 100 true`},
			rows:  150,
		},
		{
			name: "an empty cursor",
			pages: []fakePage{
				{page: &api.SubmissionPage{Submissions: numbered(0, 100), Next: ptr("c_1")}},
				{page: &api.SubmissionPage{Submissions: numbered(100, 50), Next: ptr("")}},
				{page: &api.SubmissionPage{Submissions: numbered(150, 50)}},
			},
			calls: []string{"GetForm f_7Hq2xK9pLm", `ListSubmissions f_7Hq2xK9pLm "" 100 true`, `ListSubmissions f_7Hq2xK9pLm "c_1" 100 true`},
			rows:  150,
		},
		{
			name: "a cursor cycle",
			pages: []fakePage{
				{page: &api.SubmissionPage{Submissions: numbered(0, 100), Next: ptr("c_1")}},
				{page: &api.SubmissionPage{Submissions: numbered(100, 100), Next: ptr("c_2")}},
				{page: &api.SubmissionPage{Submissions: numbered(200, 50), Next: ptr("c_1")}},
				{page: &api.SubmissionPage{Submissions: numbered(250, 50)}},
			},
			calls: []string{
				"GetForm f_7Hq2xK9pLm", `ListSubmissions f_7Hq2xK9pLm "" 100 true`,
				`ListSubmissions f_7Hq2xK9pLm "c_1" 100 true`, `ListSubmissions f_7Hq2xK9pLm "c_2" 100 true`,
			},
			rows: 250,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakeClient{forms: map[string]*api.Form{f.ID: &f}, pages: tc.pages}
			got, err := runSubmissions(t, client, f.ID, SubmissionsOptions{All: true, Honeypot: true})
			if err != nil {
				t.Fatalf("Submissions() error = %v", err)
			}
			if rows := countRows(got); rows != tc.rows {
				t.Errorf("Submissions() printed %d submissions, want %d", rows, tc.rows)
			}
			assertCalls(t, client, tc.calls...)
		})
	}
}

// A page read that fails mid-walk ends the command with its error, after the
// pages already printed.
func TestSubmissionsAllFailingMidWalk(t *testing.T) {
	f := form("f_7Hq2xK9pLm", "toto.com", "contact")
	f.Stored = api.FormStored{Total: 250}
	client := &fakeClient{forms: map[string]*api.Form{f.ID: &f}, pages: []fakePage{
		{page: &api.SubmissionPage{Submissions: numbered(0, 100), Next: ptr("c_1")}},
		{err: errors.New("request failed: connection reset")},
	}}
	got, err := runSubmissions(t, client, f.ID, SubmissionsOptions{All: true})
	if err == nil || err.Error() != "request failed: connection reset" {
		t.Fatalf("Submissions() error = %v, want the page's error", err)
	}
	if rows := countRows(got); rows != 100 || !strings.HasSuffix(got, "  > 99\n") {
		t.Errorf("Submissions() printed %d submissions before failing, want the first page's 100 and nothing after", rows)
	}
}

// A form gone between naming it and reading its submissions is worded by how
// it was named.
func TestSubmissionsFormGoneMidway(t *testing.T) {
	f := form("f_7Hq2xK9pLm", "toto.com", "contact")

	client := &fakeClient{forms: map[string]*api.Form{f.ID: &f}, pages: []fakePage{{err: formNotFound()}}}
	if _, err := runSubmissions(t, client, f.ID, SubmissionsOptions{}); err == nil || err.Error() != "no form with ID f_7Hq2xK9pLm in this account" {
		t.Errorf("by ID: error = %v", err)
	}

	client = &fakeClient{lists: map[string]*api.FormList{"toto.com": {Forms: []api.Form{f}}}, pages: []fakePage{{err: formNotFound()}}}
	if _, err := runSubmissions(t, client, "toto.com/contact", SubmissionsOptions{}); err == nil || err.Error() != `toto.com has no form named contact. Run "kamakiri forms list toto.com" to see its forms` {
		t.Errorf("by address: error = %v", err)
	}
}

// Every mail state is worded, a submission waiting for a deploy notice says so,
// a honeypot hit carries its flag, and anything this CLI does not know is shown
// as the server sent it.
func TestSubmissionsHeaderLines(t *testing.T) {
	for _, tc := range []struct {
		name string
		sub  api.Submission
		want string
	}{
		{"mailed", api.Submission{MailState: "mailed", Origin: ptr("toto.com")}, "mailed  from toto.com"},
		{"waiting", api.Submission{MailState: "waiting", Origin: ptr("toto.com")}, "waiting  from toto.com"},
		{"waiting for a destination", api.Submission{MailState: "waiting", WaitingFor: ptr("destination"), Origin: ptr("toto.com")}, "waiting  from toto.com"},
		{"waiting for the deploy notice", api.Submission{MailState: "waiting", WaitingFor: ptr("deploy_notice"), Origin: ptr("toto.com")}, "waiting (deploy notice)  from toto.com"},
		{"retrying", api.Submission{MailState: "retrying", Flags: []string{"no_origin"}}, "retrying  no origin"},
		{"failed", api.Submission{MailState: "failed", Flags: []string{"no_origin", "test"}}, "failed  no origin, test"},
		{"held", api.Submission{MailState: "held", Origin: ptr("toto.com")}, "held  from toto.com"},
		{"a honeypot hit", api.Submission{MailState: "not_mailed_honeypot", Origin: ptr("toto.com"), Flags: []string{"honeypot"}}, "not mailed (honeypot)  from toto.com, honeypot"},
		{"a honeypot hit with no origin", api.Submission{MailState: "not_mailed_honeypot", Flags: []string{"no_origin", "honeypot", "test"}}, "not mailed (honeypot)  no origin, honeypot, test"},
		{"an unknown mail state and flag", api.Submission{MailState: "lost\x1b", Origin: ptr("toto.com"), Flags: []string{"new\u202e"}}, `lost\x1B  from toto.com, new\xE2\x80\xAE`},
		{"an origin to escape", api.Submission{MailState: "mailed", Origin: ptr("evil\x1b]0;x\x07.com")}, `mailed  from evil\x1B]0;x\x07.com`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := form("f_7Hq2xK9pLm", "toto.com", "contact")
			f.Stored.Total = 1
			tc.sub.ReceivedAt = "2026-11-25T15:00:59Z"
			client := &fakeClient{forms: map[string]*api.Form{f.ID: &f}, pages: []fakePage{{page: &api.SubmissionPage{Submissions: []api.Submission{tc.sub}}}}}
			got, err := runSubmissions(t, client, f.ID, SubmissionsOptions{Honeypot: true})
			if err != nil {
				t.Fatalf("Submissions() error = %v", err)
			}
			if want := "\n\n2026-11-26 00:00 JST  " + tc.want + "\n"; !strings.HasSuffix(got, want) {
				t.Errorf("Submissions() printed:\n%s\nwant it to end %q", got, want)
			}
		})
	}
}

// A time that does not parse is shown as the server sent it, escaped.
func TestSubmissionsUnparsableTime(t *testing.T) {
	f := form("f_7Hq2xK9pLm", "toto.com", "contact")
	f.Stored.Total = 1
	sub := api.Submission{ReceivedAt: "yesterday\x1b[2J", MailState: "mailed", Origin: ptr("toto.com")}
	client := &fakeClient{forms: map[string]*api.Form{f.ID: &f}, pages: []fakePage{{page: &api.SubmissionPage{Submissions: []api.Submission{sub}}}}}
	got, err := runSubmissions(t, client, f.ID, SubmissionsOptions{})
	if err != nil {
		t.Fatalf("Submissions() error = %v", err)
	}
	if want := "\n\nyesterday\\x1B[2J  mailed  from toto.com\n"; !strings.HasSuffix(got, want) {
		t.Errorf("Submissions() printed %q, want it to end %q", got, want)
	}
}

// A field's name is shown on one line and its value line by line, each escaped,
// so a visitor's text never starts a line: a value that looks like the CLI's
// own lines is still indented under its marker.
func TestSubmissionsFieldsAreEscapedAndIndented(t *testing.T) {
	f := form("f_7Hq2xK9pLm", "toto.com", "contact")
	f.Label = "toto.com/con\x1b[31mtact"
	f.Stored.Total = 1
	sub := api.Submission{
		ReceivedAt: "2026-11-25T05:02:11Z", MailState: "mailed", Origin: ptr("toto.com"),
		Fields: []api.SubmissionField{
			{Name: "na\nme\x1b[0m", Value: "field: spoofed\n> spoofed\r\n2026-11-25 14:02 JST  mailed  from toto.com\u2028\u202eevil"},
			{Name: "empty", Value: ""},
			{Name: "", Value: "line\n"},
		},
	}
	client := &fakeClient{forms: map[string]*api.Form{f.ID: &f}, pages: []fakePage{{page: &api.SubmissionPage{Submissions: []api.Submission{sub}}}}}
	got, err := runSubmissions(t, client, f.ID, SubmissionsOptions{})
	if err != nil {
		t.Fatalf("Submissions() error = %v", err)
	}
	want := `toto.com/con\x1B[31mtact: 1 submission stored, kept 14 days from arrival. Newest first.` + "\n" +
		"\n" +
		"2026-11-25 14:02 JST  mailed  from toto.com\n" +
		`  field: na\x0Ame\x1B[0m` + "\n" +
		"  > field: spoofed\n" +
		"  > > spoofed\n" +
		"  > 2026-11-25 14:02 JST  mailed  from toto.com\n" +
		`  > \xE2\x80\xAEevil` + "\n" +
		"  field: empty\n" +
		"  > \n" +
		"  field: \n" +
		"  > line\n" +
		"  > \n"
	if got != want {
		t.Errorf("Submissions() printed:\n%s\nwant:\n%s", got, want)
	}
}

// A refusal this CLI has no wording for is shown with the server's own
// message, held to the display rule like every other string from the API.
func TestServerRefusalMessagesAreEscaped(t *testing.T) {
	refusal := &api.ErrorResponse{Code: "something_new", Message: "bad\x1b[2J\nline"}
	const want = `bad\x1B[2J\x0Aline`
	f := form("f_7Hq2xK9pLm", "toto.com", "contact")

	t.Run("a listing with no site", func(t *testing.T) {
		loggedIn(t)
		client := &fakeClient{listErr: refusal}
		err := List(client, "", &bytes.Buffer{})
		if err == nil || err.Error() != want {
			t.Errorf("List() error = %v, want %q", err, want)
		}
	})
	t.Run("a listing of a site", func(t *testing.T) {
		loggedIn(t)
		client := &fakeClient{listErr: refusal}
		err := List(client, "toto.com", &bytes.Buffer{})
		if err == nil || err.Error() != want {
			t.Errorf("List() error = %v, want %q", err, want)
		}
	})
	t.Run("a submissions page read", func(t *testing.T) {
		client := &fakeClient{forms: map[string]*api.Form{f.ID: &f}, pages: []fakePage{{err: refusal}}}
		_, err := runSubmissions(t, client, f.ID, SubmissionsOptions{})
		if err == nil || err.Error() != want {
			t.Errorf("Submissions() error = %v, want %q", err, want)
		}
	})
}

// An error that is not a refusal can carry bytes of the answer as sent, so it
// is held to the display rule whole.
func TestNonRefusalErrorsAreEscaped(t *testing.T) {
	t.Run("a decode error naming a key", func(t *testing.T) {
		loggedIn(t)
		decodeErr := fmt.Errorf("parse response: %w", errors.New("json: cannot unmarshal string into Go struct field formResponse.form.refused.by_reason.\x1b[2J‮ of type int"))
		client := &fakeClient{getErr: decodeErr}
		err := Show(client, "f_7Hq2xK9pLm", &bytes.Buffer{})
		const want = `parse response: json: cannot unmarshal string into Go struct field formResponse.form.refused.by_reason.\x1B[2J\xE2\x80\xAE of type int`
		if err == nil || err.Error() != want {
			t.Errorf("Show() error = %v, want %q", err, want)
		}
	})
	t.Run("through the real decoder", func(t *testing.T) {
		loggedIn(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/forms/f_7Hq2xK9pLm" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"form":{"id":"f_7Hq2xK9pLm","refused":{"by_reason":{"\u001b[2J":"x"}}}}`))
		}))
		defer srv.Close()
		err := Show(api.NewClient(srv.URL), "f_7Hq2xK9pLm", &bytes.Buffer{})
		if err == nil {
			t.Fatal("Show() error = nil, want a decode error")
		}
		if !strings.Contains(err.Error(), `by_reason.\x1B[2J`) || strings.ContainsRune(err.Error(), 0x1b) {
			t.Errorf("Show() error = %q, want the key escaped and no ESC byte", err.Error())
		}
	})
}

// A deploy key's refusal of a page read is worded as every command words it.
func TestSubmissionsPageReadRefusedForADeployKey(t *testing.T) {
	f := form("f_7Hq2xK9pLm", "toto.com", "contact")
	client := &fakeClient{forms: map[string]*api.Form{f.ID: &f}, pages: []fakePage{{err: deployKeyRefused()}}}
	_, err := runSubmissions(t, client, f.ID, SubmissionsOptions{})
	if err == nil || err.Error() != deployKeyLine {
		t.Errorf("Submissions() error = %v, want %q", err, deployKeyLine)
	}
}

// Every echo of an ID, a label or a site the API or the command line supplied
// is held to the display rule.
func TestEchoesAreEscaped(t *testing.T) {
	t.Run("the ID on show's Form row", func(t *testing.T) {
		loggedIn(t)
		f := form("f_\x1b[2J\n", "toto.com", "contact")
		client := &fakeClient{forms: map[string]*api.Form{"f_7Hq2xK9pLm": &f}}
		var out bytes.Buffer
		if err := Show(client, "f_7Hq2xK9pLm", &out); err != nil {
			t.Fatalf("Show() error = %v", err)
		}
		want := `Form:          toto.com/contact (f_\x1B[2J\x0A)` + "\n"
		if !strings.HasPrefix(out.String(), want) {
			t.Errorf("Show() printed:\n%s\nwant it to start %q", out.String(), want)
		}
	})
	t.Run("the label on the empty submissions line", func(t *testing.T) {
		f := form("f_7Hq2xK9pLm", "toto.com", "contact")
		f.Label = "toto.com/con\x1b[31mtact\n"
		client := &fakeClient{forms: map[string]*api.Form{f.ID: &f}}
		got, err := runSubmissions(t, client, f.ID, SubmissionsOptions{})
		if err != nil {
			t.Fatalf("Submissions() error = %v", err)
		}
		want := `No submissions stored for toto.com/con\x1B[31mtact\x0A. Submissions are kept 14 days from arrival.` + "\n"
		if got != want {
			t.Errorf("Submissions() printed %q, want %q", got, want)
		}
	})
	t.Run("the site label on the one-site empty line", func(t *testing.T) {
		loggedIn(t)
		client := &fakeClient{lists: map[string]*api.FormList{"toto.com": {Site: &api.LabeledSite{ID: "s1", Label: "to\x1b[2Jto.com"}}}}
		var out bytes.Buffer
		if err := List(client, "toto.com", &out); err != nil {
			t.Fatalf("List() error = %v", err)
		}
		if want := `to\x1B[2Jto.com has no forms.`; !strings.HasPrefix(out.String(), want) {
			t.Errorf("List() printed %q, want it to start %q", out.String(), want)
		}
	})
	t.Run("the site label on the not-declared state line", func(t *testing.T) {
		f := form("f_7Hq2xK9pLm", "toto.com", "contact")
		f.Declared, f.State = false, "not_declared"
		f.Site.Label = "to\x1b[2Jto.com"
		want := "\nThis form is no longer declared by the live deploy of to\\x1B[2Jto.com, so posts to it are refused. Its stored submissions are kept until they are 14 days old.\n"
		if got := showTail(t, f); !strings.HasPrefix(got, want) {
			t.Errorf("after the rows Show() printed:\n%s\nwant it to start:\n%s", got, want)
		}
	})
	t.Run("the normalised site on the no form named line", func(t *testing.T) {
		loggedIn(t)
		client := &fakeClient{}
		err := Show(client, "To\x1b[2Jto.com/contact", &bytes.Buffer{})
		want := `to\x1B[2jto.com has no form named contact. Run "kamakiri forms list to\x1B[2jto.com" to see its forms`
		if err == nil || err.Error() != want {
			t.Errorf("Show() error = %v, want %q", err, want)
		}
	})
}

// Each mail state of a submission has its Japanese words, between the time
// and the origin part.
func TestSubmissionsMailStateWordsInJapanese(t *testing.T) {
	useLanguage(t, "ja")
	for _, tc := range []struct {
		sub  api.Submission
		word string
	}{
		{api.Submission{MailState: "mailed"}, "送信済み"},
		{api.Submission{MailState: "waiting"}, "待機中"},
		{api.Submission{MailState: "waiting", WaitingFor: ptr("deploy_notice")}, "待機中（デプロイ通知）"},
		{api.Submission{MailState: "retrying"}, "再試行中"},
		{api.Submission{MailState: "failed"}, "失敗"},
		{api.Submission{MailState: "held"}, "保留（翌日まとめて送信）"},
		{api.Submission{MailState: "not_mailed_honeypot"}, "送信なし（ハニーポット）"},
	} {
		t.Run(tc.word, func(t *testing.T) {
			f := form("f_7Hq2xK9pLm", "toto.com", "contact")
			f.Stored.Total = 1
			tc.sub.ReceivedAt = "2026-11-25T15:00:59Z"
			tc.sub.Origin = ptr("toto.com")
			client := &fakeClient{forms: map[string]*api.Form{f.ID: &f}, pages: []fakePage{{page: &api.SubmissionPage{Submissions: []api.Submission{tc.sub}}}}}
			got, err := runSubmissions(t, client, f.ID, SubmissionsOptions{Honeypot: true})
			if err != nil {
				t.Fatalf("Submissions() error = %v", err)
			}
			if want := "\n\n2026-11-26 00:00 JST  " + tc.word + "  toto.com から\n"; !strings.HasSuffix(got, want) {
				t.Errorf("Submissions() printed:\n%s\nwant it to end %q", got, want)
			}
		})
	}
}

// unknownNamesWant is the line `forms list <site>` ends with for count posts
// to site that named no form of it.
func unknownNamesWant(count int, site string) string {
	posts := "posts"
	if count == 1 {
		posts = "post"
	}
	return fmt.Sprintf("%d %s to %s in the last 14 days named no form of the site (/_kamakiri/forms/<name>). Check the action of your pages' forms.\n", count, posts, site)
}

// A site's listing ends with the line counting the posts that named no form
// of the site, after the table or after the line for a site with no forms,
// and only when there were any. The account's listing never carries it.
func TestListEndsWithTheUnknownNamesLine(t *testing.T) {
	loggedIn(t)
	contact := contractForms()[1]
	table := "" +
		"FORM              ID            TO             STATE                     STORED\n" +
		"toto.com/contact  f_7Hq2xK9pLm  info@toto.com  waiting for confirmation  3\n"
	const empty = "toto.com has no forms. A site gets forms from a _forms file at the root of its deploy.\n"
	unknown := func(total int) *api.FormRefused {
		return &api.FormRefused{Total: total, ByReason: map[string]int{"contact-us": total}}
	}
	labelled := &api.LabeledSite{ID: "site-a", Label: "toto.com"}
	hostile := &api.LabeledSite{ID: "site-a", Label: "toto\x1b[2J.com"}

	for _, tc := range []struct {
		name string
		site string
		list *api.FormList
		want string
	}{
		{
			name: "after the table",
			site: "toto.com",
			list: &api.FormList{Forms: []api.Form{contact}, Site: labelled, UnknownNames: unknown(12)},
			want: table + unknownNamesWant(12, "toto.com"),
		},
		{
			name: "one post, after the table",
			site: "toto.com",
			list: &api.FormList{Forms: []api.Form{contact}, Site: labelled, UnknownNames: unknown(1)},
			want: table + unknownNamesWant(1, "toto.com"),
		},
		{
			name: "after the line for a site with no forms",
			site: "toto.com",
			list: &api.FormList{Site: labelled, UnknownNames: unknown(3)},
			want: empty + unknownNamesWant(3, "toto.com"),
		},
		{
			name: "one post, after the line for a site with no forms",
			site: "toto.com",
			list: &api.FormList{Site: labelled, UnknownNames: unknown(1)},
			want: empty + unknownNamesWant(1, "toto.com"),
		},
		{
			name: "none in the last 14 days",
			site: "toto.com",
			list: &api.FormList{Forms: []api.Form{contact}, Site: labelled, UnknownNames: unknown(0)},
			want: table,
		},
		{
			name: "no count in the answer",
			site: "toto.com",
			list: &api.FormList{Forms: []api.Form{contact}, Site: labelled},
			want: table,
		},
		{
			name: "a site the answer does not label, after the table",
			site: "toto.com",
			list: &api.FormList{Forms: []api.Form{contact}, UnknownNames: unknown(2)},
			want: table + unknownNamesWant(2, "toto.com"),
		},
		{
			name: "a site the answer does not label",
			site: "toto.com",
			list: &api.FormList{UnknownNames: unknown(2)},
			want: empty + unknownNamesWant(2, "toto.com"),
		},
		{
			name: "a label to escape",
			site: "toto.com",
			list: &api.FormList{Site: hostile, UnknownNames: unknown(2)},
			want: `toto\x1B[2J.com has no forms. A site gets forms from a _forms file at the root of its deploy.` + "\n" +
				unknownNamesWant(2, `toto\x1B[2J.com`),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakeClient{lists: map[string]*api.FormList{"toto.com": tc.list}}
			var out bytes.Buffer
			if err := List(client, " ToTo.COM. ", &out); err != nil {
				t.Fatalf("List() error = %v", err)
			}
			if got := out.String(); got != tc.want {
				t.Errorf("List() printed:\n%s\nwant:\n%s", got, tc.want)
			}
			assertCalls(t, client, `ListForms "toto.com"`)
		})
	}

	t.Run("the account's empty listing", func(t *testing.T) {
		client := &fakeClient{lists: map[string]*api.FormList{"": {UnknownNames: unknown(4)}}}
		var out bytes.Buffer
		if err := List(client, "", &out); err != nil {
			t.Fatalf("List() error = %v", err)
		}
		if got, want := out.String(), i18n.T("forms.empty_account")+"\n"; got != want {
			t.Errorf("List() printed:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("the account's listing", func(t *testing.T) {
		client := &fakeClient{lists: map[string]*api.FormList{"": {Forms: []api.Form{contact}, UnknownNames: unknown(4)}}}
		var out bytes.Buffer
		if err := List(client, "", &out); err != nil {
			t.Fatalf("List() error = %v", err)
		}
		want := "" +
			"FORM              ID            TO             STATE                     STORED\n" +
			"toto.com/contact  f_7Hq2xK9pLm  info@toto.com  waiting for confirmation  3\n"
		if got := out.String(); got != want {
			t.Errorf("List() printed:\n%s\nwant:\n%s", got, want)
		}
	})
}

// testDeployKey is a deploy key's secret, as `kamakiri key create` prints it.
const testDeployKey = "kk_deploy_4Wq8ZtR2mN7xK1pL9sB3vC6yH0jD5fGa"

// deployKeyRuns are the two places a deploy key can come from: the
// credentials file and KAMAKIRI_API_KEY, over a file holding a login key.
var deployKeyRuns = map[string]func(t *testing.T){
	"from the credentials file": func(t *testing.T) {
		t.Helper()
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		if err := core.SaveCredentials(testDeployKey, ""); err != nil {
			t.Fatal(err)
		}
	},
	"from KAMAKIRI_API_KEY": func(t *testing.T) {
		t.Helper()
		loggedIn(t)
		t.Setenv(core.EnvAPIKey, testDeployKey)
	},
}

// A deploy key may list a site on its list; any other site is answered as one
// that matches nothing, and `forms` with no site gets the deploy-key refusal.
func TestListWithADeployKey(t *testing.T) {
	for how, useKey := range deployKeyRuns {
		t.Run(how, func(t *testing.T) {
			useKey(t)

			t.Run("a site off the key's list", func(t *testing.T) {
				client := &fakeClient{listErr: &api.ErrorResponse{Code: "site_not_found", Message: "No site.", Reference: "other.com"}}
				var out bytes.Buffer
				err := List(client, "Other.com", &out)
				const want = "no site of this account matches other.com. Name a site by its subdomain, one of its domains, or its site ID"
				if err == nil || err.Error() != want {
					t.Fatalf("List() error = %v, want %q", err, want)
				}
				if out.Len() != 0 {
					t.Errorf("List() printed %q, want nothing", out.String())
				}
				assertCalls(t, client, `ListForms "other.com"`)
			})

			t.Run("no site", func(t *testing.T) {
				client := &fakeClient{listErrs: map[string]error{"": deployKeyRefused()}}
				var out bytes.Buffer
				err := List(client, "", &out)
				if err == nil || err.Error() != deployKeyLine {
					t.Fatalf("List() error = %v, want %q", err, deployKeyLine)
				}
				if out.Len() != 0 {
					t.Errorf("List() printed %q, want nothing", out.String())
				}
				assertCalls(t, client, `ListForms ""`)
			})
		})
	}
}

// formCommands are the three commands that name one form, each run with what
// it printed and what it returned.
var formCommands = map[string]func(client *fakeClient, arg string, out *bytes.Buffer) error{
	"show": func(c *fakeClient, arg string, out *bytes.Buffer) error { return Show(c, arg, out) },
	"submissions": func(c *fakeClient, arg string, out *bytes.Buffer) error {
		return Submissions(c, arg, SubmissionsOptions{}, out)
	},
	"test": func(c *fakeClient, arg string, out *bytes.Buffer) error { return Test(c, arg, out) },
}

// deployKeyAccount is an account whose toto.com holds the contact form, as a
// server answers a deploy key bound to toto.com: the account-wide listing is
// refused, and any site but toto.com matches nothing.
func deployKeyAccount() *fakeClient {
	contact := contractForms()[1]
	return &fakeClient{
		lists: map[string]*api.FormList{"toto.com": {Forms: []api.Form{contact}, Site: &contact.Site}},
		listErrs: map[string]error{
			"":          deployKeyRefused(),
			"other.com": &api.ErrorResponse{Code: "site_not_found", Message: "No site.", Reference: "other.com"},
		},
		forms:   map[string]*api.Form{contact.ID: &contact},
		started: started(testURL),
	}
}

// With a deploy key, show, submissions and test are refused whatever form
// they name, before it is looked up: one request, the account-wide listing,
// whose refusal is the line printed.
func TestFormCommandsRefuseADeployKeyBeforeAnyLookup(t *testing.T) {
	for how, useKey := range deployKeyRuns {
		for command, run := range formCommands {
			for _, arg := range []string{"toto.com/contact", "toto.com/newsletter", "other.com/contact", "f_7Hq2xK9pLm", "f_0000000000"} {
				t.Run(how+"/"+command+"/"+arg, func(t *testing.T) {
					useKey(t)
					client := deployKeyAccount()
					var out bytes.Buffer
					err := run(client, arg, &out)
					if err == nil || err.Error() != deployKeyLine {
						t.Fatalf("error = %v, want %q", err, deployKeyLine)
					}
					if out.Len() != 0 {
						t.Errorf("printed %q, want nothing", out.String())
					}
					assertCalls(t, client, `ListForms ""`)
				})
			}
		}
	}
}

// Whatever refuses the account-wide listing is worded by MapError, as every
// command words it, never as a site or a form that matches nothing.
func TestADeployKeysListingFailureIsWordedAsItIs(t *testing.T) {
	deployKeyRuns["from the credentials file"](t)
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{
			name: "site_not_found",
			err:  &api.ErrorResponse{Code: "site_not_found", Message: "Site not found.", Reference: "toto.com"},
			want: `site not found. Run "kamakiri init"`,
		},
		{
			name: "form_not_found",
			err:  formNotFound(),
			want: "Form not found.",
		},
		{
			name: "a message to escape",
			err:  &api.ErrorResponse{Code: "something_new", Message: "No\x1b[2J site."},
			want: `No\x1B[2J site.`,
		},
	} {
		for _, arg := range []string{"toto.com/contact", "f_7Hq2xK9pLm"} {
			t.Run(tc.name+"/"+arg, func(t *testing.T) {
				client := deployKeyAccount()
				client.listErrs[""] = tc.err
				err := Show(client, arg, &bytes.Buffer{})
				if err == nil || err.Error() != tc.want {
					t.Fatalf("Show() error = %v, want %q", err, tc.want)
				}
				assertCalls(t, client, `ListForms ""`)
			})
		}
	}
}

// Should the account-wide listing be answered, the lookup follows as it does
// for a login key.
func TestADeployKeyWhoseListingIsAnsweredGoesOnToTheLookup(t *testing.T) {
	deployKeyRuns["from KAMAKIRI_API_KEY"](t)
	for _, tc := range []struct {
		arg   string
		calls []string
	}{
		{arg: "toto.com/contact", calls: []string{`ListForms ""`, `ListForms "toto.com"`}},
		{arg: "f_7Hq2xK9pLm", calls: []string{`ListForms ""`, "GetForm f_7Hq2xK9pLm"}},
	} {
		t.Run(tc.arg, func(t *testing.T) {
			client := deployKeyAccount()
			delete(client.listErrs, "")
			var out bytes.Buffer
			if err := Show(client, tc.arg, &out); err != nil {
				t.Fatalf("Show() error = %v", err)
			}
			if !strings.HasPrefix(out.String(), "Form:          toto.com/contact (f_7Hq2xK9pLm)\n") {
				t.Errorf("Show() printed:\n%s", out.String())
			}
			assertCalls(t, client, tc.calls...)
		})
	}
}

// An argument that names no form is refused as it is for a login key, with
// nothing sent, whatever the key.
func TestADeployKeysMalformedArgumentSendsNothing(t *testing.T) {
	notAForm := func(arg string) string {
		return arg + ` is not a form. Name a form by its address, such as toto.com/contact, or its ID, such as f_7Hq2xK9pLm; run "kamakiri forms" to see yours`
	}
	long := strings.Repeat("a", 254)
	for command, run := range formCommands {
		for _, tc := range []struct {
			arg  string
			want string
		}{
			{arg: "f_7Hq2xK9pL", want: "no form with ID f_7Hq2xK9pL in this account"},
			{arg: "contact", want: notAForm("contact")},
			{arg: "toto.com/Contact", want: notAForm("toto.com/Contact")},
			{arg: long + "/contact", want: "no site of this account matches " + long + ".kamakiri-pages.jp. Name a site by its subdomain, one of its domains, or its site ID"},
		} {
			t.Run(command+"/"+tc.arg[:min(len(tc.arg), 20)], func(t *testing.T) {
				deployKeyRuns["from the credentials file"](t)
				client := deployKeyAccount()
				var out bytes.Buffer
				err := run(client, tc.arg, &out)
				if err == nil || err.Error() != tc.want {
					t.Fatalf("error = %v, want %q", err, tc.want)
				}
				if out.Len() != 0 {
					t.Errorf("printed %q, want nothing", out.String())
				}
				assertCalls(t, client)
			})
		}
	}
}

// A login key's show sends its lookup alone: the site's listing for an
// address, the form for an ID, and nothing more.
func TestALoginKeysShowSendsOnlyItsLookup(t *testing.T) {
	for _, key := range []string{"kk_live_test", "kk_live_deploy0test"} {
		for _, tc := range []struct {
			arg   string
			calls []string
		}{
			{arg: "toto.com/contact", calls: []string{`ListForms "toto.com"`}},
			{arg: "f_7Hq2xK9pLm", calls: []string{"GetForm f_7Hq2xK9pLm"}},
		} {
			t.Run(key+"/"+tc.arg, func(t *testing.T) {
				loggedIn(t)
				if err := core.SaveCredentials(key, "test@example.com"); err != nil {
					t.Fatal(err)
				}
				client := deployKeyAccount()
				delete(client.listErrs, "")
				if err := Show(client, tc.arg, &bytes.Buffer{}); err != nil {
					t.Fatalf("Show() error = %v", err)
				}
				assertCalls(t, client, tc.calls...)
			})
		}
	}
}

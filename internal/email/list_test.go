package email

import (
	"bytes"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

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
// KAMAKIRI_API_KEY is cleared because it outranks the credentials file and
// decides whether the login address is shown: on a machine that exports it, a
// test expecting the address would find it withheld. There is no *testing.T
// here, hence os.Unsetenv rather than t.Setenv.
func TestMain(m *testing.M) {
	i18n.Load(testLang)
	os.Unsetenv(core.EnvAPIKey)
	os.Exit(m.Run())
}

// fakeClient answers ListEmails with a fixed list or error and records the
// address of each call.
type fakeClient struct {
	emails []api.Email
	err    error
	calls  []string
}

func (f *fakeClient) ListEmails(address string) ([]api.Email, error) {
	f.calls = append(f.calls, address)
	if f.err != nil {
		return nil, f.err
	}
	return f.emails, nil
}

func (f *fakeClient) RegisterEmail(string, bool) (*api.EmailRegistration, error) {
	return nil, errors.New("RegisterEmail is not part of a listing")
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

func ptr(s string) *string { return &s }

// now is the time every listing here is judged at.
var now = time.Date(2026, 11, 26, 3, 0, 0, 0, time.UTC)

func formsOf(labels ...string) []api.EmailForm {
	list := []api.EmailForm{}
	for i, label := range labels {
		list = append(list, api.EmailForm{ID: "f_000000000" + string(rune('a'+i)), Label: label})
	}
	return list
}

func loginAddress(address, state string, labels ...string) api.Email {
	return api.Email{Address: address, LoginAddress: true, State: state, Forms: formsOf(labels...)}
}

// registered is an address registered on the account whose last confirmation
// mail went out, with links that work until the time given.
func registered(address, state, linkExpiresAt string, labels ...string) api.Email {
	return api.Email{
		Address:      address,
		State:        state,
		RegisteredAt: ptr("2026-11-25T01:15:09Z"),
		Confirmation: &api.EmailConfirmation{
			LastSentAt:    ptr("2026-11-25T01:15:10Z"),
			LinkExpiresAt: ptr(linkExpiresAt),
		},
		Forms: formsOf(labels...),
	}
}

// used is a confirmed or declined address, whose links were used up.
func used(address, state string, labels ...string) api.Email {
	e := registered(address, state, "", labels...)
	e.Confirmation.LinkExpiresAt = nil
	return e
}

func list(t *testing.T, client *fakeClient) string {
	t.Helper()
	var out bytes.Buffer
	if err := List(client, &out, now); err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if !slices.Equal(client.calls, []string{""}) {
		t.Errorf("ListEmails calls = %q, want one for the whole account", client.calls)
	}
	return out.String()
}

func TestListRendersTheContractTableByteForByte(t *testing.T) {
	loggedIn(t)
	client := &fakeClient{emails: []api.Email{
		loginAddress("you@example.com", "login_address", "blog.example.jp/signup", "toto.com/newsletter"),
		used("info@example.org", "confirmed"),
		registered("info@toto.com", "waiting", "2026-12-02T01:15:09Z", "toto.com/contact"),
		used("old@toto.com", "declined"),
	}}

	want := "" +
		"ADDRESS           STATE                     USED BY\n" +
		"you@example.com   login address             blog.example.jp/signup, toto.com/newsletter\n" +
		"info@example.org  confirmed                 -\n" +
		"info@toto.com     waiting for confirmation  toto.com/contact\n" +
		"old@toto.com      declined                  -\n"
	if got := list(t, client); got != want {
		t.Errorf("List() printed:\n%s\nwant:\n%s", got, want)
	}
}

// Every state word in Japanese in one table, which also holds its columns in
// line with wide characters in them. The rows are not in address order, so the
// table shows they are printed in the order the API gave. The table has two
// login addresses, which the API never sends, so that one pass holds the
// bouncing login address too.
func TestListInJapaneseShowsEveryStateWordInLine(t *testing.T) {
	loggedIn(t)
	useLanguage(t, "ja")
	ops := registered("ops@toto.com", "bouncing", "2026-12-02T01:15:09Z", "toto.com/old-contact")
	client := &fakeClient{emails: []api.Email{
		loginAddress("you@example.com", "login_address", "blog.example.jp/signup", "toto.com/newsletter"),
		registered("zed@toto.com", "waiting", "2026-11-26T02:59:59Z", "toto.com/contact"),
		registered("info@toto.com", "waiting", "2026-12-02T01:15:09Z"),
		used("info@example.org", "confirmed"),
		used("old@toto.com", "declined"),
		ops,
		loginAddress("me@example.com", "bouncing"),
	}}

	want := "" +
		"アドレス          状態                        送信元フォーム\n" +
		"you@example.com   ログインアドレス            blog.example.jp/signup、toto.com/newsletter\n" +
		"zed@toto.com      確認待ち（リンク期限切れ）  toto.com/contact\n" +
		"info@toto.com     確認待ち                    -\n" +
		"info@example.org  確認済み                    -\n" +
		"old@toto.com      拒否済み                    -\n" +
		"ops@toto.com      不達                        toto.com/old-contact\n" +
		"me@example.com    不達（ログインアドレス）    -\n"
	if got := list(t, client); got != want {
		t.Errorf("List() printed:\n%s\nwant:\n%s", got, want)
	}
}

// The same states in English, the two composite words included.
func TestListStateWordsInEnglish(t *testing.T) {
	loggedIn(t)
	client := &fakeClient{emails: []api.Email{
		loginAddress("me@example.com", "bouncing"),
		registered("ops@toto.com", "bouncing", "2026-12-02T01:15:09Z"),
		registered("zed@toto.com", "waiting", "2026-11-20T00:00:00Z"),
	}}

	want := "" +
		"ADDRESS         STATE                                    USED BY\n" +
		"me@example.com  bouncing (login address)                 -\n" +
		"ops@toto.com    bouncing                                 -\n" +
		"zed@toto.com    waiting for confirmation (link expired)  -\n"
	if got := list(t, client); got != want {
		t.Errorf("List() printed:\n%s\nwant:\n%s", got, want)
	}
}

// The links of a waiting address have ended exactly when no mail is on its way
// and the time they work until is not after now: at now itself they have
// ended, and a second later they still work. A time that does not parse, a
// mail on its way, or no time at all gives the plain word.
func TestListMarksEndedLinksOnlyWhenTheyHaveEnded(t *testing.T) {
	const (
		ended = "" +
			"ADDRESS        STATE                                    USED BY\n" +
			"info@toto.com  waiting for confirmation (link expired)  -\n"
		waiting = "" +
			"ADDRESS        STATE                     USED BY\n" +
			"info@toto.com  waiting for confirmation  -\n"
	)
	for _, tc := range []struct {
		name         string
		confirmation *api.EmailConfirmation
		want         string
	}{
		{"ending at now", &api.EmailConfirmation{LinkExpiresAt: ptr("2026-11-26T03:00:00Z")}, ended},
		{"ending at now, written in another zone", &api.EmailConfirmation{LinkExpiresAt: ptr("2026-11-26T12:00:00+09:00")}, ended},
		{"ended a week ago", &api.EmailConfirmation{LastSentAt: ptr("2026-11-12T03:00:00Z"), LinkExpiresAt: ptr("2026-11-19T03:00:00Z")}, ended},
		{"ending a second after now", &api.EmailConfirmation{LinkExpiresAt: ptr("2026-11-26T03:00:01Z")}, waiting},
		{"ended, with a mail being sent", &api.EmailConfirmation{LinkExpiresAt: ptr("2026-11-19T03:00:00Z"), Pending: ptr("sending")}, waiting},
		{"ended, with a mail held for a deploy notice", &api.EmailConfirmation{LinkExpiresAt: ptr("2026-11-19T03:00:00Z"), Pending: ptr("after_notice")}, waiting},
		{"no time the links work until", &api.EmailConfirmation{Pending: ptr("sending")}, waiting},
		{"a time that does not parse", &api.EmailConfirmation{LinkExpiresAt: ptr("last week")}, waiting},
		{"no confirmation at all", nil, waiting},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loggedIn(t)
			client := &fakeClient{emails: []api.Email{{Address: "info@toto.com", State: "waiting", Confirmation: tc.confirmation, Forms: []api.EmailForm{}}}}
			if got := list(t, client); got != tc.want {
				t.Errorf("List() printed:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}

// Only a waiting address is marked: a confirmed, declined or bouncing one
// whose links have ended reads as its own word.
func TestListMarksEndedLinksOnlyForAWaitingAddress(t *testing.T) {
	loggedIn(t)
	client := &fakeClient{emails: []api.Email{
		registered("a@toto.com", "confirmed", "2026-11-19T03:00:00Z"),
		registered("b@toto.com", "declined", "2026-11-19T03:00:00Z"),
		registered("c@toto.com", "bouncing", "2026-11-19T03:00:00Z"),
	}}

	want := "" +
		"ADDRESS     STATE      USED BY\n" +
		"a@toto.com  confirmed  -\n" +
		"b@toto.com  declined   -\n" +
		"c@toto.com  bouncing   -\n"
	if got := list(t, client); got != want {
		t.Errorf("List() printed:\n%s\nwant:\n%s", got, want)
	}
}

// A waiting address whose mail is queued is marked as such, whether or not
// the answer says why; a bouncing address whose mail is queued gets no mark.
func TestListMarksAQueuedMail(t *testing.T) {
	loggedIn(t)
	queued := func(address, state string, why *api.EmailQueued) api.Email {
		return api.Email{Address: address, State: state, Forms: []api.EmailForm{},
			Confirmation: &api.EmailConfirmation{LastSentAt: ptr("2026-11-25T01:15:10Z"), Pending: ptr("queued"), Queued: why}}
	}
	why := &api.EmailQueued{Reason: "account_daily", NotBefore: "2026-11-26T15:00:00Z", Asked: true}
	pastLinks := queued("d@toto.com", "waiting", why)
	pastLinks.Confirmation.LinkExpiresAt = ptr("2026-11-19T02:59:00Z")
	client := &fakeClient{emails: []api.Email{
		queued("a@toto.com", "waiting", why),
		queued("b@toto.com", "waiting", nil),
		queued("c@toto.com", "bouncing", why),
		pastLinks,
	}}
	want := "" +
		"ADDRESS     STATE                                   USED BY\n" +
		"a@toto.com  waiting for confirmation (mail queued)  -\n" +
		"b@toto.com  waiting for confirmation (mail queued)  -\n" +
		"c@toto.com  bouncing                                -\n" +
		"d@toto.com  waiting for confirmation (mail queued)  -\n"
	if got := list(t, client); got != want {
		t.Errorf("List() printed:\n%s\nwant:\n%s", got, want)
	}

	useLanguage(t, "ja")
	wantJA := "" +
		"アドレス    状態                        送信元フォーム\n" +
		"a@toto.com  確認待ち（メール送信待ち）  -\n"
	client = &fakeClient{emails: []api.Email{queued("a@toto.com", "waiting", why)}}
	if got := list(t, client); got != wantJA {
		t.Errorf("List() in Japanese printed:\n%s\nwant:\n%s", got, wantJA)
	}
}

// With a key from KAMAKIRI_API_KEY the login address's row names it in words,
// and the address appears nowhere in the output.
func TestListWithAKeyFromTheEnvironmentWithholdsTheLoginAddress(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(core.EnvAPIKey, "kk_live_fromenv")
	client := &fakeClient{emails: []api.Email{
		loginAddress("you@example.com", "login_address", "toto.com/newsletter"),
		used("info@example.org", "confirmed", "toto.com/contact"),
	}}

	want := "" +
		"ADDRESS           STATE          USED BY\n" +
		"login address     login address  toto.com/newsletter\n" +
		"info@example.org  confirmed      toto.com/contact\n"
	got := list(t, client)
	if got != want {
		t.Errorf("List() printed:\n%s\nwant:\n%s", got, want)
	}
	if strings.Contains(got, "you@example.com") {
		t.Errorf("List() printed the login address:\n%s", got)
	}
}

func TestListWithAKeyFromTheEnvironmentWithholdsABouncingLoginAddress(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(core.EnvAPIKey, "kk_live_fromenv")
	client := &fakeClient{emails: []api.Email{
		loginAddress("you@example.com", "bouncing", "toto.com/newsletter"),
		used("info@example.org", "confirmed", "toto.com/contact"),
	}}

	want := "" +
		"ADDRESS           STATE                     USED BY\n" +
		"login address     bouncing (login address)  toto.com/newsletter\n" +
		"info@example.org  confirmed                 toto.com/contact\n"
	got := list(t, client)
	if got != want {
		t.Errorf("List() printed:\n%s\nwant:\n%s", got, want)
	}
	if strings.Contains(got, "you@example.com") {
		t.Errorf("List() printed the login address:\n%s", got)
	}
}

// Every address, label and state word the CLI does not know reaches the
// terminal under the display rule, and a state word it does not know is shown
// as sent rather than refused.
func TestListEscapesWhatTheServerSent(t *testing.T) {
	loggedIn(t)
	client := &fakeClient{emails: []api.Email{
		{Address: "ev\x1b[31mil@toto.com\n", State: "frozen‮", Forms: []api.EmailForm{
			{ID: "f_1", Label: "toto.com/con\x1b]0;x\x07tact"},
			{ID: "f_2", Label: "toto.com/b\r\nc"},
		}},
	}}

	want := "" +
		"ADDRESS                    STATE               USED BY\n" +
		`ev\x1B[31mil@toto.com\x0A  frozen\xE2\x80\xAE  toto.com/con\x1B]0;x\x07tact, toto.com/b\x0D\x0Ac` + "\n"
	if got := list(t, client); got != want {
		t.Errorf("List() printed:\n%s\nwant:\n%s", got, want)
	}
}

func TestListWithNoEntriesPrintsTheHeaderAlone(t *testing.T) {
	loggedIn(t)
	if got, want := list(t, &fakeClient{}), "ADDRESS  STATE  USED BY\n"; got != want {
		t.Errorf("List() printed %q, want %q", got, want)
	}
}

func TestListNeedsACredentialFirst(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	client := &fakeClient{}
	var out bytes.Buffer
	err := List(client, &out, now)
	const want = `not logged in. Run "kamakiri login", or set KAMAKIRI_API_KEY to an API key`
	if err == nil || err.Error() != want {
		t.Errorf("List() error = %v, want %q", err, want)
	}
	if len(client.calls) != 0 || out.Len() != 0 {
		t.Errorf("List() sent %q and printed %q, want nothing", client.calls, out.String())
	}
}

// A failed read is worded by the forms commands' rule: a deploy key gets the
// deploy-key line, a server's own message and any other error are held to the
// display rule, and nothing is printed.
func TestListErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{
			name: "a deploy key",
			err: &api.ErrorResponse{
				Code:    "deploy_key_refused",
				Message: "This is a deploy key.",
				Key:     &api.KeyInfo{ID: "c3e94b70-1a2d-4e5f-b6c7-8d9e0f1a2b3c", Name: "github-ci"},
				Sites:   []api.LabeledSite{{ID: "site-a", Label: "toto.com"}},
			},
			want: `this is a deploy key ("github-ci"): it can deploy to toto.com and nothing else. Use a login key for this command`,
		},
		{
			name: "a refusal with a message to escape",
			err:  &api.ErrorResponse{Code: "something_new", Message: "bad\x1b[2J\nline"},
			want: `bad\x1B[2J\x0Aline`,
		},
		{
			name: "an error that is not a refusal",
			err:  errors.New("parse response: json: cannot unmarshal into emails.\x1b[2J"),
			want: `parse response: json: cannot unmarshal into emails.\x1B[2J`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loggedIn(t)
			client := &fakeClient{err: tc.err}
			var out bytes.Buffer
			err := List(client, &out, now)
			if err == nil || err.Error() != tc.want {
				t.Errorf("List() error = %v, want %q", err, tc.want)
			}
			if out.Len() != 0 {
				t.Errorf("List() printed %q, want nothing", out.String())
			}
		})
	}
}

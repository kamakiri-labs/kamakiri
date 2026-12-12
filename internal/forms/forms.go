// Package forms implements the `kamakiri forms` commands, which read the forms
// of the account the run's key belongs to: list them, show one, and print what
// one has stored. They are account-scoped: no linked site is needed, so they
// run from any directory. A deploy key may list a site on its list; every
// other forms command needs a login key, and refuses a deploy key before the
// form it names is looked up. The package also prints the Forms block that
// `kamakiri deploy` and `kamakiri rollback` show after their wait (block.go),
// and the one the `kamakiri status` page ends with (statusblock.go).
//
// Everything a form or a submission carries that came from a `_forms` file or
// a visitor's post is untrusted text, and so is every argument echoed back.
// None of it reaches the terminal raw: a field's value goes through Lines,
// and every other string, whether from the server or from the command line,
// goes through OneLine.
package forms

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kamakiri-labs/kamakiri/internal/api"
	"github.com/kamakiri-labs/kamakiri/internal/core"
	"github.com/kamakiri-labs/kamakiri/internal/i18n"
)

// APIClient is the API surface the forms commands need.
type APIClient interface {
	ListForms(site string) (*api.FormList, error)
	GetForm(id string) (*api.Form, error)
	ListSubmissions(id, before string, limit int, honeypot bool) (*api.SubmissionPage, error)
	StartFormTest(id string) (*api.StartedFormTest, error)
	GetFormTest(id, testID string) (*api.FormTest, error)
}

// columnGap separates two cells of a line. The tables are laid out by hand
// rather than through text/tabwriter, which measures a cell in runes: a
// Japanese header or state word would be read as half the columns a terminal
// gives it, and every column after it would be pushed out of line.
const columnGap = "  "

// dailyMailLimit is how many mails a form sends a day before the rest are held
// for the next day's digest. The API does not return it, so `forms show`
// states it from here.
const dailyMailLimit = 50

// The page sizes of `forms submissions`: one page without --all, and with it
// the largest the API serves, so a form holding thousands of submissions takes
// as few requests as it can.
const (
	pageSize    = 20
	allPageSize = 100
)

// The markers that set a visitor's text apart from the CLI's own lines, laid
// out as the submission's mail lays them out. They are the same in every
// language, as they are in the mail.
const (
	fieldLabel  = "  field: "
	valueMarker = "  > "
)

var jst = time.FixedZone("JST", 9*60*60)

// JST returns the zone every time the forms and email commands show is in,
// whatever the machine's own zone: the forms' days and limits are counted in
// JST. The zone itself is unexported so no other package can replace it.
func JST() *time.Location { return jst }

// maxSiteBytes is the longest site the server looks up, in bytes, the longest
// host name. A longer one is refused here with the line for a site that
// matches nothing, since the server would refuse it without a lookup.
const maxSiteBytes = 253

// List implements `kamakiri forms [list [<site>]]`: every form of the account,
// or of the one site named, in the server's order. An empty site lists the
// account; the caller refuses a site given on the command line that
// normalises to empty before calling, since that names nothing. The listing of
// one site ends, when any post of the last 14 days named no form of the site,
// with the line counting them.
//
// A deploy key may list a site on its list. The server matches the site
// against the key's sites only and refuses the account-wide listing, so any
// other site gets the line for a site that matches nothing, and no site gets
// the deploy-key refusal.
func List(client APIClient, site string, out io.Writer) error {
	if err := core.RequireCredentials(); err != nil {
		return err
	}
	site = NormalizeSite(site)
	if site != "" {
		if err := checkSite(site); err != nil {
			return err
		}
	}

	list, err := client.ListForms(site)
	if err != nil {
		if site != "" {
			return siteError(err, site)
		}
		return MapError(err)
	}

	if len(list.Forms) == 0 {
		if site == "" {
			fmt.Fprintln(out, i18n.T("forms.empty_account"))
			return nil
		}
		label := site
		if list.Site != nil && list.Site.Label != "" {
			label = list.Site.Label
		}
		fmt.Fprintln(out, i18n.Tf("forms.empty_site", OneLine(label)))
		printUnknownNames(out, list, site)
		return nil
	}

	rows := [][]string{{
		i18n.T("forms.header_form"),
		i18n.T("forms.header_id"),
		i18n.T("forms.header_to"),
		i18n.T("forms.header_state"),
		i18n.T("forms.header_stored"),
	}}
	for _, form := range list.Forms {
		rows = append(rows, []string{
			OneLine(form.Label),
			OneLine(form.ID),
			destination(form.To),
			formStateWord(form.State),
			strconv.Itoa(form.Stored.Total),
		})
	}

	// Each column is as wide as its widest cell, the header included. The last
	// column is never padded, so no line ends in whitespace.
	last := len(rows[0]) - 1
	widths := make([]int, last)
	for _, row := range rows {
		for i := range widths {
			widths[i] = max(widths[i], i18n.Width(row[i]))
		}
	}
	for _, row := range rows {
		cells := make([]string, len(row))
		for i := range widths {
			cells[i] = i18n.Pad(row[i], widths[i])
		}
		cells[last] = row[last]
		fmt.Fprintln(out, strings.Join(cells, columnGap))
	}
	if site != "" {
		printUnknownNames(out, list, site)
	}
	return nil
}

// printUnknownNames prints the line a site's listing ends with when any post
// named no form of the site, naming the site by the answer's label, or by the
// normalised site when the answer carries none.
func printUnknownNames(out io.Writer, list *api.FormList, site string) {
	if line, ok := unknownNamesLine(list, site); ok {
		fmt.Fprintln(out, line)
	}
}

// Show implements `kamakiri forms show <form>`: one form in full, the posts it
// refused in the last 14 days included.
func Show(client APIClient, arg string, out io.Writer) error {
	deployKey, err := requireCredentials()
	if err != nil {
		return err
	}
	form, _, err := resolve(client, arg, deployKey)
	if err != nil {
		return err
	}

	type row struct{ label, value string }
	rows := []row{{i18n.T("forms.show_label_form"), OneLine(form.Label) + " (" + OneLine(form.ID) + ")"}}
	if form.Declared {
		rows = append(rows,
			row{i18n.T("forms.show_label_action"), OneLine(form.Path) + ` (method="post")`},
			row{i18n.T("forms.show_label_accepts_from"), acceptsFrom(form.Hosts)})
	}
	successPath := i18n.T("forms.success_path_none")
	if form.SuccessPath != nil {
		successPath = OneLine(*form.SuccessPath)
	}
	rows = append(rows,
		row{i18n.T("forms.show_label_to"), destination(form.To)},
		row{i18n.T("forms.show_label_state"), formStateWord(form.State)},
		row{i18n.T("forms.show_label_success_path"), successPath},
		row{i18n.T("forms.show_label_stored"), stored(form.Stored)},
		row{i18n.T("forms.show_label_mailed_today"), i18n.Tf("forms.mailed_today", form.MailedToday, dailyMailLimit)})

	width := 0
	for _, r := range rows {
		width = max(width, i18n.Width(r.label))
	}
	for _, r := range rows {
		fmt.Fprintln(out, i18n.Pad(r.label, width)+columnGap+r.value)
	}

	var notes []string
	if line, ok := stateLine(*form); ok {
		notes = append(notes, line)
	}
	if form.Stored.WaitingForNotice > 0 {
		notes = append(notes, i18n.T("forms.deploy_notice_line"))
	}
	if len(notes) > 0 {
		fmt.Fprintln(out)
		for _, note := range notes {
			fmt.Fprintln(out, note)
		}
	}

	fmt.Fprintln(out)
	printRefused(out, form.Refused.ByReason)
	return nil
}

// destination is a form's destination as the commands show it: the address,
// or the words for the account's login address, which the API never names.
func destination(to api.FormTo) string {
	if to.LoginAddress {
		return i18n.T("forms.login_address")
	}
	return OneLine(to.Address)
}

func acceptsFrom(hosts []string) string {
	if len(hosts) == 0 {
		return i18n.T("forms.no_host_serving")
	}
	shown := make([]string, len(hosts))
	for i, host := range hosts {
		shown[i] = OneLine(host)
	}
	return strings.Join(shown, i18n.T("common.list_separator"))
}

// stored is the Stored row: the stored submissions, the count in each mail
// state other than mailed that holds any, and the honeypot hits. The waiting
// ones that wait for a deploy's account notice are counted apart from the
// other waiting ones.
func stored(s api.FormStored) string {
	text := i18n.Tf("forms.stored_submissions_many", s.Total)
	if s.Total == 1 {
		text = i18n.Tf("forms.stored_submissions_one", s.Total)
	}

	var states []string
	for _, count := range []struct {
		n    int
		word string
	}{
		{s.ByMailState.Waiting - s.WaitingForNotice, i18n.T("forms.mail_state_waiting")},
		{s.WaitingForNotice, i18n.T("forms.mail_state_waiting_deploy_notice")},
		{s.ByMailState.Retrying, i18n.T("forms.mail_state_retrying")},
		{s.ByMailState.Failed, i18n.T("forms.mail_state_failed")},
		{s.ByMailState.Held, i18n.T("forms.mail_state_held")},
	} {
		if count.n > 0 {
			states = append(states, i18n.Tf("forms.mail_state_count", count.n, count.word))
		}
	}
	if len(states) > 0 {
		text = i18n.Tf("forms.stored_mail_states", text, strings.Join(states, i18n.T("common.list_separator")))
	}

	if s.Honeypot == 1 {
		return i18n.Tf("forms.stored_honeypot_one", text, s.Honeypot)
	}
	return i18n.Tf("forms.stored_honeypot_many", text, s.Honeypot)
}

// printRefused prints the refused posts of the last 14 days, one row per rule
// that refused any, most first. A tie keeps the order a post meets the rules
// in, and a rule this CLI does not know comes after the known ones of its
// count, by key, shown as the server sent it.
func printRefused(out io.Writer, byReason map[string]int) {
	type refused struct {
		word  string
		count int
		rank  int
		key   string
	}
	var rows []refused
	for key, count := range byReason {
		if count == 0 {
			continue
		}
		word, known := refusalWord(key)
		rank := slices.Index(refusalRules, key)
		if !known {
			word, rank = OneLine(key), len(refusalRules)
		}
		rows = append(rows, refused{word, count, rank, key})
	}
	if len(rows) == 0 {
		fmt.Fprintln(out, i18n.T("forms.refused_none"))
		return
	}
	slices.SortFunc(rows, func(a, b refused) int {
		if c := cmp.Compare(b.count, a.count); c != 0 {
			return c
		}
		if c := cmp.Compare(a.rank, b.rank); c != 0 {
			return c
		}
		return strings.Compare(a.key, b.key)
	})

	width := 0
	for _, r := range rows {
		width = max(width, i18n.Width(r.word))
	}
	fmt.Fprintln(out, i18n.T("forms.refused_heading"))
	for _, r := range rows {
		fmt.Fprintln(out, columnGap+i18n.Pad(r.word, width)+columnGap+strconv.Itoa(r.count))
	}
}

// SubmissionsOptions is what the command line says about a `forms submissions`
// run: All shows every stored submission rather than the newest page, and
// Honeypot includes the honeypot hits, which are left out otherwise.
type SubmissionsOptions struct {
	All      bool
	Honeypot bool
}

// Submissions implements `kamakiri forms submissions <form>`: what the form has
// stored, newest first, each submission with its mail state and its fields as
// the visitor posted them.
//
// With All the pages are printed as each arrives, so a form holding thousands
// of submissions is never held in memory whole. The walk ends at the page with
// no next cursor, and also at an empty page or at a cursor already sent in this
// walk (the first request sends none, so an empty cursor counts as sent), any
// of which would otherwise go on for as long as the server answers. A page
// read that fails ends the command with its error, after what was already
// printed.
func Submissions(client APIClient, arg string, opts SubmissionsOptions, out io.Writer) error {
	deployKey, err := requireCredentials()
	if err != nil {
		return err
	}
	form, named, err := resolve(client, arg, deployKey)
	if err != nil {
		return err
	}

	limit := pageSize
	if opts.All {
		limit = allPageSize
	}
	page, err := client.ListSubmissions(form.ID, "", limit, opts.Honeypot)
	if err != nil {
		return named.readError(err)
	}

	label := OneLine(form.Label)
	switch {
	case len(page.Submissions) == 0:
		fmt.Fprintln(out, i18n.Tf("forms.submissions_empty", label))
	case opts.Honeypot:
		total, hits := form.Stored.Total, form.Stored.Honeypot
		switch {
		case total == 1 && hits == 1:
			fmt.Fprintln(out, i18n.Tf("forms.submissions_header_one_hit_one", label, total, hits))
		case total == 1:
			fmt.Fprintln(out, i18n.Tf("forms.submissions_header_one_hits_many", label, total, hits))
		case hits == 1:
			fmt.Fprintln(out, i18n.Tf("forms.submissions_header_many_hit_one", label, total, hits))
		default:
			fmt.Fprintln(out, i18n.Tf("forms.submissions_header_many_hits_many", label, total, hits))
		}
	case form.Stored.Total == 1:
		fmt.Fprintln(out, i18n.Tf("forms.submissions_header_one", label, form.Stored.Total))
	default:
		fmt.Fprintln(out, i18n.Tf("forms.submissions_header_many", label, form.Stored.Total))
	}

	firstNext := page.Next
	shown := 0
	sent := map[string]bool{"": true}
	for {
		for _, submission := range page.Submissions {
			printSubmission(out, submission)
		}
		shown += len(page.Submissions)
		if !opts.All || page.Next == nil || len(page.Submissions) == 0 || sent[*page.Next] {
			break
		}
		cursor := *page.Next
		sent[cursor] = true
		if page, err = client.ListSubmissions(form.ID, cursor, limit, opts.Honeypot); err != nil {
			return named.readError(err)
		}
	}

	var closing []string
	if !opts.All && firstNext != nil {
		left := form.Stored.Total - shown
		if opts.Honeypot {
			left += form.Stored.Honeypot
		}
		switch {
		case left == 1:
			closing = append(closing, i18n.Tf("forms.older_not_shown_one", left))
		case left > 1:
			closing = append(closing, i18n.Tf("forms.older_not_shown_many", left))
		}
	}
	if !opts.Honeypot {
		switch {
		case form.Stored.Honeypot == 1:
			closing = append(closing, i18n.Tf("forms.honeypot_not_shown_one", form.Stored.Honeypot))
		case form.Stored.Honeypot > 1:
			closing = append(closing, i18n.Tf("forms.honeypot_not_shown_many", form.Stored.Honeypot))
		}
	}
	if len(closing) > 0 {
		fmt.Fprintln(out)
		for _, line := range closing {
			fmt.Fprintln(out, line)
		}
	}
	return nil
}

// printSubmission prints one submission: a blank line, the line holding when
// it arrived, its mail state, its origin and its flags, then its fields in the
// order they were posted. A visitor's text appears only after the field label
// or the value marker, never at the start of a line, where the CLI's own lines
// start.
func printSubmission(out io.Writer, s api.Submission) {
	parts := []string{i18n.T("forms.no_origin")}
	if s.Origin != nil {
		parts[0] = i18n.Tf("forms.from_origin", OneLine(*s.Origin))
	}
	for _, flag := range s.Flags {
		switch flag {
		case "no_origin":
		case "honeypot":
			parts = append(parts, i18n.T("forms.flag_honeypot"))
		case "test":
			parts = append(parts, i18n.T("forms.flag_test"))
		default:
			parts = append(parts, OneLine(flag))
		}
	}

	fmt.Fprintln(out)
	fmt.Fprintln(out, receivedAt(s.ReceivedAt)+columnGap+mailStateWord(s.MailState, s.WaitingFor)+columnGap+
		strings.Join(parts, i18n.T("common.list_separator")))
	for _, field := range s.Fields {
		fmt.Fprintln(out, fieldLabel+OneLine(field.Name))
		for _, line := range Lines(field.Value) {
			fmt.Fprintln(out, valueMarker+line)
		}
	}
}

// receivedAt is when a submission arrived, in JST to the minute. A value that
// does not parse is shown as the server sent it rather than replaced with a
// made-up time.
func receivedAt(iso string) string {
	t, err := time.Parse(time.RFC3339, iso)
	if err != nil {
		return OneLine(iso)
	}
	return t.In(jst).Format("2006-01-02 15:04 MST")
}

// NormalizeSite is a site as the server normalises a site reference before
// looking it up: trimmed, lower-cased and stripped of trailing dots. A site
// that is not valid UTF-8 has only its ASCII letters lowered, since
// strings.ToLower would replace each invalid byte with U+FFFD, and the line
// that refuses the site would then not show what was typed.
func NormalizeSite(site string) string {
	site = strings.TrimSpace(site)
	if utf8.ValidString(site) {
		site = strings.ToLower(site)
	} else {
		lowered := []byte(site)
		for i, c := range lowered {
			if 'A' <= c && c <= 'Z' {
				lowered[i] = c + 'a' - 'A'
			}
		}
		site = string(lowered)
	}
	return strings.TrimRight(site, ".")
}

// checkSite refuses a normalised site that is longer than a host name, not
// valid UTF-8, or holding a NUL byte, three of the cases the server refuses
// without looking the site up. It gets the line for a site that matches
// nothing, and nothing is sent. A site holding any other control character is
// left to the server, whose refusal siteError words as the same line.
func checkSite(site string) error {
	if len(site) > maxSiteBytes || !utf8.ValidString(site) || strings.ContainsRune(site, 0) {
		return noSite(echoSite(site))
	}
	return nil
}

// echoSite is a normalised site as the lines that say it matches nothing name
// it: with the Pages domain appended when it holds no dot, as the server
// echoes a reference, so a bare subdomain label reads as the host it names.
func echoSite(site string) string {
	if strings.Contains(site, ".") {
		return site
	}
	return site + "." + api.PagesDomain
}

func noSite(reference string) error {
	return errors.New(i18n.Tf("forms.err_no_site", OneLine(reference)))
}

// siteError words a refused read of a site's forms. A site the server cannot
// take, or one that names no active site of the account, gets the line for a
// site that matches nothing, echoing the site as the server normalised it when
// it says, and never the server's message. Another account's site gets the
// same answer as one that does not exist.
func siteError(err error, site string) error {
	var apiErr *api.ErrorResponse
	if errors.As(err, &apiErr) {
		switch apiErr.Code {
		case "site_not_found":
			if apiErr.Reference != "" {
				return noSite(apiErr.Reference)
			}
			return noSite(echoSite(site))
		case "invalid_request":
			return noSite(echoSite(site))
		}
	}
	return MapError(err)
}

// MapError is the display rule for the failures of the forms and email
// commands. It words a refusal as every command does, with the server's own
// message, which api.MapError may print as sent, held to the display rule
// first. Any other error is held to the rule whole, since Go writes bytes of
// the answer into some of them as sent: a JSON type error names the by_reason
// key it failed on. api.ErrUpgradeRequired comes back as a plain error of the
// same text, so a caller that tells the version refusal apart tests for it
// before mapping.
func MapError(err error) error {
	var apiErr *api.ErrorResponse
	if errors.As(err, &apiErr) {
		escaped := *apiErr
		escaped.Message = OneLine(apiErr.Message)
		return api.MapError(&escaped)
	}
	return errors.New(OneLine(err.Error()))
}

// deployKeyPrefix starts the secret of every deploy key, and of no login key.
const deployKeyPrefix = "kk_deploy_"

// requireCredentials returns the errors core.RequireCredentials returns, the
// load's own error as it is and the not-logged-in line when no key is in hand,
// and otherwise whether the key in hand is a deploy key. The kind is read from
// the key's prefix, so no request is spent asking the server.
func requireCredentials() (deployKey bool, err error) {
	creds, err := core.LoadCredentials()
	if err != nil {
		return false, err
	}
	if creds == nil {
		return false, errors.New(i18n.T("common.err_not_logged_in"))
	}
	return strings.HasPrefix(creds.APIKey, deployKeyPrefix), nil
}

// refuseDeployKey makes the request that has the server refuse a deploy key
// for a command that names one form: the account-wide listing, which no
// deploy key may read. A form is looked up only afterwards, since the lookup
// would answer a name the key's site lacks, or a site off the key's list, with
// a line of its own where the refusal belongs. The refusal is worded by
// MapError, whatever the argument named. Should the listing be answered, the
// command goes on as it does for a login key.
func refuseDeployKey(client APIClient) error {
	if _, err := client.ListForms(""); err != nil {
		return MapError(err)
	}
	return nil
}

// naming records how a `<form>` argument named its form, by its ID or by its
// address, so that a form found missing on any read is worded the way the
// user named it.
type naming struct {
	id   string
	site string
	name string
}

// notFound is the line for a form the account does not have, named as it was
// named.
func (n naming) notFound() error {
	if n.id != "" {
		return errors.New(i18n.Tf("forms.err_no_form_id", OneLine(n.id)))
	}
	return errors.New(i18n.Tf("forms.err_no_form_named", OneLine(n.site), OneLine(n.name)))
}

// readError words a failed read of a form already resolved: form_not_found,
// a form gone since it was named, gets the line for a form the account does
// not have, never the server's message. Anything else is worded as every
// command words it, a deploy key's refusal included.
func (n naming) readError(err error) error {
	var apiErr *api.ErrorResponse
	if errors.As(err, &apiErr) && apiErr.Code == "form_not_found" {
		return n.notFound()
	}
	return MapError(err)
}

// resolve finds the form a `<form>` argument names, and reports how it was
// named. An argument starting with `f_` is an ID, read directly. Any other is
// an address, `<site>/<name>`, resolved by listing the site's forms and taking
// the one with that name, so it names exactly the forms `forms list <site>`
// shows. An argument that cannot be either is refused before anything is sent,
// whatever the key. With a deploy key, once the argument's shape is accepted,
// refuseDeployKey's request is made before the lookup, so a login key's run
// sends exactly its lookup and a deploy key's run one request.
func resolve(client APIClient, arg string, deployKey bool) (*api.Form, naming, error) {
	if strings.HasPrefix(arg, "f_") {
		named := naming{id: arg}
		if !isFormID(arg) {
			return nil, named, named.notFound()
		}
		if deployKey {
			if err := refuseDeployKey(client); err != nil {
				return nil, named, err
			}
		}
		form, err := client.GetForm(arg)
		if err != nil {
			return nil, named, named.readError(err)
		}
		return form, named, nil
	}

	site, name, ok := strings.Cut(arg, "/")
	site = NormalizeSite(site)
	if !ok || strings.Contains(name, "/") || !isFormName(name) || site == "" {
		return nil, naming{}, errors.New(i18n.Tf("forms.err_not_a_form", OneLine(arg)))
	}
	named := naming{site: site, name: name}
	if err := checkSite(site); err != nil {
		return nil, named, err
	}
	if deployKey {
		if err := refuseDeployKey(client); err != nil {
			return nil, named, err
		}
	}
	list, err := client.ListForms(site)
	if err != nil {
		return nil, named, siteError(err, site)
	}
	for i := range list.Forms {
		if list.Forms[i].Name == name {
			return &list.Forms[i], named, nil
		}
	}
	return nil, named, named.notFound()
}

// isFormID reports whether id is shaped as a form ID: `f_` and ten characters
// of [0-9A-Za-z]. Anything else names no form, so it is refused before it is
// put in a request path.
func isFormID(id string) bool {
	if len(id) != 12 || !strings.HasPrefix(id, "f_") {
		return false
	}
	for i := 2; i < len(id); i++ {
		if !isAlnum(id[i]) {
			return false
		}
	}
	return true
}

func isAlnum(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z'
}

// isFormName reports whether name follows the rule a `_forms` file holds a
// form's name to: 1 to 32 characters of lower-case letters, digits and
// hyphens.
func isFormName(name string) bool {
	if len(name) == 0 || len(name) > 32 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !('a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

package forms

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/kamakiri-labs/kamakiri/internal/api"
	"github.com/kamakiri-labs/kamakiri/internal/freshness"
	"github.com/kamakiri-labs/kamakiri/internal/i18n"
)

const (
	blockSiteID    = "k3m9x2p7q4r8s1t6"
	blockDeployID  = "20261125-101502-217"
	blockAttemptID = 9007199254740993
	otherDeployID  = "20261125-113000-004"
)

// fakeBlockClient answers the Forms block's two reads from fixed values and
// records each call.
type fakeBlockClient struct {
	list       *api.FormList
	listErr    error
	deploys    []api.Deploy
	deploysErr error

	siteForms   []siteFormsRead
	listDeploys []string
}

type siteFormsRead struct {
	siteID string
	change int64
}

func (c *fakeBlockClient) SiteForms(siteID string, change int64) (*api.FormList, error) {
	c.siteForms = append(c.siteForms, siteFormsRead{siteID, change})
	return c.list, c.listErr
}

func (c *fakeBlockClient) ListDeploys(siteID string) ([]api.Deploy, error) {
	c.listDeploys = append(c.listDeploys, siteID)
	return c.deploys, c.deploysErr
}

// liveIs is a deploy list, newest first, whose live deploy is id.
func liveIs(id string) []api.Deploy {
	return []api.Deploy{
		{ID: "20261125-120000-000", Status: ""},
		{ID: id, Status: "live"},
		{ID: "20261124-090000-000", Status: ""},
	}
}

// printBlock runs PrintBlock for the deploy blockDeployID and its sync attempt
// and returns what it wrote to each writer. Whatever the case, no line of
// either may end in whitespace.
func printBlock(t *testing.T, client *fakeBlockClient, kind BlockKind) (string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	result := &api.DeployResult{URL: "https://toto.com", DeployID: blockDeployID, SyncAttemptID: blockAttemptID}
	PrintBlock(client, blockSiteID, result, kind, &out, &errOut)
	for _, written := range []string{out.String(), errOut.String()} {
		for _, line := range strings.Split(written, "\n") {
			if strings.TrimRight(line, " \t") != line {
				t.Errorf("line %q ends in whitespace", line)
			}
		}
	}
	return out.String(), errOut.String()
}

// assertOutputs compares both writers whole.
func assertOutputs(t *testing.T, out, errOut, wantOut, wantErrOut string) {
	t.Helper()
	if out != wantOut {
		t.Errorf("out =\n%s\nwant:\n%s\n(quoted: %q)", out, wantOut, out)
	}
	if errOut != wantErrOut {
		t.Errorf("errOut = %q, want %q", errOut, wantErrOut)
	}
}

func toAddress(address string) *api.ChangeDestination {
	return &api.ChangeDestination{Address: address}
}

func toLogin() *api.ChangeDestination {
	return &api.ChangeDestination{LoginAddress: true}
}

// listed is a form as the listing holds it, with its state and destination.
func listed(id, label, state string, to api.FormTo) api.Form {
	return api.Form{ID: id, Label: label, State: state, To: to, Declared: true,
		Site: api.LabeledSite{ID: blockSiteID, Label: "toto.com"}}
}

func listedTo(address, state string) api.FormTo {
	return api.FormTo{Address: address, State: state}
}

var listedLogin = api.FormTo{LoginAddress: true, State: "login_address"}

// contractExample is a site and a change that exercise every part of the
// block: a deploy that added toto.com/contact, mailing info@toto.com, whose
// confirmation mail was sent; moved toto.com/newsletter from info@old.example
// to the login address; stopped declaring toto.com/old-contact; and whose
// account notice went out.
func contractExample() *api.FormList {
	return &api.FormList{
		Forms: []api.Form{
			listed("f_7Hq2xK9pLm", "toto.com/contact", "waiting", listedTo("info@toto.com", "waiting")),
			listed("f_3Wd8nB5kQs", "toto.com/newsletter", "ready", listedLogin),
		},
		Site: &api.LabeledSite{ID: blockSiteID, Label: "toto.com"},
		Change: &api.FormsChange{
			Kind:      "deploy",
			DeployID:  blockDeployID,
			AppliedAt: "2026-11-25T01:15:09Z",
			Declared: []api.DeclaredForm{
				{ID: "f_3Wd8nB5kQs", Label: "toto.com/newsletter", To: toLogin()},
				{ID: "f_7Hq2xK9pLm", Label: "toto.com/contact", To: toAddress("info@toto.com")},
			},
			Added:            []api.ChangedForm{{ID: "f_7Hq2xK9pLm", Label: "toto.com/contact"}},
			NoLongerDeclared: []api.ChangedForm{{ID: "f_9Pm4wQ2zRt", Label: "toto.com/old-contact"}},
			DestinationChanged: []api.DestinationChange{{
				Form: api.ChangedForm{ID: "f_3Wd8nB5kQs", Label: "toto.com/newsletter"},
				From: toAddress("info@old.example"),
				To:   toLogin(),
			}},
			Confirmations: []api.ChangeConfirmation{{Address: "info@toto.com", Status: "sent"}},
			Notice:        ptr("sent"),
		},
	}
}

// contractFullBlock is the full block contractExample prints, with the gap
// after the destination column of the layout `forms list` uses.
const contractFullBlock = "Forms:\n" +
	"  toto.com/contact     info@toto.com  waiting for confirmation  (new)\n" +
	"    We sent a confirmation link to info@toto.com, from Kamakiri.\n" +
	"    If it does not arrive, ask the owner of info@toto.com to look in spam.\n" +
	"    Posts are stored meanwhile, and mailed once it confirms. Run `kamakiri email register info@toto.com` to follow it.\n" +
	"  toto.com/newsletter  login address  ready\n" +
	"    Mailed info@old.example until this deploy.\n" +
	"! toto.com/old-contact is no longer declared by this deploy; posts to it are refused.\n" +
	"  If you did not remove it, check that your build copies _forms into the output.\n" +
	"A notice listing these changes has been sent to your login address.\n"

const overtakenLine = "Another deploy or rollback has gone live on toto.com since; run `kamakiri status` to see its forms now.\n"

// contractReducedBlock is the reduced block contractExample prints when
// another deploy is live, under the same layout.
const contractReducedBlock = "Forms:\n" +
	"  toto.com/contact     info@toto.com  (new)\n" +
	"  toto.com/newsletter  login address\n" +
	"! toto.com/old-contact is no longer declared by this deploy; posts to it are refused.\n" +
	"  If you did not remove it, check that your build copies _forms into the output.\n" +
	"A notice listing these changes has been sent to your login address.\n" +
	overtakenLine

func TestPrintBlockPrintsTheContractsExamples(t *testing.T) {
	t.Run("this deploy is live", func(t *testing.T) {
		client := &fakeBlockClient{list: contractExample(), deploys: liveIs(blockDeployID)}
		out, errOut := printBlock(t, client, DeployBlock)
		assertOutputs(t, out, errOut, contractFullBlock, "")
	})
	t.Run("another deploy has gone live since", func(t *testing.T) {
		client := &fakeBlockClient{list: contractExample(), deploys: liveIs(otherDeployID)}
		out, errOut := printBlock(t, client, DeployBlock)
		assertOutputs(t, out, errOut, contractReducedBlock, "")
	})
}

// SiteForms is asked for the site and the sync attempt of the result given,
// and the deploy list for the same site.
func TestPrintBlockReadsTheSiteAndTheDeploysSyncAttempt(t *testing.T) {
	client := &fakeBlockClient{list: contractExample(), deploys: liveIs(blockDeployID)}
	printBlock(t, client, DeployBlock)
	if want := []siteFormsRead{{blockSiteID, blockAttemptID}}; !slices.Equal(client.siteForms, want) {
		t.Errorf("SiteForms calls = %v, want %v", client.siteForms, want)
	}
	if want := []string{blockSiteID}; !slices.Equal(client.listDeploys, want) {
		t.Errorf("ListDeploys calls = %v, want %v", client.listDeploys, want)
	}
}

func TestPrintBlockOutcomes(t *testing.T) {
	// unchanged is contractExample's site with a change that changed nothing:
	// both forms declared as they were, and every form in the given states.
	unchanged := func(contactState, newsletterState string) *api.FormList {
		list := contractExample()
		list.Forms[0].State, list.Forms[0].To.State = contactState, contactState
		list.Forms[1].State = newsletterState
		if newsletterState == "bouncing" {
			list.Forms[1].To.State = "bouncing"
		}
		list.Change.Added, list.Change.NoLongerDeclared = nil, nil
		list.Change.DestinationChanged, list.Change.Confirmations = nil, nil
		list.Change.Notice = nil
		return list
	}
	withoutChange := contractExample()
	withoutChange.Change = nil
	withUndeclared := unchanged("ready", "ready")
	withUndeclared.Forms = append(withUndeclared.Forms,
		listed("f_9Pm4wQ2zRt", "toto.com/old-contact", "not_declared", listedTo("info@toto.com", "ready")))
	onlyDestination := unchanged("ready", "ready")
	onlyDestination.Change.DestinationChanged = contractExample().Change.DestinationChanged
	onlyConfirmation := unchanged("ready", "ready")
	onlyConfirmation.Change.Confirmations = contractExample().Change.Confirmations

	const couldNotRead = "Could not read this site's forms (%s). Run `kamakiri status` to see them.\n"
	for _, tc := range []struct {
		name            string
		client          *fakeBlockClient
		wantOut         string
		wantErrOut      string
		wantListDeploys bool
	}{
		{
			name:       "the forms read fails",
			client:     &fakeBlockClient{listErr: &api.ErrorResponse{Code: "forms_unavailable", Message: "Forms are\x1b[31m unavailable."}},
			wantErrOut: fmt.Sprintf(couldNotRead, `Forms are\x1B[31m unavailable.`),
		},
		{
			name:       "the forms read fails with a code that is reworded",
			client:     &fakeBlockClient{listErr: &api.ErrorResponse{Code: "site_not_found", Message: "Site not found."}},
			wantErrOut: fmt.Sprintf(couldNotRead, `site not found. Run "kamakiri init"`),
		},
		{
			name:       "the forms read fails without an answer",
			client:     &fakeBlockClient{listErr: errors.New("connection refused")},
			wantErrOut: fmt.Sprintf(couldNotRead, "connection refused"),
		},
		{
			name:   "no change record",
			client: &fakeBlockClient{list: withoutChange, deploys: liveIs(blockDeployID)},
		},
		{
			name:            "the deploy list read fails",
			client:          &fakeBlockClient{list: contractExample(), deploysErr: &api.ErrorResponse{Code: "site_not_found", Message: "Site not found."}},
			wantErrOut:      fmt.Sprintf(couldNotRead, `site not found. Run "kamakiri init"`),
			wantListDeploys: true,
		},
		{
			name:            "the deploy list names no live deploy",
			client:          &fakeBlockClient{list: contractExample(), deploys: []api.Deploy{{ID: blockDeployID, Status: ""}}},
			wantErrOut:      fmt.Sprintf(couldNotRead, "the site's deploy list names no live deploy"),
			wantListDeploys: true,
		},
		{
			name:            "the deploy list is empty",
			client:          &fakeBlockClient{list: contractExample(), deploys: nil},
			wantErrOut:      fmt.Sprintf(couldNotRead, "the site's deploy list names no live deploy"),
			wantListDeploys: true,
		},
		{
			name:            "overtaken and unchanged",
			client:          &fakeBlockClient{list: unchanged("waiting", "ready"), deploys: liveIs(otherDeployID)},
			wantListDeploys: true,
		},
		{
			name:            "overtaken and changed",
			client:          &fakeBlockClient{list: contractExample(), deploys: liveIs(otherDeployID)},
			wantOut:         contractReducedBlock,
			wantListDeploys: true,
		},
		{
			name:            "live, unchanged and every form ready",
			client:          &fakeBlockClient{list: unchanged("ready", "ready"), deploys: liveIs(blockDeployID)},
			wantListDeploys: true,
		},
		{
			name:   "live, unchanged and a form not ready",
			client: &fakeBlockClient{list: unchanged("ready", "bouncing"), deploys: liveIs(blockDeployID)},
			wantOut: "Forms:\n" +
				"  toto.com/contact     info@toto.com  ready\n" +
				"  toto.com/newsletter  login address  not mailing (bouncing)\n" +
				"    Form mail to your login address bounced, so posts are stored but not mailed. It clears the next time you log in with `kamakiri login`.\n",
			wantListDeploys: true,
		},
		{
			name:            "live, unchanged and every declared form ready, with a form no longer declared in the listing",
			client:          &fakeBlockClient{list: withUndeclared, deploys: liveIs(blockDeployID)},
			wantListDeploys: true,
		},
		{
			name:   "live, only a destination changed and every form ready",
			client: &fakeBlockClient{list: onlyDestination, deploys: liveIs(blockDeployID)},
			wantOut: "Forms:\n" +
				"  toto.com/contact     info@toto.com  ready\n" +
				"  toto.com/newsletter  login address  ready\n" +
				"    Mailed info@old.example until this deploy.\n",
			wantListDeploys: true,
		},
		{
			name:   "overtaken, only a confirmation changed",
			client: &fakeBlockClient{list: onlyConfirmation, deploys: liveIs(otherDeployID)},
			wantOut: "Forms:\n" +
				"  toto.com/contact     info@toto.com\n" +
				"  toto.com/newsletter  login address\n" +
				overtakenLine,
			wantListDeploys: true,
		},
		{
			name:            "live and changed",
			client:          &fakeBlockClient{list: contractExample(), deploys: liveIs(blockDeployID)},
			wantOut:         contractFullBlock,
			wantListDeploys: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, errOut := printBlock(t, tc.client, DeployBlock)
			assertOutputs(t, out, errOut, tc.wantOut, tc.wantErrOut)
			if called := len(tc.client.listDeploys) > 0; called != tc.wantListDeploys {
				t.Errorf("ListDeploys called = %t, want %t", called, tc.wantListDeploys)
			}
		})
	}
}

// A result with no sync attempt sends no change, and the answer then carries
// none: the block prints nothing and reads nothing more.
func TestPrintBlockWithoutASyncAttempt(t *testing.T) {
	list := contractExample()
	list.Change = nil
	client := &fakeBlockClient{list: list, deploys: liveIs(blockDeployID)}

	var out, errOut bytes.Buffer
	PrintBlock(client, blockSiteID, &api.DeployResult{DeployID: blockDeployID}, DeployBlock, &out, &errOut)
	assertOutputs(t, out.String(), errOut.String(), "", "")
	if want := []siteFormsRead{{blockSiteID, 0}}; !slices.Equal(client.siteForms, want) {
		t.Errorf("SiteForms calls = %v, want %v", client.siteForms, want)
	}
	if len(client.listDeploys) != 0 {
		t.Errorf("ListDeploys calls = %v, want none", client.listDeploys)
	}
}

// oneForm is a site with one form, toto.com/contact mailing info@toto.com in
// the given state, whose change declared it, with the given confirmations.
func oneForm(state string, confirmations ...api.ChangeConfirmation) *api.FormList {
	return &api.FormList{
		Forms: []api.Form{listed("f_7Hq2xK9pLm", "toto.com/contact", state, listedTo("info@toto.com", state))},
		Site:  &api.LabeledSite{ID: blockSiteID, Label: "toto.com"},
		Change: &api.FormsChange{
			Kind:          "deploy",
			DeployID:      blockDeployID,
			Declared:      []api.DeclaredForm{{ID: "f_7Hq2xK9pLm", Label: "toto.com/contact", To: toAddress("info@toto.com")}},
			Confirmations: confirmations,
		},
	}
}

const waitingStateLine = "    info@toto.com has not confirmed yet; posts are stored, and mailed once it does. Run `kamakiri email register info@toto.com` to follow it, with --resend if its link was lost.\n"

// The line on the limit of one confirmation link a day per address, which
// follows every line that says a link is being sent.
const oneADayLine = "    An address receives at most one confirmation link a day, so if info@toto.com has already had one today, the link goes out after 00:00 JST.\n"

func TestPrintBlockConfirmationStatuses(t *testing.T) {
	const row = "Forms:\n  toto.com/contact  info@toto.com  waiting for confirmation\n"
	const stored = "    Posts are stored meanwhile, and mailed once it confirms. Run `kamakiri email register info@toto.com` to follow it.\n"
	const spam = "    If it does not arrive, ask the owner of info@toto.com to look in spam.\n"
	for _, tc := range []struct {
		name          string
		confirmations []api.ChangeConfirmation
		want          string
	}{
		{"sent", []api.ChangeConfirmation{{Address: "info@toto.com", Status: "sent"}},
			row + "    We sent a confirmation link to info@toto.com, from Kamakiri.\n" + spam + stored},
		{"sending", []api.ChangeConfirmation{{Address: "info@toto.com", Status: "sending"}},
			row + "    We are sending a confirmation link to info@toto.com, from Kamakiri.\n" + oneADayLine + spam + stored},
		{"queued for the account's day", []api.ChangeConfirmation{{Address: "info@toto.com", Status: "queued", Reason: "account_daily", NotBefore: "2026-11-25T15:00:00Z"}},
			row + "    We will send a confirmation link to info@toto.com as soon as the limits on confirmation mails allow (this account has sent its 3 for today).\n" + stored},
		{"queued for the address's unanswered mails", []api.ChangeConfirmation{{Address: "info@toto.com", Status: "queued", Reason: "address_unanswered", NotBefore: "2026-12-30T05:00:00Z"}},
			row + "    We will send a confirmation link to info@toto.com as soon as the limits on confirmation mails allow (info@toto.com has 3 unanswered confirmation mails from this account; the next can go out on 2026-12-30 at 14:00 JST, or as soon as it answers one).\n" + stored},
		{"dropped unsent", []api.ChangeConfirmation{{Address: "info@toto.com", Status: "dropped"}}, row + waitingStateLine},
		{"after the notice", []api.ChangeConfirmation{{Address: "info@toto.com", Status: "after_notice"}},
			row + "    We will send a confirmation link to info@toto.com once the notice about this deploy has gone out to your login address.\n" + stored},
		{"failed", []api.ChangeConfirmation{{Address: "info@toto.com", Status: "failed"}}, row + waitingStateLine},
		{"a status this CLI does not know", []api.ChangeConfirmation{{Address: "info@toto.com", Status: "relayed"}}, row + waitingStateLine},
		{"no entry", nil, row + waitingStateLine},
		{"an entry for another address only", []api.ChangeConfirmation{{Address: "INFO@toto.com", Status: "sent"}}, row + waitingStateLine},
		{"the first entry for the address decides", []api.ChangeConfirmation{
			{Address: "info@toto.com", Status: "failed"}, {Address: "info@toto.com", Status: "sent"},
		}, row + waitingStateLine},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakeBlockClient{list: oneForm("waiting", tc.confirmations...), deploys: liveIs(blockDeployID)}
			out, errOut := printBlock(t, client, DeployBlock)
			assertOutputs(t, out, errOut, tc.want, "")
		})
	}
}

// The confirmation lines print only under a row whose form is still waiting:
// a ready row has nothing under it, and a row in any other state has its own
// state line, or nothing when this CLI has none for it. The block still
// prints, since the change holds a confirmation.
func TestPrintBlockConfirmationLinesOnlyUnderAWaitingRow(t *testing.T) {
	const declinedLine = "    info@toto.com declined, so posts are stored but not mailed. Name another address in to= and deploy.\n"
	const bouncingLine = "    Mail to info@toto.com bounced, so posts are stored but not mailed. Run `kamakiri email register info@toto.com --resend` to send a new confirmation link, or name another address in to= and deploy.\n"
	row := func(state string) string { return "Forms:\n  toto.com/contact  info@toto.com  " + state + "\n" }
	for _, tc := range []struct {
		name   string
		state  string
		status string
		want   string
	}{
		{"ready, sent", "ready", "sent", row("ready")},
		{"ready, sending", "ready", "sending", row("ready")},
		{"ready, after the notice", "ready", "after_notice", row("ready")},
		{"declined, sent", "declined", "sent", row("declined") + declinedLine},
		{"declined, sending", "declined", "sending", row("declined") + declinedLine},
		{"declined, after the notice", "declined", "after_notice", row("declined") + declinedLine},
		{"ready, queued", "ready", "queued", row("ready")},
		{"declined, queued", "declined", "queued", row("declined") + declinedLine},
		{"bouncing, sent", "bouncing", "sent", row("not mailing (bouncing)") + bouncingLine},
		{"a state this CLI does not know, sent", "paused", "sent", row("paused")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			list := oneForm(tc.state, api.ChangeConfirmation{Address: "info@toto.com", Status: tc.status})
			client := &fakeBlockClient{list: list, deploys: liveIs(blockDeployID)}
			out, errOut := printBlock(t, client, DeployBlock)
			assertOutputs(t, out, errOut, tc.want, "")
		})
	}
}

// A ready row whose destination the change replaced keeps the line for the
// destination it replaced, and has no confirmation line for its new one.
func TestPrintBlockReplacedDestinationUnderAReadyRow(t *testing.T) {
	list := oneForm("ready", api.ChangeConfirmation{Address: "info@toto.com", Status: "sent"})
	list.Change.DestinationChanged = []api.DestinationChange{{
		Form: api.ChangedForm{ID: "f_7Hq2xK9pLm", Label: "toto.com/contact"},
		From: toAddress("info@old.example"),
		To:   toAddress("info@toto.com"),
	}}
	client := &fakeBlockClient{list: list, deploys: liveIs(blockDeployID)}
	out, errOut := printBlock(t, client, DeployBlock)
	assertOutputs(t, out, errOut, "Forms:\n"+
		"  toto.com/contact  info@toto.com  ready\n"+
		"    Mailed info@old.example until this deploy.\n", "")
}

// twoFormsOneAddress is a site whose two forms both mail info@toto.com and
// are waiting, declared in the reverse of name order.
func twoFormsOneAddress(status string) *api.FormList {
	return &api.FormList{
		Forms: []api.Form{
			listed("f_7Hq2xK9pLm", "toto.com/contact", "waiting", listedTo("info@toto.com", "waiting")),
			listed("f_2Ab3Cd4Ef5", "toto.com/support", "waiting", listedTo("info@toto.com", "waiting")),
		},
		Change: &api.FormsChange{
			Kind:     "deploy",
			DeployID: blockDeployID,
			Declared: []api.DeclaredForm{
				{ID: "f_2Ab3Cd4Ef5", Label: "toto.com/support", To: toAddress("info@toto.com")},
				{ID: "f_7Hq2xK9pLm", Label: "toto.com/contact", To: toAddress("info@toto.com")},
			},
			Confirmations: []api.ChangeConfirmation{{Address: "info@toto.com", Status: status}},
		},
	}
}

func TestPrintBlockTwoRowsSharingAnAddress(t *testing.T) {
	t.Run("the first row gets the lines, the second points at them", func(t *testing.T) {
		client := &fakeBlockClient{list: twoFormsOneAddress("sent"), deploys: liveIs(blockDeployID)}
		out, errOut := printBlock(t, client, DeployBlock)
		assertOutputs(t, out, errOut, "Forms:\n"+
			"  toto.com/contact  info@toto.com  waiting for confirmation\n"+
			"    We sent a confirmation link to info@toto.com, from Kamakiri.\n"+
			"    If it does not arrive, ask the owner of info@toto.com to look in spam.\n"+
			"    Posts are stored meanwhile, and mailed once it confirms. Run `kamakiri email register info@toto.com` to follow it.\n"+
			"  toto.com/support  info@toto.com  waiting for confirmation\n"+
			"    Posts are stored meanwhile; see above.\n", "")
	})
	t.Run("a queued mail: the first row gets the lines, the second points at them", func(t *testing.T) {
		list := twoFormsOneAddress("queued")
		list.Change.Confirmations[0].Reason = "account_daily"
		list.Change.Confirmations[0].NotBefore = "2026-11-25T15:00:00Z"
		client := &fakeBlockClient{list: list, deploys: liveIs(blockDeployID)}
		out, errOut := printBlock(t, client, DeployBlock)
		assertOutputs(t, out, errOut, "Forms:\n"+
			"  toto.com/contact  info@toto.com  waiting for confirmation\n"+
			"    We will send a confirmation link to info@toto.com as soon as the limits on confirmation mails allow (this account has sent its 3 for today).\n"+
			"    Posts are stored meanwhile, and mailed once it confirms. Run `kamakiri email register info@toto.com` to follow it.\n"+
			"  toto.com/support  info@toto.com  waiting for confirmation\n"+
			"    Posts are stored meanwhile; see above.\n", "")
	})
	t.Run("a dropped mail gives both rows their state line", func(t *testing.T) {
		client := &fakeBlockClient{list: twoFormsOneAddress("dropped"), deploys: liveIs(blockDeployID)}
		out, errOut := printBlock(t, client, DeployBlock)
		assertOutputs(t, out, errOut, "Forms:\n"+
			"  toto.com/contact  info@toto.com  waiting for confirmation\n"+
			waitingStateLine+
			"  toto.com/support  info@toto.com  waiting for confirmation\n"+
			waitingStateLine, "")
	})
	t.Run("a failed mail gives both rows their state line", func(t *testing.T) {
		client := &fakeBlockClient{list: twoFormsOneAddress("failed"), deploys: liveIs(blockDeployID)}
		out, errOut := printBlock(t, client, DeployBlock)
		assertOutputs(t, out, errOut, "Forms:\n"+
			"  toto.com/contact  info@toto.com  waiting for confirmation\n"+
			waitingStateLine+
			"  toto.com/support  info@toto.com  waiting for confirmation\n"+
			waitingStateLine, "")
	})

	// Each row is judged on its own state: the first waiting row in name order
	// carries the lines in full, and a row in another state never points at
	// them.
	const sentLines = "    We sent a confirmation link to info@toto.com, from Kamakiri.\n" +
		"    If it does not arrive, ask the owner of info@toto.com to look in spam.\n" +
		"    Posts are stored meanwhile, and mailed once it confirms. Run `kamakiri email register info@toto.com` to follow it.\n"
	inStates := func(contact, support string) *api.FormList {
		list := twoFormsOneAddress("sent")
		list.Forms[0].State, list.Forms[0].To.State = contact, contact
		list.Forms[1].State, list.Forms[1].To.State = support, support
		return list
	}
	for _, tc := range []struct {
		name             string
		contact, support string
		want             string
	}{
		{"both ready", "ready", "ready", "Forms:\n" +
			"  toto.com/contact  info@toto.com  ready\n" +
			"  toto.com/support  info@toto.com  ready\n"},
		{"waiting, then ready", "waiting", "ready", "Forms:\n" +
			"  toto.com/contact  info@toto.com  waiting for confirmation\n" +
			sentLines +
			"  toto.com/support  info@toto.com  ready\n"},
		{"ready, then waiting", "ready", "waiting", "Forms:\n" +
			"  toto.com/contact  info@toto.com  ready\n" +
			"  toto.com/support  info@toto.com  waiting for confirmation\n" +
			sentLines},
		{"waiting, then declined", "waiting", "declined", "Forms:\n" +
			"  toto.com/contact  info@toto.com  waiting for confirmation\n" +
			sentLines +
			"  toto.com/support  info@toto.com  declined\n" +
			"    info@toto.com declined, so posts are stored but not mailed. Name another address in to= and deploy.\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakeBlockClient{list: inStates(tc.contact, tc.support), deploys: liveIs(blockDeployID)}
			out, errOut := printBlock(t, client, DeployBlock)
			assertOutputs(t, out, errOut, tc.want, "")
		})
	}
}

// A form the listing does not hold, which the server is not expected to send,
// has a row with no state and nothing under it, and counts as not ready, so the
// block is printed though nothing changed.
func TestPrintBlockARowTheListingLacks(t *testing.T) {
	list := &api.FormList{
		Forms: []api.Form{listed("f_3Wd8nB5kQs", "toto.com/newsletter", "ready", listedLogin)},
		Change: &api.FormsChange{
			Kind:     "deploy",
			DeployID: blockDeployID,
			Declared: []api.DeclaredForm{
				{ID: "f_3Wd8nB5kQs", Label: "toto.com/newsletter", To: toLogin()},
				{ID: "f_7Hq2xK9pLm", Label: "toto.com/contact", To: toAddress("info@toto.com")},
			},
		},
	}
	client := &fakeBlockClient{list: list, deploys: liveIs(blockDeployID)}
	out, errOut := printBlock(t, client, DeployBlock)
	assertOutputs(t, out, errOut, "Forms:\n"+
		"  toto.com/contact     info@toto.com\n"+
		"  toto.com/newsletter  login address  ready\n", "")
}

// Nothing at all is printed under a row whose form the listing lacks, not its
// destination change, its confirmation lines or a state line, and its
// confirmation is not marked as printed: a later row with the same address
// gets the lines in full rather than a pointer to them.
func TestPrintBlockNothingUnderARowTheListingLacks(t *testing.T) {
	list := &api.FormList{
		Forms: []api.Form{listed("f_2Ab3Cd4Ef5", "toto.com/support", "waiting", listedTo("info@toto.com", "waiting"))},
		Change: &api.FormsChange{
			Kind:     "deploy",
			DeployID: blockDeployID,
			Declared: []api.DeclaredForm{
				{ID: "f_7Hq2xK9pLm", Label: "toto.com/contact", To: toAddress("info@toto.com")},
				{ID: "f_2Ab3Cd4Ef5", Label: "toto.com/support", To: toAddress("info@toto.com")},
			},
			DestinationChanged: []api.DestinationChange{{
				Form: api.ChangedForm{ID: "f_7Hq2xK9pLm", Label: "toto.com/contact"},
				From: toAddress("info@old.example"),
				To:   toAddress("info@toto.com"),
			}},
			Confirmations: []api.ChangeConfirmation{{Address: "info@toto.com", Status: "sent"}},
		},
	}
	client := &fakeBlockClient{list: list, deploys: liveIs(blockDeployID)}
	out, errOut := printBlock(t, client, DeployBlock)
	assertOutputs(t, out, errOut, "Forms:\n"+
		"  toto.com/contact  info@toto.com\n"+
		"  toto.com/support  info@toto.com  waiting for confirmation\n"+
		"    We sent a confirmation link to info@toto.com, from Kamakiri.\n"+
		"    If it does not arrive, ask the owner of info@toto.com to look in spam.\n"+
		"    Posts are stored meanwhile, and mailed once it confirms. Run `kamakiri email register info@toto.com` to follow it.\n", "")
}

// A deploy that declares no form at all still prints the `!` lines and the
// notice line, under the heading alone.
func TestPrintBlockWhenTheDeployDropsEveryForm(t *testing.T) {
	list := &api.FormList{
		Change: &api.FormsChange{
			Kind:             "deploy",
			DeployID:         blockDeployID,
			Declared:         []api.DeclaredForm{},
			NoLongerDeclared: []api.ChangedForm{{ID: "f_9Pm4wQ2zRt", Label: "toto.com/old-contact"}},
			Notice:           ptr("sent"),
		},
	}
	client := &fakeBlockClient{list: list, deploys: liveIs(blockDeployID)}
	out, errOut := printBlock(t, client, DeployBlock)
	assertOutputs(t, out, errOut, "Forms:\n"+
		"! toto.com/old-contact is no longer declared by this deploy; posts to it are refused.\n"+
		"  If you did not remove it, check that your build copies _forms into the output.\n"+
		"A notice listing these changes has been sent to your login address.\n", "")
}

// The rows are in label order, then ID order, as raw bytes.
func TestPrintBlockSortsRowsByLabelThenID(t *testing.T) {
	list := &api.FormList{
		Forms: []api.Form{
			listed("f_b", "toto.com/a", "ready", listedLogin),
			listed("f_a", "toto.com/a", "ready", listedLogin),
			listed("f_c", "toto.com/B", "ready", listedLogin),
		},
		Change: &api.FormsChange{
			Kind:     "deploy",
			DeployID: blockDeployID,
			Declared: []api.DeclaredForm{
				{ID: "f_b", Label: "toto.com/a", To: toLogin()},
				{ID: "f_a", Label: "toto.com/a", To: toLogin()},
				{ID: "f_c", Label: "toto.com/B", To: toLogin()},
			},
			Added: []api.ChangedForm{{ID: "f_a", Label: "toto.com/a"}},
		},
	}
	client := &fakeBlockClient{list: list, deploys: liveIs(blockDeployID)}
	out, errOut := printBlock(t, client, DeployBlock)
	assertOutputs(t, out, errOut, "Forms:\n"+
		"  toto.com/B  login address  ready\n"+
		"  toto.com/a  login address  ready  (new)\n"+
		"  toto.com/a  login address  ready\n", "")
}

func TestPrintBlockNullDestinations(t *testing.T) {
	t.Run("a declared form with no destination keeps the columns in line", func(t *testing.T) {
		list := contractExample()
		list.Change.Declared[1].To = nil
		list.Change.Confirmations = nil
		client := &fakeBlockClient{list: list, deploys: liveIs(blockDeployID)}
		out, errOut := printBlock(t, client, DeployBlock)
		assertOutputs(t, out, errOut, "Forms:\n"+
			"  toto.com/contact                    waiting for confirmation  (new)\n"+
			waitingStateLine+
			"  toto.com/newsletter  login address  ready\n"+
			"    Mailed info@old.example until this deploy.\n"+
			"! toto.com/old-contact is no longer declared by this deploy; posts to it are refused.\n"+
			"  If you did not remove it, check that your build copies _forms into the output.\n"+
			"A notice listing these changes has been sent to your login address.\n", "")
	})
	t.Run("a destination the server no longer holds leaves the last cell of a reduced row empty", func(t *testing.T) {
		list := contractExample()
		list.Change.Declared[0].To = nil
		client := &fakeBlockClient{list: list, deploys: liveIs(otherDeployID)}
		out, errOut := printBlock(t, client, DeployBlock)
		assertOutputs(t, out, errOut, strings.Replace(contractReducedBlock,
			"  toto.com/newsletter  login address\n", "  toto.com/newsletter\n", 1), "")
	})
	t.Run("a previous destination the server no longer holds gets no line", func(t *testing.T) {
		list := contractExample()
		list.Change.DestinationChanged[0].From = nil
		client := &fakeBlockClient{list: list, deploys: liveIs(blockDeployID)}
		out, errOut := printBlock(t, client, DeployBlock)
		assertOutputs(t, out, errOut, strings.Replace(contractFullBlock, "    Mailed info@old.example until this deploy.\n", "", 1), "")
	})
	t.Run("a previous destination that was the login address", func(t *testing.T) {
		list := contractExample()
		list.Change.DestinationChanged[0].From = toLogin()
		client := &fakeBlockClient{list: list, deploys: liveIs(blockDeployID)}
		out, errOut := printBlock(t, client, DeployBlock)
		assertOutputs(t, out, errOut, strings.Replace(contractFullBlock,
			"    Mailed info@old.example until this deploy.\n",
			"    Mailed your login address until this deploy.\n", 1), "")
	})
}

// A rollback's block shows a declined row with its state line, and one `!`
// line naming the deploy rolled back to, without the line about the build.
func TestPrintBlockOnARollback(t *testing.T) {
	list := &api.FormList{
		Forms: []api.Form{
			listed("f_7Hq2xK9pLm", "toto.com/contact", "declined", listedTo("info@toto.com", "declined")),
		},
		Change: &api.FormsChange{
			Kind:             "rollback",
			DeployID:         blockDeployID,
			Declared:         []api.DeclaredForm{{ID: "f_7Hq2xK9pLm", Label: "toto.com/contact", To: toAddress("info@toto.com")}},
			NoLongerDeclared: []api.ChangedForm{{ID: "f_3Wd8nB5kQs", Label: "toto.com/newsletter"}},
		},
	}
	client := &fakeBlockClient{list: list, deploys: liveIs(blockDeployID)}
	out, errOut := printBlock(t, client, RollbackBlock)
	assertOutputs(t, out, errOut, "Forms:\n"+
		"  toto.com/contact  info@toto.com  declined\n"+
		"    info@toto.com declined, so posts are stored but not mailed. Name another address in to= and deploy.\n"+
		"! toto.com/newsletter is not declared by "+blockDeployID+"; posts to it are refused.\n", "")
}

// The `!` lines follow the rows in label order, then ID order.
func TestPrintBlockSortsTheNoLongerDeclaredLines(t *testing.T) {
	list := oneForm("ready")
	list.Change.NoLongerDeclared = []api.ChangedForm{
		{ID: "f_2", Label: "toto.com/b"},
		{ID: "f_9", Label: "toto.com/a"},
		{ID: "f_1", Label: "toto.com/b"},
	}
	client := &fakeBlockClient{list: list, deploys: liveIs(blockDeployID)}
	out, errOut := printBlock(t, client, RollbackBlock)
	assertOutputs(t, out, errOut, "Forms:\n"+
		"  toto.com/contact  info@toto.com  ready\n"+
		"! toto.com/a is not declared by "+blockDeployID+"; posts to it are refused.\n"+
		"! toto.com/b is not declared by "+blockDeployID+"; posts to it are refused.\n"+
		"! toto.com/b is not declared by "+blockDeployID+"; posts to it are refused.\n", "")
}

func TestPrintBlockNoticeLine(t *testing.T) {
	const block = "Forms:\n" +
		"  toto.com/contact  info@toto.com  ready\n" +
		"! toto.com/old-contact is no longer declared by this deploy; posts to it are refused.\n" +
		"  If you did not remove it, check that your build copies _forms into the output.\n"
	for _, tc := range []struct {
		name   string
		notice *string
		line   string
	}{
		{"sent", ptr("sent"), "A notice listing these changes has been sent to your login address.\n"},
		{"sending", ptr("sending"), "A notice listing these changes is being sent to your login address.\n"},
		{"gathered", ptr("gathered"), "A notice listing these changes will reach your login address within the hour, with those of other recent deploys. Until it has, the forms this deploy changed mail nothing, and its confirmation links wait.\n"},
		{"a value this CLI does not know", ptr("queued"), ""},
		{"none", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			list := oneForm("ready")
			list.Change.NoLongerDeclared = []api.ChangedForm{{ID: "f_9Pm4wQ2zRt", Label: "toto.com/old-contact"}}
			list.Change.Notice = tc.notice
			client := &fakeBlockClient{list: list, deploys: liveIs(blockDeployID)}
			out, errOut := printBlock(t, client, DeployBlock)
			assertOutputs(t, out, errOut, block+tc.line, "")
		})
	}
}

// The login address is never printed as an address, even where the answer
// names one beside the login address flag.
func TestPrintBlockNeverPrintsTheLoginAddress(t *testing.T) {
	const secret = "me@login.example"
	loginNamed := &api.ChangeDestination{LoginAddress: true, Address: secret}
	list := &api.FormList{
		Forms: []api.Form{
			listed("f_3Wd8nB5kQs", "toto.com/newsletter", "bouncing", api.FormTo{LoginAddress: true, Address: secret, State: "bouncing"}),
		},
		Change: &api.FormsChange{
			Kind:     "deploy",
			DeployID: blockDeployID,
			Declared: []api.DeclaredForm{{ID: "f_3Wd8nB5kQs", Label: "toto.com/newsletter", To: loginNamed}},
			DestinationChanged: []api.DestinationChange{{
				Form: api.ChangedForm{ID: "f_3Wd8nB5kQs", Label: "toto.com/newsletter"},
				From: loginNamed,
				To:   loginNamed,
			}},
			Confirmations: []api.ChangeConfirmation{{Address: secret, Status: "sent"}},
		},
	}
	client := &fakeBlockClient{list: list, deploys: liveIs(blockDeployID)}
	out, errOut := printBlock(t, client, DeployBlock)
	assertOutputs(t, out, errOut, "Forms:\n"+
		"  toto.com/newsletter  login address  not mailing (bouncing)\n"+
		"    Mailed your login address until this deploy.\n"+
		"    Form mail to your login address bounced, so posts are stored but not mailed. It clears the next time you log in with `kamakiri login`.\n", "")
	if strings.Contains(out+errOut, secret) {
		t.Errorf("the output names the login address %s", secret)
	}
}

// A terminal escape and a bidi override in every string the server sends are
// shown escaped.
func TestPrintBlockEscapesWhatTheServerSends(t *testing.T) {
	const hostile = "\x1b[31m‮"
	const shown = `\x1B[31m\xE2\x80\xAE`

	t.Run("labels, addresses and the deploy id", func(t *testing.T) {
		deployID := "2026" + hostile
		address := "info" + hostile + "@toto.com"
		list := &api.FormList{
			Forms: []api.Form{listed("f_7Hq2xK9pLm", "toto.com/contact"+hostile, "waiting", listedTo(address, "waiting"))},
			Change: &api.FormsChange{
				Kind:     "rollback",
				DeployID: deployID,
				Declared: []api.DeclaredForm{{ID: "f_7Hq2xK9pLm", Label: "toto.com/contact" + hostile, To: toAddress(address)}},
				DestinationChanged: []api.DestinationChange{{
					Form: api.ChangedForm{ID: "f_7Hq2xK9pLm", Label: "toto.com/contact" + hostile},
					From: toAddress("old" + hostile + "@toto.com"),
					To:   toAddress(address),
				}},
				NoLongerDeclared: []api.ChangedForm{{ID: "f_9Pm4wQ2zRt", Label: "toto.com/old" + hostile}},
				Confirmations:    []api.ChangeConfirmation{{Address: address, Status: "sent"}},
			},
		}
		client := &fakeBlockClient{list: list, deploys: liveIs(deployID)}
		out, errOut := printBlock(t, client, RollbackBlock)
		shownAddress := "info" + shown + "@toto.com"
		assertOutputs(t, out, errOut, "Forms:\n"+
			"  toto.com/contact"+shown+"  "+shownAddress+"  waiting for confirmation\n"+
			"    Mailed old"+shown+"@toto.com until this deploy.\n"+
			"    We sent a confirmation link to "+shownAddress+", from Kamakiri.\n"+
			"    If it does not arrive, ask the owner of "+shownAddress+" to look in spam.\n"+
			"    Posts are stored meanwhile, and mailed once it confirms. Run `kamakiri email register "+shownAddress+"` to follow it.\n"+
			"! toto.com/old"+shown+" is not declared by 2026"+shown+"; posts to it are refused.\n", "")
	})
	t.Run("the site label", func(t *testing.T) {
		list := contractExample()
		list.Site.Label = "toto.com" + hostile
		client := &fakeBlockClient{list: list, deploys: liveIs(otherDeployID)}
		out, errOut := printBlock(t, client, DeployBlock)
		assertOutputs(t, out, errOut, strings.Replace(contractReducedBlock,
			"gone live on toto.com since", "gone live on toto.com"+shown+" since", 1), "")
	})
	t.Run("the site ID when the site label is empty", func(t *testing.T) {
		list := contractExample()
		list.Site = &api.LabeledSite{ID: blockSiteID}
		client := &fakeBlockClient{list: list, deploys: liveIs(otherDeployID)}
		out, errOut := printBlock(t, client, DeployBlock)
		assertOutputs(t, out, errOut, strings.Replace(contractReducedBlock,
			"gone live on toto.com since", "gone live on "+blockSiteID+" since", 1), "")
	})
	t.Run("the site ID when the answer has no site label", func(t *testing.T) {
		list := contractExample()
		list.Site = nil
		client := &fakeBlockClient{list: list, deploys: liveIs(otherDeployID)}
		out, errOut := printBlock(t, client, DeployBlock)
		assertOutputs(t, out, errOut, strings.Replace(contractReducedBlock,
			"gone live on toto.com since", "gone live on "+blockSiteID+" since", 1), "")
	})
}

// The block is tried after every ending of the wait but Ctrl-C, a refused CLI
// version and a site torn down, wrapped or not.
func TestBlockFollows(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"live", nil, true},
		{"a blocked flush", freshness.ErrFlushBlocked, true},
		{"a hard error of the wait", errors.New("the server returned no freshness verdict"), true},
		{"Ctrl-C", freshness.ErrInterrupted, false},
		{"a refused version", api.ErrUpgradeRequired, false},
		{"a teardown", freshness.ErrSiteTornDown, false},
		{"a wrapped teardown", fmt.Errorf("x: %w", freshness.ErrSiteTornDown), false},
		{"a wrapped Ctrl-C", fmt.Errorf("x: %w", freshness.ErrInterrupted), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := BlockFollows(tc.err); got != tc.want {
				t.Errorf("BlockFollows(%v) = %t, want %t", tc.err, got, tc.want)
			}
		})
	}
}

// Every Japanese entry of the block is formatted with its arguments and read
// whole, so a verb out of place or a stray character shows.
func TestPrintBlockInJapanese(t *testing.T) {
	i18n.Load("ja")
	t.Cleanup(func() { i18n.Load(testLang) })

	t.Run("the full block", func(t *testing.T) {
		list := contractExample()
		list.Change.DestinationChanged = append(list.Change.DestinationChanged, api.DestinationChange{
			Form: api.ChangedForm{ID: "f_7Hq2xK9pLm", Label: "toto.com/contact"},
			From: toLogin(),
			To:   toAddress("info@toto.com"),
		})
		list.Forms = append(list.Forms,
			listed("f_2Ab3Cd4Ef5", "toto.com/support", "waiting", listedTo("info@toto.com", "waiting")),
			listed("f_5Gh6Jk7Lm8", "toto.com/zz", "waiting", listedTo("sales@toto.com", "waiting")))
		list.Change.Declared = append(list.Change.Declared,
			api.DeclaredForm{ID: "f_2Ab3Cd4Ef5", Label: "toto.com/support", To: toAddress("info@toto.com")},
			api.DeclaredForm{ID: "f_5Gh6Jk7Lm8", Label: "toto.com/zz", To: toAddress("sales@toto.com")})
		list.Change.Confirmations = append(list.Change.Confirmations,
			api.ChangeConfirmation{Address: "sales@toto.com", Status: "after_notice"})
		client := &fakeBlockClient{list: list, deploys: liveIs(blockDeployID)}
		out, errOut := printBlock(t, client, DeployBlock)
		assertOutputs(t, out, errOut, "フォーム:\n"+
			"  toto.com/contact     info@toto.com     確認待ち      （新規）\n"+
			"    このデプロイまではログインアドレスにメールを送信していました。\n"+
			"    Kamakiri から info@toto.com へ確認リンクを送信しました。\n"+
			"    届かない場合は、info@toto.com の持ち主に迷惑メールフォルダを確認してもらってください。\n"+
			"    それまでの間、送信は保存され、確認されるとメールで届けられます。`kamakiri email register info@toto.com` を実行すると、確認を監視できます。\n"+
			"  toto.com/newsletter  ログインアドレス  受信・送信可\n"+
			"    このデプロイまでは info@old.example にメールを送信していました。\n"+
			"  toto.com/support     info@toto.com     確認待ち\n"+
			"    それまでの間、送信は保存されます。上記を参照してください。\n"+
			"  toto.com/zz          sales@toto.com    確認待ち\n"+
			"    このデプロイについての通知がログインアドレスに送信された後に、sales@toto.com へ確認リンクを送信します。\n"+
			"    それまでの間、送信は保存され、確認されるとメールで届けられます。`kamakiri email register sales@toto.com` を実行すると、確認を監視できます。\n"+
			"! toto.com/old-contact はこのデプロイで宣言されなくなったため、送信を受け付けません。\n"+
			"  削除していない場合は、ビルドで _forms がビルド出力にコピーされているか確認してください。\n"+
			"これらの変更を記載した通知をログインアドレスに送信しました。\n", "")
	})
	t.Run("sending, a rollback and the other notices", func(t *testing.T) {
		for _, tc := range []struct {
			notice string
			line   string
		}{
			{"sending", "これらの変更を記載した通知をログインアドレスに送信しています。\n"},
			{"gathered", "これらの変更を記載した通知は、他の最近のデプロイの変更とまとめて、1時間以内にログインアドレスに届きます。それまでの間、このデプロイで変更したフォームはメールを送信せず、確認リンクの送信も待機します。\n"},
		} {
			list := oneForm("waiting", api.ChangeConfirmation{Address: "info@toto.com", Status: "sending"})
			list.Change.NoLongerDeclared = []api.ChangedForm{{ID: "f_9Pm4wQ2zRt", Label: "toto.com/old-contact"}}
			list.Change.Notice = ptr(tc.notice)
			client := &fakeBlockClient{list: list, deploys: liveIs(blockDeployID)}
			out, errOut := printBlock(t, client, RollbackBlock)
			assertOutputs(t, out, errOut, "フォーム:\n"+
				"  toto.com/contact  info@toto.com  確認待ち\n"+
				"    Kamakiri から info@toto.com へ確認リンクを送信しています。\n"+
				"    確認リンクは1つのアドレスにつき1日1通までのため、info@toto.com が本日すでに受け取っている場合、リンクは 00:00 JST 以降に送信されます。\n"+
				"    届かない場合は、info@toto.com の持ち主に迷惑メールフォルダを確認してもらってください。\n"+
				"    それまでの間、送信は保存され、確認されるとメールで届けられます。`kamakiri email register info@toto.com` を実行すると、確認を監視できます。\n"+
				"! toto.com/old-contact は "+blockDeployID+" で宣言されていないため、送信を受け付けません。\n"+
				tc.line, "")
		}
	})
	t.Run("a queued mail", func(t *testing.T) {
		list := oneForm("waiting", api.ChangeConfirmation{Address: "info@toto.com", Status: "queued", Reason: "address_unanswered", NotBefore: "2026-12-30T05:00:00Z"})
		client := &fakeBlockClient{list: list, deploys: liveIs(blockDeployID)}
		out, errOut := printBlock(t, client, DeployBlock)
		assertOutputs(t, out, errOut, "フォーム:\n"+
			"  toto.com/contact  info@toto.com  確認待ち\n"+
			"    確認メールの送信制限の範囲内で送信できるようになり次第、info@toto.com へ確認リンクを送信します（info@toto.com にはこのアカウントからの未応答の確認メールが3通あるため、次の送信は 2026-12-30 14:00（JST）以降、またはいずれかに応答した時点になります）。\n"+
			"    それまでの間、送信は保存され、確認されるとメールで届けられます。`kamakiri email register info@toto.com` を実行すると、確認を監視できます。\n", "")
	})
	t.Run("the reduced block", func(t *testing.T) {
		client := &fakeBlockClient{list: contractExample(), deploys: liveIs(otherDeployID)}
		out, errOut := printBlock(t, client, DeployBlock)
		assertOutputs(t, out, errOut, "フォーム:\n"+
			"  toto.com/contact     info@toto.com     （新規）\n"+
			"  toto.com/newsletter  ログインアドレス\n"+
			"! toto.com/old-contact はこのデプロイで宣言されなくなったため、送信を受け付けません。\n"+
			"  削除していない場合は、ビルドで _forms がビルド出力にコピーされているか確認してください。\n"+
			"これらの変更を記載した通知をログインアドレスに送信しました。\n"+
			"その後、toto.com では別のデプロイまたはロールバックが公開されました。現在のフォームを確認するには `kamakiri status` を実行してください。\n", "")
	})
	t.Run("the lines for forms that cannot be read", func(t *testing.T) {
		client := &fakeBlockClient{list: contractExample(), deploys: nil}
		out, errOut := printBlock(t, client, DeployBlock)
		assertOutputs(t, out, errOut, "", "このサイトのフォームを読み込めませんでした（サイトのデプロイ一覧に公開中のデプロイがありません）。`kamakiri status` を実行して確認してください。\n")
	})
}

// A queued mail's reason in words: the account's day without its time, the
// address's unanswered mails with the time in JST to the minute, and anything
// else as the code the server sent, under the display rule. Every address is
// shown under the display rule.
func TestQueuedReason(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		reason, notBefore, address string
		want                       string
	}{
		{"the account's day", "account_daily", "2026-11-25T15:00:00Z", "info@toto.com", "this account has sent its 3 for today"},
		{"the account's day, with no time", "account_daily", "", "info@toto.com", "this account has sent its 3 for today"},
		{"the address's unanswered mails", "address_unanswered", "2026-12-30T05:00:00Z", "info@toto.com",
			"info@toto.com has 3 unanswered confirmation mails from this account; the next can go out on 2026-12-30 at 14:00 JST, or as soon as it answers one"},
		{"the address's unanswered mails, the seconds dropped", "address_unanswered", "2026-12-30T05:00:59Z", "info@toto.com",
			"info@toto.com has 3 unanswered confirmation mails from this account; the next can go out on 2026-12-30 at 14:00 JST, or as soon as it answers one"},
		{"the address's unanswered mails, across midnight in JST", "address_unanswered", "2026-12-30T15:30:00Z", "info@toto.com",
			"info@toto.com has 3 unanswered confirmation mails from this account; the next can go out on 2026-12-31 at 00:30 JST, or as soon as it answers one"},
		{"an address to escape", "address_unanswered", "2026-12-30T05:00:00Z", "in\x1b[2Jfo@toto.com",
			"in\\x1B[2Jfo@toto.com has 3 unanswered confirmation mails from this account; the next can go out on 2026-12-30 at 14:00 JST, or as soon as it answers one"},
		{"the address's unanswered mails, with no time", "address_unanswered", "", "info@toto.com", "address_unanswered"},
		{"the address's unanswered mails, with a time that does not parse", "address_unanswered", "soon", "info@toto.com", "address_unanswered"},
		{"a reason this CLI does not know", "site_hourly", "2026-12-30T05:00:00Z", "info@toto.com", "site_hourly"},
		{"a reason to escape", "odd\x1b[0m", "", "info@toto.com", "odd\\x1B[0m"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := QueuedReason(tc.reason, tc.notBefore, tc.address); got != tc.want {
				t.Errorf("QueuedReason(%q, %q, %q) = %q, want %q", tc.reason, tc.notBefore, tc.address, got, tc.want)
			}
		})
	}
}

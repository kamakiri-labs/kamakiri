package forms

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/kamakiri-labs/kamakiri/internal/api"
	"github.com/kamakiri-labs/kamakiri/internal/freshness"
	"github.com/kamakiri-labs/kamakiri/internal/i18n"
)

// BlockClient is the API surface the Forms block reads: the site's forms with
// what a deploy or rollback changed about them, and the site's deploy list,
// for which deploy is live.
type BlockClient interface {
	SiteForms(siteID string, change int64) (*api.FormList, error)
	ListDeploys(siteID string) ([]api.Deploy, error)
}

// BlockKind is the command the Forms block follows. It decides the lines for
// a form no longer declared: a deploy says this deploy stopped declaring it and
// points at the build, which a rollback ships none of.
type BlockKind int

const (
	DeployBlock BlockKind = iota
	RollbackBlock
)

// The indents of the block: a row under the heading, and a line under a row.
const (
	rowIndent  = "  "
	noteIndent = "    "
)

// BlockFollows reports whether the Forms block is tried after a wait that
// returned waitErr. It is tried after every ending but three: Ctrl-C, which
// asked for nothing more; a CLI version the server refuses, which would refuse
// the reads too; and a site torn down, which has no forms left to show. A
// deploy or rollback is the site's live deploy once its upload or request is
// answered, before the caches are flushed, so a blocked flush or a wait that
// ended on an error of its own still gets the block.
func BlockFollows(waitErr error) bool {
	return !errors.Is(waitErr, freshness.ErrInterrupted) &&
		!errors.Is(waitErr, api.ErrUpgradeRequired) &&
		!errors.Is(waitErr, freshness.ErrSiteTornDown)
}

// PrintBlock prints the Forms block of the deploy or rollback result, on
// siteID, after its wait. It reads the site's forms with the change that
// result.SyncAttemptID made, then, only when there is a change, the site's
// deploy list for the live deploy, and prints:
//
//   - nothing, for no change record: the server keeps none for a site that has
//     never had forms, which reads as a change that changed nothing, and no
//     further read is made, so such a deploy costs one request and can print no
//     error about the deploy list;
//   - when another deploy is live, the reduced block if the change changed
//     anything (rows without states and nothing under them, the `!` lines, the
//     notice line and a line saying another deploy has gone live), else
//     nothing, since the forms' states may then be that deploy's;
//   - when this deploy is live, the full block if the change changed anything
//     or a form it declares is not ready, else nothing.
//
// A failed read, or a deploy list naming no live deploy, prints one line on
// errOut in place of the block and nothing on out. The block never changes the
// command's outcome, so PrintBlock returns nothing.
//
// Every string from the server (labels, addresses, the deploy id, the site
// label, an error's text) goes through OneLine. A destination that is the login
// address is shown in words and never as an address, since a deploy often runs
// in CI, where the output may be logged.
//
// A rollback by someone else back to this same deploy, landing before the
// forms read, reads as this deploy still being live; the states printed are
// then true of it. If another deploy goes live and is rolled back to this one
// between the two reads, the listing can hold the other deploy's states.
func PrintBlock(client BlockClient, siteID string, result *api.DeployResult, kind BlockKind, out, errOut io.Writer) {
	list, err := client.SiteForms(siteID, result.SyncAttemptID)
	if err != nil {
		couldNotRead(errOut, MapError(err).Error())
		return
	}
	change := list.Change
	if change == nil {
		return
	}

	deploys, err := client.ListDeploys(siteID)
	if err != nil {
		couldNotRead(errOut, MapError(err).Error())
		return
	}
	live := slices.IndexFunc(deploys, func(d api.Deploy) bool { return d.Status == "live" })
	if live < 0 {
		couldNotRead(errOut, i18n.T("forms.block_no_live_deploy"))
		return
	}

	changed := len(change.Added) > 0 || len(change.NoLongerDeclared) > 0 ||
		len(change.DestinationChanged) > 0 || len(change.Confirmations) > 0
	rows := blockRows(change, list.Forms)

	if deploys[live].ID != change.DeployID {
		if changed {
			printReduced(out, change, rows, kind, siteLabel(list, siteID))
		}
		return
	}
	if changed || slices.ContainsFunc(rows, func(r blockRow) bool { return r.form == nil || r.form.State != "ready" }) {
		printFull(out, change, rows, kind)
	}
}

// couldNotRead prints the line that stands in for the block when the site's
// forms or its live deploy cannot be read.
func couldNotRead(errOut io.Writer, reason string) {
	fmt.Fprintln(errOut, i18n.Tf("forms.block_could_not_read", OneLine(reason)))
}

// siteLabel is the site as the reduced block's last line names it: its label,
// or its ID when the answer carries no label.
func siteLabel(list *api.FormList, siteID string) string {
	if list.Site != nil && list.Site.Label != "" {
		return OneLine(list.Site.Label)
	}
	return OneLine(siteID)
}

// blockRow is one form the change declared, with the listing's form of the
// same ID, nil when the listing does not hold it (an answer the server is not
// expected to send, handled so the block still prints), and whether the change
// added it.
type blockRow struct {
	declared api.DeclaredForm
	form     *api.Form
	added    bool
}

// blockRows are the change's declared forms in label order, then ID order, as
// raw bytes, each joined by ID to the first listing form with that ID.
func blockRows(change *api.FormsChange, listing []api.Form) []blockRow {
	rows := make([]blockRow, len(change.Declared))
	for i, declared := range change.Declared {
		rows[i] = blockRow{
			declared: declared,
			added:    slices.ContainsFunc(change.Added, func(f api.ChangedForm) bool { return f.ID == declared.ID }),
		}
		if at := slices.IndexFunc(listing, func(f api.Form) bool { return f.ID == declared.ID }); at >= 0 {
			rows[i].form = &listing[at]
		}
	}
	slices.SortStableFunc(rows, func(a, b blockRow) int {
		return cmp.Or(strings.Compare(a.declared.Label, b.declared.Label), strings.Compare(a.declared.ID, b.declared.ID))
	})
	return rows
}

// address is the row's destination address as the server sent it, and false
// for a destination that is the login address or that the server no longer
// holds, neither of which a confirmation mail goes to.
func (r blockRow) address() (string, bool) {
	to := r.declared.To
	if to == nil || to.LoginAddress {
		return "", false
	}
	return to.Address, true
}

// cells are the row's cells: the label, the destination (empty for one the
// server no longer holds), in the full block the state word (empty for a form
// the listing lacks), and the mark of a form the change added.
func (r blockRow) cells(withState bool) []string {
	destination := ""
	if to := r.declared.To; to != nil {
		destination = changeDestination(*to)
	}
	cells := []string{OneLine(r.declared.Label), destination}
	if withState {
		state := ""
		if r.form != nil {
			state = formStateWord(r.form.State)
		}
		cells = append(cells, state)
	}
	added := ""
	if r.added {
		added = i18n.T("forms.block_new")
	}
	return append(cells, added)
}

// changeDestination is a change's destination as the block shows it: the
// words for the login address, or the address.
func changeDestination(to api.ChangeDestination) string {
	if to.LoginAddress {
		return i18n.T("forms.login_address")
	}
	return OneLine(to.Address)
}

// layoutRows lays the rows out as `forms list` lays its table out: each column
// as wide as its widest cell by display width, cells joined by columnGap, each
// row indented. Trailing empty cells are dropped and the last cell left is not
// padded, so no line ends in whitespace; an empty cell before it is padded
// like any other, so the columns after it stay in line.
func layoutRows(rows [][]string) []string {
	var widths []int
	for _, row := range rows {
		for i, cell := range row {
			if i == len(widths) {
				widths = append(widths, 0)
			}
			widths[i] = max(widths[i], i18n.Width(cell))
		}
	}
	lines := make([]string, len(rows))
	for i, row := range rows {
		last := len(row) - 1
		for last > 0 && row[last] == "" {
			last--
		}
		cells := make([]string, last+1)
		for j := range last {
			cells[j] = i18n.Pad(row[j], widths[j])
		}
		cells[last] = row[last]
		lines[i] = rowIndent + strings.Join(cells, columnGap)
	}
	return lines
}

// printFull prints the full block: each row with what the change did to its
// form under it, then the lines after the rows.
func printFull(out io.Writer, change *api.FormsChange, rows []blockRow, kind BlockKind) {
	cells := make([][]string, len(rows))
	for i, r := range rows {
		cells[i] = r.cells(true)
	}

	fmt.Fprintln(out, i18n.T("forms.block_heading"))
	// The addresses whose confirmation lines were printed under an earlier row.
	mailedAbove := map[string]bool{}
	for i, line := range layoutRows(cells) {
		fmt.Fprintln(out, line)
		for _, note := range rowNotes(change, rows[i], mailedAbove) {
			fmt.Fprintln(out, noteIndent+note)
		}
	}
	printClosing(out, change, kind)
}

// rowNotes are the lines under a row of the full block, in order: the
// destination the change replaced, whatever the form's state; the
// confirmation mail the change prompted to the row's address, only while the
// form is still waiting, under the first waiting row with that address, later
// waiting rows pointing up at it; and the form's state line when it is not
// ready and no confirmation line was printed under the row. A form no longer
// waiting (its address confirmed or declined before the block was read, say)
// gets no confirmation line, since the lines would contradict the state beside
// them. Each row is judged on its own state, so a row that is not waiting
// never points up at lines printed for another. A form the listing lacks has
// nothing under it, since what it holds now is unknown.
func rowNotes(change *api.FormsChange, r blockRow, mailedAbove map[string]bool) []string {
	if r.form == nil {
		return nil
	}
	var notes []string
	at := slices.IndexFunc(change.DestinationChanged, func(d api.DestinationChange) bool { return d.Form.ID == r.declared.ID })
	if at >= 0 {
		if from := change.DestinationChanged[at].From; from != nil {
			if from.LoginAddress {
				notes = append(notes, i18n.T("forms.block_mailed_login_address"))
			} else {
				notes = append(notes, i18n.Tf("forms.block_mailed_address", OneLine(from.Address)))
			}
		}
	}

	confirmed := false
	if address, ok := r.address(); ok && r.form.State == "waiting" {
		if mailedAbove[address] {
			notes = append(notes, i18n.T("forms.block_posts_stored_see_above"))
			confirmed = true
		} else if lines := confirmationLines(change, address); len(lines) > 0 {
			notes = append(notes, lines...)
			mailedAbove[address] = true
			confirmed = true
		}
	}
	if !confirmed && r.form.State != "ready" {
		if line, ok := stateLine(*r.form); ok {
			notes = append(notes, line)
		}
	}
	return notes
}

// confirmationLines are the lines for the confirmation mail the change
// prompted to address, by the first entry for that address, compared byte for
// byte. A failed mail, a mail dropped unsent, a status this CLI does not know
// and an address with no entry have none, and the row then falls back to its
// state line. rowNotes asks for them under a waiting row only.
func confirmationLines(change *api.FormsChange, address string) []string {
	at := slices.IndexFunc(change.Confirmations, func(c api.ChangeConfirmation) bool { return c.Address == address })
	if at < 0 {
		return nil
	}
	shown := OneLine(address)
	entry := change.Confirmations[at]
	switch entry.Status {
	case "sent":
		return []string{
			i18n.Tf("forms.block_confirm_sent", shown),
			i18n.Tf("forms.block_confirm_spam", shown),
			i18n.Tf("forms.block_posts_stored", shown),
		}
	case "sending":
		return []string{
			i18n.Tf("forms.block_confirm_sending", shown),
			OneADayLine(address),
			i18n.Tf("forms.block_confirm_spam", shown),
			i18n.Tf("forms.block_posts_stored", shown),
		}
	case "queued":
		return []string{
			QueuedLine(address, QueuedReason(entry.Reason, entry.NotBefore, address)),
			i18n.Tf("forms.block_posts_stored", shown),
		}
	case "after_notice":
		return []string{
			i18n.Tf("forms.block_confirm_after_notice", shown),
			i18n.Tf("forms.block_posts_stored", shown),
		}
	}
	return nil
}

// printReduced prints the block of a deploy that another one has overtaken:
// the rows without states and with nothing under them, the lines after the
// rows, and the line naming the site another deploy has gone live on.
func printReduced(out io.Writer, change *api.FormsChange, rows []blockRow, kind BlockKind, site string) {
	cells := make([][]string, len(rows))
	for i, r := range rows {
		cells[i] = r.cells(false)
	}
	fmt.Fprintln(out, i18n.T("forms.block_heading"))
	for _, line := range layoutRows(cells) {
		fmt.Fprintln(out, line)
	}
	printClosing(out, change, kind)
	fmt.Fprintln(out, i18n.Tf("forms.block_overtaken", site))
}

// printClosing prints the lines after the rows: the `!` lines for each form
// the change stopped declaring, in label order, then ID order, and the line
// about the account notice.
func printClosing(out io.Writer, change *api.FormsChange, kind BlockKind) {
	gone := slices.Clone(change.NoLongerDeclared)
	slices.SortStableFunc(gone, func(a, b api.ChangedForm) int {
		return cmp.Or(strings.Compare(a.Label, b.Label), strings.Compare(a.ID, b.ID))
	})
	for _, form := range gone {
		if kind == RollbackBlock {
			fmt.Fprintln(out, i18n.Tf("forms.block_not_declared_by", OneLine(form.Label), OneLine(change.DeployID)))
			continue
		}
		fmt.Fprintln(out, i18n.Tf("forms.block_no_longer_declared", OneLine(form.Label)))
		fmt.Fprintln(out, rowIndent+i18n.T("forms.block_check_build"))
	}

	if change.Notice == nil {
		return
	}
	switch *change.Notice {
	case "sent":
		fmt.Fprintln(out, i18n.T("forms.block_notice_sent"))
	case "sending":
		fmt.Fprintln(out, i18n.T("forms.block_notice_sending"))
	case "gathered":
		fmt.Fprintln(out, i18n.T("forms.block_notice_gathered"))
	}
}

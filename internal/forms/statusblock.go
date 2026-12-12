package forms

import (
	"fmt"
	"io"

	"github.com/kamakiri-labs/kamakiri/internal/api"
	"github.com/kamakiri-labs/kamakiri/internal/i18n"
)

// PrintSiteForms prints the Forms block of the `kamakiri status` page from
// list, the listing of the site with ID siteID. It prints nothing when the
// listing holds no form and counts no post to a name the site has no form
// for. Otherwise it prints an empty line, so the block does not read as part
// of the page's label column or of the table above it, then the heading and
// one row per form in the server's order: its label, its destination, its
// state word and its stored count, laid out as the deploy's Forms block lays
// its rows out. Under a row whose form is not ready comes the form's state
// line, when its state has one. After the rows come the line summing the
// posts the listed forms refused in the last 14 days, when there were any,
// and the line counting the posts that named no form of the site, naming the
// site by the answer's label, or by siteID when the answer carries none.
//
// The block is the same whatever the key, and a destination that is the login
// address is shown in words. A form that is not ready is reported, not
// failed: the block never changes the page's outcome, so it returns nothing.
// Every string from the server goes through OneLine.
func PrintSiteForms(out io.Writer, list *api.FormList, siteID string) {
	unknown, anyUnknown := unknownNamesLine(list, siteID)
	if len(list.Forms) == 0 && !anyUnknown {
		return
	}

	cells := make([][]string, len(list.Forms))
	refused := 0
	for i, form := range list.Forms {
		cells[i] = []string{
			OneLine(form.Label),
			destination(form.To),
			formStateWord(form.State),
			i18n.Tf("forms.status_stored", form.Stored.Total),
		}
		refused += form.Refused.Total
	}

	fmt.Fprintln(out)
	fmt.Fprintln(out, i18n.T("forms.block_heading"))
	for i, line := range layoutRows(cells) {
		fmt.Fprintln(out, line)
		if form := list.Forms[i]; form.State != "ready" {
			if note, ok := stateLine(form); ok {
				fmt.Fprintln(out, noteIndent+note)
			}
		}
	}
	if refused > 0 {
		fmt.Fprintln(out, rowIndent+i18n.Tf("forms.status_refused", refused))
	}
	if anyUnknown {
		fmt.Fprintln(out, rowIndent+unknown)
	}
}

// unknownNamesLine is the line counting the posts of the last 14 days that
// named no form of the listed site, and false when the listing counts none or
// carries no count, as the account-wide listing does. The site is named by
// the answer's label, or by fallback when the answer carries none.
func unknownNamesLine(list *api.FormList, fallback string) (string, bool) {
	if list.UnknownNames == nil || list.UnknownNames.Total <= 0 {
		return "", false
	}
	total, site := list.UnknownNames.Total, siteLabel(list, fallback)
	if total == 1 {
		return i18n.Tf("forms.unknown_names_one", total, site), true
	}
	return i18n.Tf("forms.unknown_names_many", total, site), true
}

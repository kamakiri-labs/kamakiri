package forms

import (
	"bytes"
	"testing"

	"github.com/kamakiri-labs/kamakiri/internal/api"
	"github.com/kamakiri-labs/kamakiri/internal/i18n"
)

// Every Japanese entry of the status block is formatted with its arguments and
// read whole, so a heading left in English, a verb out of place or a command
// lost from a line shows.
func TestPrintSiteFormsInJapanese(t *testing.T) {
	i18n.Load("ja")
	t.Cleanup(func() { i18n.Load(testLang) })

	site := &api.LabeledSite{ID: blockSiteID, Label: "toto.com"}
	printSiteForms := func(list *api.FormList) string {
		var out bytes.Buffer
		PrintSiteForms(&out, list, blockSiteID)
		return out.String()
	}

	t.Run("the contract's example", func(t *testing.T) {
		contact := listed("f_7Hq2xK9pLm", "toto.com/contact", "declined", listedTo("info@toto.com", "declined"))
		contact.Stored.Total = 3
		contact.Refused = api.FormRefused{Total: 4, ByReason: map[string]int{"foreign_origin": 4}}
		newsletter := listed("f_3Wd8nB5kQs", "toto.com/newsletter", "ready", listedLogin)
		newsletter.Stored.Total = 12
		old := listed("f_9Pm4wQ2zRt", "toto.com/old-contact", "not_declared", listedTo("info@toto.com", "confirmed"))
		old.Declared = false
		old.Stored.Total = 2
		old.Refused = api.FormRefused{Total: 2, ByReason: map[string]int{"not_declared": 2}}
		list := &api.FormList{
			Forms:        []api.Form{contact, newsletter, old},
			Site:         site,
			UnknownNames: &api.FormRefused{Total: 2, ByReason: map[string]int{"contact-us": 2}},
		}

		out := printSiteForms(list)
		want := "\nフォーム:\n" +
			"  toto.com/contact      info@toto.com     拒否済み      保存3件\n" +
			"    info@toto.com が受信を拒否したため、送信は保存されますがメールでは届けられません。to= に別のアドレスを指定してデプロイしてください。\n" +
			"  toto.com/newsletter   ログインアドレス  受信・送信可  保存12件\n" +
			"  toto.com/old-contact  info@toto.com     宣言なし      保存2件\n" +
			"    このフォームは toto.com の公開中のデプロイで宣言されなくなったため、送信を受け付けません。保存済みの送信は、受信から14日が経つまで保存されます。\n" +
			"  これらのフォームで受け付けなかった送信（過去14日間）: 6件。理由を確認するには、ログインキーで `kamakiri forms show <form>` を実行してください。\n" +
			"  過去14日間に toto.com へ送られた2件の送信は、サイトにないフォーム名を指定していました (/_kamakiri/forms/<name>)。ページのフォームのアクションを確認してください。\n"
		if out != want {
			t.Errorf("out =\n%s\nwant:\n%s\n(quoted: %q)", out, want, out)
		}
	})
	t.Run("one post to an unknown name", func(t *testing.T) {
		list := &api.FormList{
			Site:         site,
			UnknownNames: &api.FormRefused{Total: 1, ByReason: map[string]int{"contact-us": 1}},
		}

		out := printSiteForms(list)
		want := "\nフォーム:\n" +
			"  過去14日間に toto.com へ送られた1件の送信は、サイトにないフォーム名を指定していました (/_kamakiri/forms/<name>)。ページのフォームのアクションを確認してください。\n"
		if out != want {
			t.Errorf("out =\n%s\nwant:\n%s\n(quoted: %q)", out, want, out)
		}
	})
}

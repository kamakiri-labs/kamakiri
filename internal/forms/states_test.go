package forms

import "testing"

// The JST rendering drops the seconds and reads null or unparseable text as no time.
func TestTimeInJST(t *testing.T) {
	for _, tc := range []struct {
		iso  string
		want string
		ok   bool
	}{
		{"2026-11-25T01:15:10Z", "2026-11-25 at 10:15 JST", true},
		{"2026-11-25T01:15:59Z", "2026-11-25 at 10:15 JST", true},
		{"2026-11-25T15:00:00Z", "2026-11-26 at 00:00 JST", true},
		{"2026-11-25T10:15:00+09:00", "2026-11-25 at 10:15 JST", true},
		{"2026-11-25 01:15:10", "", false},
		{"", "", false},
	} {
		got, ok := TimeInJST(&tc.iso)
		if got != tc.want || ok != tc.ok {
			t.Errorf("TimeInJST(%q) = %q, %v; want %q, %v", tc.iso, got, ok, tc.want, tc.ok)
		}
	}
	if got, ok := TimeInJST(nil); got != "" || ok {
		t.Errorf("TimeInJST(nil) = %q, %v; want \"\", false", got, ok)
	}
}

//go:build !testhooks

package forms

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// A build without the testhooks tag, which is what a user runs, posts to the
// test URL over https even when the environment names an edge.
func TestTestHookIgnoredWithoutTag(t *testing.T) {
	setUpTest(t)
	var edgeHits atomic.Int32
	edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { edgeHits.Add(1) }))
	t.Cleanup(edge.Close)
	t.Setenv(EnvTestEdge, strings.TrimPrefix(edge.URL, "http://"))
	s := newSite(t, false, okSite)
	client := testClient(testForm(), testState("stored"), mailedTo("info@toto.com"))

	out, err := runTest(t, client, "toto.com/contact")
	if err != nil {
		t.Fatalf("error = %v", err)
	}
	assertOut(t, out, postingLine+storedLine+successLine+mailedLines)
	if n := edgeHits.Load(); n != 0 {
		t.Errorf("edge saw %d requests, want none", n)
	}
	for _, r := range s.requests() {
		if !r.tls || r.host != "toto.com" {
			t.Errorf("%s %s went to %s (TLS %v), want toto.com over https", r.method, r.uri, r.host, r.tls)
		}
	}
}

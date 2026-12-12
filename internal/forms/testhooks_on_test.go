//go:build testhooks

package forms

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// edge stands for the local edge the hook names: a plain-HTTP server that
// records each request it gets.
func newEdge(t *testing.T, handle http.HandlerFunc) (addr string, requests func() []siteRequest) {
	t.Helper()
	var mu sync.Mutex
	var reqs []siteRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reqs = append(reqs, siteRequest{method: r.Method, uri: r.RequestURI, host: r.Host, header: r.Header.Clone(), tls: r.TLS != nil})
		mu.Unlock()
		handle(w, r)
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://"), func() []siteRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]siteRequest(nil), reqs...)
	}
}

// In a testhooks build the post and each request of the success fetch go to
// the edge over plain HTTP, with the Host and the Origin of the URL as
// written, and a relative Location is resolved against that URL, never
// against the edge's address.
func TestTestHookSendsToTheEdge(t *testing.T) {
	setUpTest(t)
	swap(t, &siteTransport, nil)
	addr, edgeRequests := newEdge(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" && r.RequestURI == "/thanks" {
			w.Header().Set("Location", "/thanks/")
			w.WriteHeader(http.StatusMovedPermanently)
		}
	})
	t.Setenv(EnvTestEdge, addr)
	f := testForm()
	f.SuccessPath = ptr("/thanks")
	client := testClient(f, testState("stored"), mailedTo("info@toto.com"))

	out, err := runTest(t, client, "toto.com/contact")
	if err != nil {
		t.Fatalf("error = %v", err)
	}
	assertOut(t, out, postingLine+storedLine+"✓ success page answers 200: https://toto.com/thanks\n"+mailedLines)

	reqs := edgeRequests()
	if len(reqs) != 3 {
		t.Fatalf("edge saw %d requests, want the post and two fetches", len(reqs))
	}
	post := reqs[0]
	if post.method != "POST" || post.uri != "/_kamakiri/forms/contact" || post.host != "toto.com" || post.tls {
		t.Errorf("post = %s %s to %s (TLS %v), want POST /_kamakiri/forms/contact to toto.com over plain HTTP", post.method, post.uri, post.host, post.tls)
	}
	if got := post.header.Get("Origin"); got != "https://toto.com" {
		t.Errorf("Origin = %q, want https://toto.com", got)
	}
	if got := post.header.Get("Kamakiri-Forms-Test"); got != testToken {
		t.Errorf("the post does not carry the token")
	}
	for i, want := range []string{"/thanks", "/thanks/"} {
		if r := reqs[i+1]; r.method != "GET" || r.uri != want || r.host != "toto.com" {
			t.Errorf("fetch %d = %s %s to %s, want GET %s to toto.com", i, r.method, r.uri, r.host, want)
		}
	}
}

// The hook changes where requests go, never what is judged: the https check
// and the redirect rule still read the URLs as written.
func TestTestHookKeepsTheChecksOnTheURLsAsWritten(t *testing.T) {
	t.Run("a plain-HTTP test URL", func(t *testing.T) {
		setUpTest(t)
		swap(t, &siteTransport, nil)
		addr, edgeRequests := newEdge(t, okSite)
		t.Setenv(EnvTestEdge, addr)
		client := testClient(testForm())
		client.started = started("http://toto.com/_kamakiri/forms/contact")

		out, err := runTest(t, client, "toto.com/contact")
		assertReported(t, err)
		assertOut(t, out, "Posting a test submission to http://toto.com/_kamakiri/forms/contact\n"+notHTTPSLine)
		if n := len(edgeRequests()); n != 0 {
			t.Errorf("edge saw %d requests, want none", n)
		}
	})

	t.Run("a redirect off the site", func(t *testing.T) {
		setUpTest(t)
		swap(t, &siteTransport, nil)
		addr, edgeRequests := newEdge(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "GET" {
				http.Redirect(w, r, "http://toto.com/thanks/", http.StatusFound)
			}
		})
		t.Setenv(EnvTestEdge, addr)
		client := testClient(testForm(), testState("stored"), mailedTo("info@toto.com"))

		out, err := runTest(t, client, "toto.com/contact")
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		assertOut(t, out, postingLine+storedLine+
			"! the success page https://toto.com/thanks/ answered 302. Check success= in your _forms.\n"+mailedLines)
		if n := len(edgeRequests()); n != 2 {
			t.Errorf("edge saw %d requests, want the post and one fetch", n)
		}
	})
}

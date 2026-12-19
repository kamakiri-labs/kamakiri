package deploy

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/kamakiri-labs/kamakiri/internal/api"
	"github.com/kamakiri-labs/kamakiri/internal/core"
	"github.com/kamakiri-labs/kamakiri/internal/formsfile"
	"github.com/kamakiri-labs/kamakiri/internal/freshness"
	"github.com/kamakiri-labs/kamakiri/internal/headers"
	"github.com/kamakiri-labs/kamakiri/internal/i18n"
	"github.com/kamakiri-labs/kamakiri/internal/redirects"
)

// The catalog is pinned to English so the assertions below hold whatever locale
// the suite runs under: the API error copy they match on renders from the
// message catalog. Load rather than Setup: nothing here reports which language
// is in force, only renders in it.
//
// KAMAKIRI_API_KEY is cleared for a reason of its own: it outranks the
// credentials file, so on a machine that exports it a test that writes a key
// into its own config home would still load the developer's. There is no
// *testing.T here, hence os.Unsetenv rather than t.Setenv.
func TestMain(m *testing.M) {
	i18n.Load("en")
	os.Unsetenv(core.EnvAPIKey)
	os.Exit(m.Run())
}

// mockClient tells apart the two reasons Run reads the site. Every GetSite
// before Deploy is the pre-read that sets a directory's size limit, answered by
// preReadFn and recorded in preReads; every one after it is a freshness poll,
// answered by getSiteFn and counted in polls. Kept apart, a test can pin "read
// once before the upload, never polled" without one answer standing in for the
// other.
type mockClient struct {
	deployFn  func(config []byte, tarball io.Reader) (*api.DeployResult, error)
	getSiteFn func(id string) (*api.Site, error)
	// preReadFn left nil answers a site with no quota block, which is what an
	// older server returns, so the size check falls back to MaxTotalSize.
	preReadFn func(id string) (*api.Site, error)

	// siteFormsFn left nil answers a listing with no change, which prints no
	// Forms block, so a test about anything else sees no Forms output.
	siteFormsFn   func(siteID string, change int64) (*api.FormList, error)
	listDeploysFn func(siteID string) ([]api.Deploy, error)

	deployed       bool
	preReads       []string
	polls          int
	siteFormsCalls []siteFormsCall
	listDeploys    int
}

// siteFormsCall is one SiteForms request a run made.
type siteFormsCall struct {
	siteID string
	change int64
}

func (m *mockClient) Deploy(config []byte, tarball io.Reader) (*api.DeployResult, error) {
	m.deployed = true
	return m.deployFn(config, tarball)
}

func (m *mockClient) SiteForms(siteID string, change int64) (*api.FormList, error) {
	m.siteFormsCalls = append(m.siteFormsCalls, siteFormsCall{siteID, change})
	if m.siteFormsFn == nil {
		return &api.FormList{}, nil
	}
	return m.siteFormsFn(siteID, change)
}

func (m *mockClient) ListDeploys(siteID string) ([]api.Deploy, error) {
	m.listDeploys++
	if m.listDeploysFn == nil {
		return nil, errors.New("ListDeploys: no mock configured")
	}
	return m.listDeploysFn(siteID)
}

func (m *mockClient) GetSite(id string) (*api.Site, error) {
	if !m.deployed {
		m.preReads = append(m.preReads, id)
		if m.preReadFn == nil {
			return &api.Site{ID: id}, nil
		}
		return m.preReadFn(id)
	}
	m.polls++
	if m.getSiteFn == nil {
		return nil, errors.New("GetSite: no mock configured")
	}
	return m.getSiteFn(id)
}

// assertReadOnceBeforeDeploy checks the run read the linked site exactly once,
// before any upload, and made no further reads.
func assertReadOnceBeforeDeploy(t *testing.T, m *mockClient) {
	t.Helper()
	if len(m.preReads) != 1 || m.preReads[0] != "site123" {
		t.Errorf("site reads before Deploy = %q, want exactly one, of site123", m.preReads)
	}
	if m.polls != 0 {
		t.Errorf("site reads after Deploy = %d, want none on this path", m.polls)
	}
}

// flunkGetSite fails the test if GetSite is called at all. As getSiteFn it
// forbids the freshness wait's polls; as preReadFn, the read before packing.
func flunkGetSite(t *testing.T) func(string) (*api.Site, error) {
	t.Helper()
	return func(string) (*api.Site, error) {
		t.Error("GetSite should not be called on this path")
		return nil, errors.New("flunk")
	}
}

func freshSite(url string) *api.Site {
	return &api.Site{Freshness: &api.Freshness{State: "fresh", LiveURL: url}}
}

func blockedSite(bs ...api.Blocker) *api.Site {
	return &api.Site{Freshness: &api.Freshness{State: "blocked", Blockers: bs}}
}

func setupCredentials(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := core.SaveCredentials("kk_live_test", "test@example.com"); err != nil {
		t.Fatal(err)
	}
}

func setupProject(t *testing.T) {
	t.Helper()
	if err := core.SaveProject(&core.ProjectConfig{Version: 1, Kind: "pages", ID: "site123"}); err != nil {
		t.Fatal(err)
	}
}

func createFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
}

// TestDeployHappyPath drives the wait from pending to fresh and pins the
// ordering: the deploy id lands before the wait's own lines, and "✓ live" only
// on fresh. It really sleeps one 2s poll cadence, since the exported Wait takes
// no schedule.
func TestDeployHappyPath(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)

	dir := filepath.Join(".", "dist")
	os.MkdirAll(dir, 0755)
	createFiles(t, dir, map[string]string{
		"index.html": "<html>hello</html>",
		"style.css":  "body {}",
	})

	calls := 0
	client := &mockClient{
		deployFn: func(config []byte, tarball io.Reader) (*api.DeployResult, error) {
			if !strings.Contains(string(config), "site123") {
				t.Errorf("config missing site ID: %s", config)
			}
			if _, err := io.ReadAll(tarball); err != nil {
				t.Errorf("reading tarball: %v", err)
			}
			return &api.DeployResult{
				URL:      "https://shop.example.com",
				DeployID: "20260401-120000-000",
			}, nil
		},
		getSiteFn: func(id string) (*api.Site, error) {
			if id != "site123" {
				t.Errorf("GetSite id = %q, want site123 (from local config)", id)
			}
			calls++
			if calls == 1 {
				return &api.Site{Freshness: &api.Freshness{
					State:   "pending",
					Pending: []api.PendingTarget{{Axis: "edge"}},
				}}, nil
			}
			return freshSite("https://shop.example.com"), nil
		},
	}

	var stdout bytes.Buffer
	if err := Run(client, dir, false, &stdout, io.Discard); err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	out := stdout.String()

	// The run's whole narrative, compared as one block. Every line of it is a
	// separate catalog lookup, and a substring check on one phrase passes just as
	// happily when a neighbouring line reads the wrong key or the lines swap
	// order. Only the measured upload duration and the tarball's compressed size
	// are masked, since neither is the same twice.
	masked := regexp.MustCompile(`\(\d+\.\d+s\)`).ReplaceAllString(out, "(Ns)")
	masked = regexp.MustCompile(`\(\d+\.\d+ KB\)`).ReplaceAllString(masked, "(N KB)")
	wantBlock := "Uploading 2 files (N KB)... done (Ns).\n" +
		"Deploying...\n" +
		"\n" +
		"Deploy: 20260401-120000-000\n" +
		"  ⧗ publishing…\n" +
		"✓ live: https://shop.example.com\n"
	if masked != wantBlock {
		t.Errorf("deploy narrative =\n%q\nwant:\n%q", masked, wantBlock)
	}

	if len(client.preReads) != 1 || client.preReads[0] != "site123" {
		t.Errorf("site reads before Deploy = %q, want exactly one, of site123", client.preReads)
	}
	if client.polls == 0 {
		t.Error("GetSite was not called on the wait path")
	}
}

// A terminal flush block still leaves the user the deploy id, and must never
// print "✓ live".
func TestDeployBlockedExitsWithEntry(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)

	dir := filepath.Join(".", "dist")
	os.MkdirAll(dir, 0755)
	createFiles(t, dir, map[string]string{"index.html": "<html></html>"})

	client := &mockClient{
		deployFn: func(_ []byte, tarball io.Reader) (*api.DeployResult, error) {
			io.ReadAll(tarball)
			return &api.DeployResult{URL: "https://shop.example.com", DeployID: "20260401-120000-000"}, nil
		},
		getSiteFn: func(string) (*api.Site, error) {
			return blockedSite(api.Blocker{
				Provider: "webaccel", Host: "shop.example.com", Reason: "credentials_rejected",
			}), nil
		},
	}

	var stdout bytes.Buffer
	err := Run(client, dir, false, &stdout, io.Discard)
	if !errors.Is(err, freshness.ErrFlushBlocked) {
		t.Fatalf("Run() err = %v, want ErrFlushBlocked", err)
	}
	out := stdout.String()
	if !strings.Contains(out, "Deploy: 20260401-120000-000") {
		t.Errorf("trailer must print before the wait, even on a blocked exit: %q", out)
	}
	if !strings.Contains(out, "✗ Deployed, but the WebAccel cache was not flushed: the stored credentials were rejected.") {
		t.Errorf("output missing the blocked entry: %q", out)
	}
	if !strings.Contains(out, "Run kamakiri cdn credentials to update them") {
		t.Errorf("output missing the remediation line: %q", out)
	}
	if strings.Contains(out, "✓ live") {
		t.Errorf("a blocked deploy must not report live: %q", out)
	}
}

// --no-wait must not poll, and its URL echo names the site's address without
// claiming the site is live.
func TestDeployNoWait(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)

	dir := filepath.Join(".", "dist")
	os.MkdirAll(dir, 0755)
	createFiles(t, dir, map[string]string{"index.html": "<html></html>"})

	client := &mockClient{
		deployFn: func(_ []byte, tarball io.Reader) (*api.DeployResult, error) {
			io.ReadAll(tarball)
			return &api.DeployResult{URL: "https://shop.example.com", DeployID: "20260401-120000-000"}, nil
		},
		getSiteFn: flunkGetSite(t),
	}

	var stdout bytes.Buffer
	if err := Run(client, dir, true, &stdout, io.Discard); err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	out := stdout.String()
	if !strings.Contains(out, "Deploying... queued (--no-wait).") {
		t.Errorf("output missing 'queued (--no-wait)': %q", out)
	}
	if !strings.Contains(out, "Deploy: 20260401-120000-000") {
		t.Errorf("output missing deploy ID: %q", out)
	}
	if !strings.Contains(out, "→ https://shop.example.com") {
		t.Errorf("output missing the URL echo: %q", out)
	}
	if !strings.Contains(out, "Publishing continues in the background; check kamakiri status.") {
		t.Errorf("output missing the converging clause: %q", out)
	}
	if strings.Contains(out, "Cache purged.") {
		t.Errorf("output should NOT contain 'Cache purged.': %q", out)
	}
	assertReadOnceBeforeDeploy(t, client)
}

func TestDeployUploadFailureSkipsWait(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)

	dir := filepath.Join(".", "dist")
	os.MkdirAll(dir, 0755)
	createFiles(t, dir, map[string]string{"index.html": "<html></html>"})

	want := errors.New("connection refused")
	client := &mockClient{
		deployFn: func(_ []byte, _ io.Reader) (*api.DeployResult, error) {
			return nil, want
		},
		getSiteFn: flunkGetSite(t),
	}

	var stdout bytes.Buffer
	if err := Run(client, dir, false, &stdout, io.Discard); err == nil {
		t.Fatal("Run() expected error, got nil")
	}
	if got, want := maskUpload(stdout.String()), "Uploading 1 file (N KB)... \n"; got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
	assertReadOnceBeforeDeploy(t, client)
}

func TestDeployArchiveUploadFailureEndsTheLine(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)

	archivePath := filepath.Join(".", "dist.tar.gz")
	if err := os.WriteFile(archivePath, []byte("fake tarball content"), 0644); err != nil {
		t.Fatal(err)
	}

	client := &mockClient{
		deployFn: func(_ []byte, _ io.Reader) (*api.DeployResult, error) {
			return nil, errors.New("connection refused")
		},
		getSiteFn: flunkGetSite(t),
	}

	var stdout bytes.Buffer
	if err := Run(client, archivePath, false, &stdout, io.Discard); err == nil {
		t.Fatal("Run() expected error, got nil")
	}
	if got, want := maskUpload(stdout.String()), "Uploading dist.tar.gz (N KB)... \n"; got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
}

func TestDeployArchive(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)

	archivePath := filepath.Join(".", "dist.tar.gz")
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	gw.Write([]byte("fake tarball content"))
	gw.Close()
	if err := os.WriteFile(archivePath, buf.Bytes(), 0644); err != nil {
		t.Fatal(err)
	}

	client := &mockClient{
		deployFn: func(_ []byte, tarball io.Reader) (*api.DeployResult, error) {
			io.ReadAll(tarball)
			return &api.DeployResult{URL: "https://shop.example.com", DeployID: "20260401-120000-000"}, nil
		},
		getSiteFn: func(string) (*api.Site, error) {
			return freshSite("https://shop.example.com"), nil
		},
	}

	var stdout bytes.Buffer
	if err := Run(client, archivePath, false, &stdout, io.Discard); err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	out := stdout.String()
	if !strings.Contains(out, "Uploading dist.tar.gz") {
		t.Errorf("output missing archive name: %q", out)
	}
	if !strings.Contains(out, "✓ live: https://shop.example.com") {
		t.Errorf("output missing the live milestone: %q", out)
	}
}

func TestDeployNotLoggedIn(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	client := &mockClient{
		deployFn: func(_ []byte, _ io.Reader) (*api.DeployResult, error) {
			t.Error("Deploy should not be called")
			return nil, nil
		},
		getSiteFn: flunkGetSite(t),
		preReadFn: flunkGetSite(t),
	}

	var stdout bytes.Buffer
	err := Run(client, ".", false, &stdout, io.Discard)
	if err == nil {
		t.Fatal("Run() expected error, got nil")
	}
	if !strings.Contains(err.Error(), "not logged in") {
		t.Errorf("error = %q, want 'not logged in'", err.Error())
	}
}

func TestDeployNoConfig(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)

	client := &mockClient{
		deployFn: func(_ []byte, _ io.Reader) (*api.DeployResult, error) {
			t.Error("Deploy should not be called")
			return nil, nil
		},
		getSiteFn: flunkGetSite(t),
		preReadFn: flunkGetSite(t),
	}

	var stdout bytes.Buffer
	err := Run(client, ".", false, &stdout, io.Discard)
	if err == nil {
		t.Fatal("Run() expected error, got nil")
	}
	if !strings.Contains(err.Error(), "no site linked") {
		t.Errorf("error = %q, want 'no site linked'", err.Error())
	}
}

func TestDeployPathNotFound(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)

	client := &mockClient{
		deployFn: func(_ []byte, _ io.Reader) (*api.DeployResult, error) {
			t.Error("Deploy should not be called")
			return nil, nil
		},
		getSiteFn: flunkGetSite(t),
	}

	var stdout bytes.Buffer
	err := Run(client, "/nonexistent/path", false, &stdout, io.Discard)
	if err == nil {
		t.Fatal("Run() expected error, got nil")
	}
	if !strings.Contains(err.Error(), "path not found") {
		t.Errorf("error = %q, want 'path not found'", err.Error())
	}
	assertReadOnceBeforeDeploy(t, client)
}

func TestDeployUnsupportedFile(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)

	zipPath := filepath.Join(".", "dist.zip")
	if err := os.WriteFile(zipPath, []byte("fake"), 0644); err != nil {
		t.Fatal(err)
	}

	client := &mockClient{
		deployFn: func(_ []byte, _ io.Reader) (*api.DeployResult, error) {
			t.Error("Deploy should not be called")
			return nil, nil
		},
		getSiteFn: flunkGetSite(t),
	}

	var stdout bytes.Buffer
	err := Run(client, zipPath, false, &stdout, io.Discard)
	if err == nil {
		t.Fatal("Run() expected error, got nil")
	}
	if !strings.Contains(err.Error(), "only .tar.gz and .tgz archives are supported") {
		t.Errorf("error = %q, want 'only .tar.gz and .tgz'", err.Error())
	}
	assertReadOnceBeforeDeploy(t, client)
}

func TestDeployEmptyDirectory(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)

	dir := filepath.Join(".", "dist")
	os.MkdirAll(dir, 0755)

	// Only a root dotfile, which the packer skips, so the directory packs to
	// nothing.
	createFiles(t, dir, map[string]string{
		".hidden": "hidden file",
	})

	client := &mockClient{
		deployFn: func(_ []byte, _ io.Reader) (*api.DeployResult, error) {
			t.Error("Deploy should not be called")
			return nil, nil
		},
		getSiteFn: flunkGetSite(t),
	}

	var stdout bytes.Buffer
	err := Run(client, dir, false, &stdout, io.Discard)
	if err == nil {
		t.Fatal("Run() expected error, got nil")
	}
	if !strings.Contains(err.Error(), "directory is empty") {
		t.Errorf("error = %q, want 'directory is empty'", err.Error())
	}
	assertReadOnceBeforeDeploy(t, client)
}

// The directory is scanned before it is packed, and the pack's own walk is
// held to the same refusals because the tree can change in between, so this
// calls the pack step alone to pin the empty-directory refusal it carries.
func TestPrepareDirTarballRefusesAnEmptyDirectory(t *testing.T) {
	dir := t.TempDir()

	info, err := prepareDirTarball(dir, MaxTotalSize)
	if err == nil {
		info.reader.Close()
		t.Fatal("prepareDirTarball() = nil error, want the empty-directory refusal")
	}
	if want := "directory is empty: " + dir; err.Error() != want {
		t.Errorf("prepareDirTarball() error = %q, want %q", err, want)
	}
}

func TestDeployUnauthorized(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)

	dir := filepath.Join(".", "dist")
	os.MkdirAll(dir, 0755)
	createFiles(t, dir, map[string]string{"index.html": "<html></html>"})

	client := &mockClient{
		deployFn: func(_ []byte, _ io.Reader) (*api.DeployResult, error) {
			return nil, &api.ErrorResponse{Code: "unauthorized", Message: "Unauthorized."}
		},
		getSiteFn: flunkGetSite(t),
	}

	var stdout bytes.Buffer
	err := Run(client, dir, false, &stdout, io.Discard)
	if err == nil {
		t.Fatal("Run() expected error, got nil")
	}
	if !strings.Contains(err.Error(), "invalid API key") {
		t.Errorf("error = %q, want 'invalid API key'", err.Error())
	}
	assertReadOnceBeforeDeploy(t, client)
}

func TestDeploySiteNotFound(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)

	dir := filepath.Join(".", "dist")
	os.MkdirAll(dir, 0755)
	createFiles(t, dir, map[string]string{"index.html": "<html></html>"})

	client := &mockClient{
		deployFn: func(_ []byte, _ io.Reader) (*api.DeployResult, error) {
			return nil, &api.ErrorResponse{Code: "site_not_found", Message: "Site not found."}
		},
		getSiteFn: flunkGetSite(t),
	}

	var stdout bytes.Buffer
	err := Run(client, dir, false, &stdout, io.Discard)
	if err == nil {
		t.Fatal("Run() expected error, got nil")
	}
	if !strings.Contains(err.Error(), "site not found") {
		t.Errorf("error = %q, want 'site not found'", err.Error())
	}
	assertReadOnceBeforeDeploy(t, client)
}

// The lint runs after the site read, which it does not stop the deploy from
// making, and before anything is uploaded.
func TestDeployLintsRedirectsBeforeUpload(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)

	dir := filepath.Join(".", "dist")
	os.MkdirAll(dir, 0755)
	createFiles(t, dir, map[string]string{
		"index.html": "<html></html>",
		"_redirects": "/old no-slash-destination\n",
	})

	client := refusingClient(t, nil)

	var stdout bytes.Buffer
	err := Run(client, dir, false, &stdout, io.Discard)
	if want := "_redirects line 1: to must start with /"; err == nil || err.Error() != want {
		t.Errorf("Run() error = %v, want %q", err, want)
	}
	assertReadOnceBeforeDeploy(t, client)
}

func TestDeployIncludesRedirectsAndOmitsConfigKey(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)

	dir := filepath.Join(".", "dist")
	os.MkdirAll(dir, 0755)
	createFiles(t, dir, map[string]string{
		"index.html": "<html></html>",
		"_redirects": "/old/ /new/ 301\n",
	})

	client := &mockClient{
		deployFn: func(config []byte, tarball io.Reader) (*api.DeployResult, error) {
			if strings.Contains(string(config), "redirects") {
				t.Errorf("config should not carry a redirects key: %s", config)
			}
			entries := extractTarballEntries(t, tarball)
			found := false
			for _, name := range entries {
				if name == "_redirects" {
					found = true
				}
			}
			if !found {
				t.Errorf("tarball entries %v missing _redirects (CLI must not strip it)", entries)
			}
			return &api.DeployResult{URL: "https://shop.example.com", DeployID: "20260401-120000-000"}, nil
		},
		getSiteFn: flunkGetSite(t),
	}

	var stdout bytes.Buffer
	if err := Run(client, dir, true, &stdout, io.Discard); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	assertReadOnceBeforeDeploy(t, client)
}

func TestDeployArchiveSkipsLint(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)

	src := t.TempDir()
	createFiles(t, src, map[string]string{
		"index.html": "<html></html>",
		"_redirects": "/old no-slash-destination\n",
	})
	archive := writeArchive(t, src)

	deployed := false
	client := &mockClient{
		deployFn: func(_ []byte, tarball io.Reader) (*api.DeployResult, error) {
			deployed = true
			io.Copy(io.Discard, tarball)
			return &api.DeployResult{URL: "https://shop.example.com", DeployID: "20260401-120000-000"}, nil
		},
		getSiteFn: flunkGetSite(t),
	}

	var stdout bytes.Buffer
	if err := Run(client, archive, true, &stdout, io.Discard); err != nil {
		t.Fatalf("Run(archive) error = %v, want nil (lint skipped for archives)", err)
	}
	if !deployed {
		t.Error("Deploy was not called; the archive lint-skip path did not reach upload")
	}
	assertReadOnceBeforeDeploy(t, client)
}

// The lint runs after the site read and before anything is uploaded.
func TestDeployLintsHeadersBeforeUpload(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)

	dir := filepath.Join(".", "dist")
	os.MkdirAll(dir, 0755)
	createFiles(t, dir, map[string]string{
		"index.html": "<html></html>",
		"_headers":   "/*\n  Set-Cookie: a=b\n",
	})

	client := refusingClient(t, nil)

	var stdout bytes.Buffer
	err := Run(client, dir, false, &stdout, io.Discard)
	if err == nil || !strings.HasPrefix(err.Error(), "_headers line 2: Set-Cookie is not supported") {
		t.Errorf("Run() error = %v, want the line-numbered _headers lint message", err)
	}
	if want := headersLintError(t, dir); err == nil || err.Error() != want {
		t.Errorf("Run() error = %v, want the lint's own %q", err, want)
	}
	assertReadOnceBeforeDeploy(t, client)
}

func TestDeployIncludesHeadersOmitsConfigKeyAndWarnsOnDrop(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)

	dir := filepath.Join(".", "dist")
	os.MkdirAll(dir, 0755)
	createFiles(t, dir, map[string]string{
		"index.html": "<html></html>",
		"_headers":   "/*\n  X-Custom: v\n  Server: leak\n",
	})

	client := &mockClient{
		deployFn: func(config []byte, tarball io.Reader) (*api.DeployResult, error) {
			if strings.Contains(string(config), "headers") {
				t.Errorf("config should not carry a headers key: %s", config)
			}
			entries := extractTarballEntries(t, tarball)
			found := false
			for _, name := range entries {
				if name == "_headers" {
					found = true
				}
			}
			if !found {
				t.Errorf("tarball entries %v missing _headers (CLI must not strip it)", entries)
			}
			return &api.DeployResult{URL: "https://shop.example.com", DeployID: "20260401-120000-000"}, nil
		},
		getSiteFn: flunkGetSite(t),
	}

	var stdout bytes.Buffer
	if err := Run(client, dir, true, &stdout, io.Discard); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if !strings.Contains(stdout.String(), "Server is managed by the platform and was dropped.") {
		t.Errorf("stdout = %q, want the dropped-header warning", stdout.String())
	}
	assertReadOnceBeforeDeploy(t, client)
}

func TestDeployArchiveSkipsHeadersLint(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)

	src := t.TempDir()
	createFiles(t, src, map[string]string{
		"index.html": "<html></html>",
		"_headers":   "/*\n  Set-Cookie: a=b\n",
	})
	archive := writeArchive(t, src)

	deployed := false
	client := &mockClient{
		deployFn: func(_ []byte, tarball io.Reader) (*api.DeployResult, error) {
			deployed = true
			io.Copy(io.Discard, tarball)
			return &api.DeployResult{URL: "https://shop.example.com", DeployID: "20260401-120000-000"}, nil
		},
		getSiteFn: flunkGetSite(t),
	}

	var stdout bytes.Buffer
	if err := Run(client, archive, true, &stdout, io.Discard); err != nil {
		t.Fatalf("Run(archive) error = %v, want nil (lint skipped for archives)", err)
	}
	if !deployed {
		t.Error("Deploy was not called; the archive lint-skip path did not reach upload")
	}
	assertReadOnceBeforeDeploy(t, client)
}

func quotaSite(maxSnapshotBytes int64) *api.Site {
	return &api.Site{ID: "site123", Quota: &api.Quota{MaxSnapshotBytes: maxSnapshotBytes}}
}

// A directory over the plan's per-deploy limit is refused on the machine, before
// anything is uploaded, and the line names the limit the site read gave.
func TestDeployRefusesADirectoryOverThePlanLimit(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)

	dir := filepath.Join(".", "dist")
	os.MkdirAll(dir, 0755)
	createFiles(t, dir, map[string]string{
		"index.html": "<html></html>",
		"big.bin":    strings.Repeat("x", 1<<20),
	})

	client := &mockClient{
		deployFn: func(_ []byte, _ io.Reader) (*api.DeployResult, error) {
			t.Error("Deploy should not be called for a directory over the limit")
			return nil, errors.New("flunk")
		},
		getSiteFn: flunkGetSite(t),
		preReadFn: func(string) (*api.Site, error) { return quotaSite(1 << 20), nil },
	}

	var stdout bytes.Buffer
	err := Run(client, dir, false, &stdout, io.Discard)
	if err == nil {
		t.Fatal("Run() expected the size refusal, got nil")
	}
	if want := "upload exceeds 1 MB limit. Reduce your build output and try again"; err.Error() != want {
		t.Errorf("Run() error = %q, want %q", err.Error(), want)
	}
	if stdout.Len() != 0 {
		t.Errorf("stdout = %q, want nothing: the refusal comes before the upload line", stdout.String())
	}
	assertReadOnceBeforeDeploy(t, client)
}

// A directory under the plan's limit uploads, which a check against the fixed
// ceiling alone would also allow; together with the refusal above it shows the
// limit comes from the site read.
func TestDeployUploadsADirectoryUnderThePlanLimit(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)

	dir := filepath.Join(".", "dist")
	os.MkdirAll(dir, 0755)
	createFiles(t, dir, map[string]string{"index.html": strings.Repeat("x", 1024)})

	client := &mockClient{
		deployFn: func(_ []byte, tarball io.Reader) (*api.DeployResult, error) {
			io.Copy(io.Discard, tarball)
			return &api.DeployResult{URL: "https://shop.example.com", DeployID: "20260401-120000-000"}, nil
		},
		getSiteFn: flunkGetSite(t),
		preReadFn: func(string) (*api.Site, error) { return quotaSite(1024), nil },
	}

	var stdout bytes.Buffer
	if err := Run(client, dir, true, &stdout, io.Discard); err != nil {
		t.Fatalf("Run() error = %v, want nil at exactly the limit", err)
	}
	if !client.deployed {
		t.Error("Deploy was not called for a directory at the limit")
	}
	assertReadOnceBeforeDeploy(t, client)
}

// When the site read yields no usable limit, the deploy goes ahead against the
// fixed ceiling rather than failing: the server applies the plan's limit to the
// upload either way. A zero or negative limit is treated as absent, since a
// quota block without the field decodes to zero.
func TestDeployFallsBackToTheFixedCeiling(t *testing.T) {
	cases := []struct {
		name string
		read func(string) (*api.Site, error)
	}{
		{"read fails in transport", func(string) (*api.Site, error) { return nil, errors.New("connection refused") }},
		{"read gets a 500", func(string) (*api.Site, error) {
			return nil, errors.New(i18n.Tf("api.err_server_returned", 500))
		}},
		{"read gets a coded 5xx", func(string) (*api.Site, error) {
			return nil, &api.ErrorResponse{Code: "internal_error", Message: "Internal server error."}
		}},
		{"read is forbidden", func(string) (*api.Site, error) {
			return nil, &api.ErrorResponse{Code: "forbidden", Message: "You do not own this site."}
		}},
		{"no quota block", func(string) (*api.Site, error) { return &api.Site{ID: "site123"}, nil }},
		{"zero limit", func(string) (*api.Site, error) { return quotaSite(0), nil }},
		{"negative limit", func(string) (*api.Site, error) { return quotaSite(-1), nil }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			setupCredentials(t)
			setupProject(t)

			dir := filepath.Join(".", "dist")
			os.MkdirAll(dir, 0755)
			createFiles(t, dir, map[string]string{"index.html": strings.Repeat("x", 2048)})

			client := &mockClient{
				deployFn: func(_ []byte, tarball io.Reader) (*api.DeployResult, error) {
					io.Copy(io.Discard, tarball)
					return &api.DeployResult{URL: "https://shop.example.com", DeployID: "20260401-120000-000"}, nil
				},
				getSiteFn: flunkGetSite(t),
				preReadFn: tc.read,
			}

			var stdout bytes.Buffer
			if err := Run(client, dir, true, &stdout, io.Discard); err != nil {
				t.Fatalf("Run() error = %v, want the deploy to go ahead", err)
			}
			if !client.deployed {
				t.Error("Deploy was not called")
			}
			assertReadOnceBeforeDeploy(t, client)

			site, _ := tc.read("site123")
			if got := sizeLimit(site); got != MaxTotalSize {
				t.Errorf("sizeLimit() = %d, want MaxTotalSize (%d)", got, int64(MaxTotalSize))
			}
		})
	}
}

// A positive limit from the site read is used as given, above the fixed ceiling
// as well as below it: the ceiling is only the stand-in for a missing limit.
func TestSizeLimitUsesThePlanLimit(t *testing.T) {
	for _, limit := range []int64{1, 100 << 20, 2 * MaxTotalSize} {
		if got := sizeLimit(quotaSite(limit)); got != limit {
			t.Errorf("sizeLimit(quota %d) = %d, want %d", limit, got, limit)
		}
	}
}

// An archive still gets the site read, which every deploy makes, but it is
// never measured against the limit: that would mean decompressing it, and the
// server checks it anyway.
func TestDeployArchiveReadsTheSiteButIsNotSizeChecked(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)

	src := t.TempDir()
	createFiles(t, src, map[string]string{"index.html": strings.Repeat("x", 4096)})
	archive := writeArchive(t, src)

	client := &mockClient{
		deployFn: func(_ []byte, tarball io.Reader) (*api.DeployResult, error) {
			io.Copy(io.Discard, tarball)
			return &api.DeployResult{URL: "https://shop.example.com", DeployID: "20260401-120000-000"}, nil
		},
		getSiteFn: flunkGetSite(t),
		preReadFn: func(string) (*api.Site, error) { return quotaSite(1), nil },
	}

	var stdout bytes.Buffer
	if err := Run(client, archive, true, &stdout, io.Discard); err != nil {
		t.Fatalf("Run(archive) error = %v, want nil (archives are not size-checked)", err)
	}
	if !client.deployed {
		t.Error("Deploy was not called for the archive")
	}
	assertReadOnceBeforeDeploy(t, client)
}

// The refusal names the limit the way `kamakiri status` does: a whole number
// of MB with no decimal, one decimal otherwise. Each directory holds a single
// sparse file one byte over the limit, which the packer refuses from its size
// alone, before opening it.
func TestDeployTooLargeNamesTheLimitAsTheServerDoes(t *testing.T) {
	cases := []struct {
		name  string
		read  func(string) (*api.Site, error)
		limit int64
		want  string
	}{
		{"plan limit of 100 MiB", func(string) (*api.Site, error) { return quotaSite(100 << 20), nil }, 100 << 20, "100 MB"},
		{"fallback", func(string) (*api.Site, error) { return &api.Site{ID: "site123"}, nil }, MaxTotalSize, "500 MB"},
		{"plan limit of 1.5 MiB", func(string) (*api.Site, error) { return quotaSite(3 << 19), nil }, 3 << 19, "1.5 MB"},
		{"plan limit of 512 KiB", func(string) (*api.Site, error) { return quotaSite(512 << 10), nil }, 512 << 10, "0.5 MB"},
		{"plan limit of 0.25 MiB rounds half up", func(string) (*api.Site, error) { return quotaSite(1 << 18), nil }, 1 << 18, "0.3 MB"},
		{"plan limit just under 1 MiB", func(string) (*api.Site, error) { return quotaSite(1<<20 - 1), nil }, 1<<20 - 1, "1 MB"},
		{"plan limit of 40,000 bytes", func(string) (*api.Site, error) { return quotaSite(40000), nil }, 40000, "0 MB"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			setupCredentials(t)
			setupProject(t)

			dir := filepath.Join(".", "dist")
			if err := os.MkdirAll(dir, 0755); err != nil {
				t.Fatal(err)
			}
			f, err := os.Create(filepath.Join(dir, "big.bin"))
			if err != nil {
				t.Fatal(err)
			}
			if err := f.Truncate(tc.limit + 1); err != nil {
				t.Fatal(err)
			}
			f.Close()

			client := &mockClient{
				deployFn: func(_ []byte, _ io.Reader) (*api.DeployResult, error) {
					t.Error("Deploy should not be called for a directory over the limit")
					return nil, errors.New("flunk")
				},
				getSiteFn: flunkGetSite(t),
				preReadFn: tc.read,
			}

			var stdout bytes.Buffer
			err = Run(client, dir, false, &stdout, io.Discard)
			want := "upload exceeds " + tc.want + " limit. Reduce your build output and try again"
			if err == nil || err.Error() != want {
				t.Errorf("Run() error = %v, want %q", err, want)
			}
			assertReadOnceBeforeDeploy(t, client)
		})
	}
}

// A site whose desired status is deleted is being torn down, or was and still
// has this directory linked because a teardown failed. Either way nothing may
// be uploaded to it: the refusal comes straight after the site read, before
// the path is even looked at, for a directory and an archive alike.
func TestDeployRefusesATornDownSite(t *testing.T) {
	const want = `this site is being torn down or has been torn down. Run "kamakiri teardown" to retry or finish the teardown`

	cases := []struct {
		name string
		path func(t *testing.T) string
	}{
		{"directory", func(t *testing.T) string {
			dir := filepath.Join(".", "dist")
			createFiles(t, dir, map[string]string{"index.html": "<html></html>"})
			return dir
		}},
		{"archive", func(t *testing.T) string {
			src := t.TempDir()
			createFiles(t, src, map[string]string{"index.html": "<html></html>"})
			return writeArchive(t, src)
		}},
		// A path that does not exist still gets the torn-down line, which is
		// what shows the guard runs before anything is opened or packed.
		{"missing path", func(*testing.T) string { return "/nonexistent/path" }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			setupCredentials(t)
			setupProject(t)
			path := tc.path(t)

			client := &mockClient{
				deployFn: func(_ []byte, _ io.Reader) (*api.DeployResult, error) {
					t.Error("Deploy should not be called for a torn-down site")
					return nil, errors.New("flunk")
				},
				getSiteFn: flunkGetSite(t),
				preReadFn: func(id string) (*api.Site, error) {
					// A quota of one byte would refuse any directory had it
					// been packed, so the torn-down line also proves it was not.
					site := quotaSite(1)
					site.Status = "deleted"
					site.StatusObserved = "active"
					return site, nil
				},
			}

			var stdout bytes.Buffer
			err := Run(client, path, false, &stdout, io.Discard)
			if err == nil || err.Error() != want {
				t.Errorf("Run() error = %v, want %q", err, want)
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout = %q, want nothing before the refusal", stdout.String())
			}
			assertReadOnceBeforeDeploy(t, client)
		})
	}
}

// An answer to the site read that the upload would get too (a rejected key, a
// refused CLI version, a site that does not exist, a site outside a deploy
// key's list) ends the deploy there, with the error the upload would have
// produced, instead of packing and uploading only to be told the same thing.
func TestDeployStopsOnAConclusiveSiteRead(t *testing.T) {
	cases := []struct {
		name   string
		answer error
	}{
		{"unauthorized", &api.ErrorResponse{Code: "unauthorized", Message: "Unauthorized."}},
		{"upgrade required", api.ErrUpgradeRequired},
		{"site not found", &api.ErrorResponse{Code: "site_not_found", Message: "Site not found."}},
		{"site not in key", &api.ErrorResponse{
			Code: "site_not_in_key", Message: "raw",
			Key:   &api.KeyInfo{ID: "3f2a9c1e", Name: "ci"},
			Sites: []api.LabeledSite{{ID: "a1b2c3d4", Label: "example.com"}},
			Site:  &api.LabeledSite{ID: "e5f6a7b8", Label: "other.example.com"},
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			setupCredentials(t)
			setupProject(t)

			// The same answer from the upload, after a clean read, is the
			// reference the read's refusal has to match.
			dir := filepath.Join(".", "dist")
			createFiles(t, dir, map[string]string{"index.html": "<html></html>"})
			ref := &mockClient{
				deployFn: func(_ []byte, tarball io.Reader) (*api.DeployResult, error) {
					io.Copy(io.Discard, tarball)
					return nil, tc.answer
				},
				getSiteFn: flunkGetSite(t),
			}
			wantErr := Run(ref, dir, false, io.Discard, io.Discard)
			if wantErr == nil {
				t.Fatal("reference Run() through Deploy returned nil")
			}

			// A missing path shows the read's refusal comes before packing.
			client := &mockClient{
				deployFn: func(_ []byte, _ io.Reader) (*api.DeployResult, error) {
					t.Error("Deploy should not be called after a conclusive site read")
					return nil, errors.New("flunk")
				},
				getSiteFn: flunkGetSite(t),
				preReadFn: func(string) (*api.Site, error) { return nil, tc.answer },
			}
			var stdout bytes.Buffer
			err := Run(client, "/nonexistent/path", false, &stdout, io.Discard)
			if err == nil || err.Error() != wantErr.Error() {
				t.Errorf("Run() error = %v, want %q, the error the upload gives", err, wantErr)
			}
			// A version refusal is told apart from other failures by its
			// sentinel, so the read has to hand back the value itself, as the
			// upload does, not an error carrying the same text.
			if tc.answer == api.ErrUpgradeRequired && (wantErr != api.ErrUpgradeRequired || err != api.ErrUpgradeRequired) {
				t.Errorf("Run() error = %#v through the read and %#v through the upload, want the upgrade sentinel from both", err, wantErr)
			}
			if tc.name == "site not in key" && (err == nil || !strings.Contains(err.Error(), "cannot act on other.example.com")) {
				t.Errorf("Run() error = %v, want the mapped site_not_in_key line naming the refused site", err)
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout = %q, want nothing before the refusal", stdout.String())
			}
			assertReadOnceBeforeDeploy(t, client)
		})
	}
}

// refusingClient is a client whose upload fails the test, with preRead
// answering the site read (nil for a site with no quota block) and no
// freshness poll allowed.
func refusingClient(t *testing.T, preRead func(string) (*api.Site, error)) *mockClient {
	t.Helper()
	return &mockClient{
		deployFn: func(_ []byte, _ io.Reader) (*api.DeployResult, error) {
			t.Error("Deploy should not be called when a check refuses the deploy")
			return nil, errors.New("flunk")
		},
		getSiteFn: flunkGetSite(t),
		preReadFn: preRead,
	}
}

// redirectsLintError, headersLintError and formsLintError are the lints' own
// refusals of the files in dir, the reference a deploy that stops on one must
// return.
func redirectsLintError(t *testing.T, dir string) string {
	t.Helper()
	err := redirects.Lint(dir)
	if err == nil {
		t.Fatal("redirects.Lint() = nil, want the fixture's _redirects refused")
	}
	return err.Error()
}

func headersLintError(t *testing.T, dir string) string {
	t.Helper()
	_, err := headers.Lint(dir)
	if err == nil {
		t.Fatal("headers.Lint() = nil, want the fixture's _headers refused")
	}
	return err.Error()
}

func formsLintError(t *testing.T, dir string) string {
	t.Helper()
	err := formsfile.Lint(dir)
	if err == nil {
		t.Fatal("formsfile.Lint() = nil, want the fixture's _forms refused")
	}
	return err.Error()
}

// The refusal is the server's message for the same tree, word for word: the
// first file under the reserved path in packing order, with the count of the
// others. Nothing is uploaded and nothing is printed on stdout.
func TestDeployRefusesAFileUnderTheReservedPath(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)

	dir := filepath.Join(".", "dist")
	createFiles(t, dir, map[string]string{
		"index.html":               "<html></html>",
		"_kamakiri/logo.png":       "png",
		"_kamakiri/main.css":       "css",
		"_kamakiri/scripts/app.js": "js",
		"_kamakiri/theme.txt":      "txt",
	})

	client := refusingClient(t, nil)

	var stdout bytes.Buffer
	err := Run(client, dir, false, &stdout, io.Discard)
	const want = "/_kamakiri/logo.png is under /_kamakiri/, which is reserved on every site. Rename it or its folder (3 other files are under it too)."
	if err == nil || err.Error() != want {
		t.Errorf("Run() error = %v, want %q", err, want)
	}
	if stdout.Len() != 0 {
		t.Errorf("stdout = %q, want nothing before the refusal", stdout.String())
	}
	assertReadOnceBeforeDeploy(t, client)
}

// A directory's checks run in the server's order, so a directory that breaks
// two adjacent checks gets the refusal of the first. Each tree breaks exactly
// two, with the second one's fault placed so the walk meets it first wherever
// the walk decides.
func TestDeployChecksADirectoryInTheServersOrder(t *testing.T) {
	const badRedirects = "/old no-slash-destination\n"
	const badHeaders = "/*\n  Set-Cookie: a=b\n"
	const badForms = "Contact to=info@toto.com\n"

	for _, tc := range []struct {
		name  string
		files map[string]string
		quota int64
		want  func(t *testing.T, dir string) string
	}{
		{
			// _kamakiri sorts before big.bin, so the file under the reserved
			// path is scanned before the one that takes the tree over the limit.
			name:  "the size before the reserved path",
			files: map[string]string{"_kamakiri/logo.png": "png", "big.bin": strings.Repeat("x", 1<<20)},
			quota: 1 << 20,
			want: func(*testing.T, string) string {
				return "upload exceeds 1 MB limit. Reduce your build output and try again"
			},
		},
		{
			name:  "the reserved path before _redirects",
			files: map[string]string{"index.html": "home", "_kamakiri/logo.png": "png", "_redirects": badRedirects},
			want: func(*testing.T, string) string {
				return "/_kamakiri/logo.png is under /_kamakiri/, which is reserved on every site. Rename it or its folder."
			},
		},
		{
			name:  "_redirects before _headers",
			files: map[string]string{"index.html": "home", "_redirects": badRedirects, "_headers": badHeaders},
			want:  redirectsLintError,
		},
		{
			name:  "_headers before _forms",
			files: map[string]string{"index.html": "home", "_headers": badHeaders, "_forms": badForms},
			want:  headersLintError,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			setupCredentials(t)
			setupProject(t)
			dir := filepath.Join(".", "dist")
			createFiles(t, dir, tc.files)

			var preRead func(string) (*api.Site, error)
			if tc.quota > 0 {
				preRead = func(string) (*api.Site, error) { return quotaSite(tc.quota), nil }
			}
			client := refusingClient(t, preRead)

			var stdout bytes.Buffer
			err := Run(client, dir, false, &stdout, io.Discard)
			if want := tc.want(t, dir); err == nil || err.Error() != want {
				t.Errorf("Run() error = %v, want %q", err, want)
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout = %q, want nothing before the refusal", stdout.String())
			}
			assertReadOnceBeforeDeploy(t, client)
		})
	}
}

// The site read comes before every check of a directory, as the server
// authenticates and loads the site before it reads the upload: an answer the
// upload would get too, and a torn-down site, win over a fault in the tree. A
// read that fails for any other reason leaves the checks to run.
func TestDeployReadsTheSiteBeforeCheckingADirectory(t *testing.T) {
	const tornDown = `this site is being torn down or has been torn down. Run "kamakiri teardown" to retry or finish the teardown`
	reservedTree := map[string]string{"index.html": "home", "_kamakiri/logo.png": "png"}
	redirectsTree := map[string]string{"index.html": "home", "_redirects": "/old no-slash-destination\n"}
	formsTree := map[string]string{"index.html": "home", "_forms": "Contact\n"}
	conclusive := func(answer error) func(*testing.T, string) string {
		return func(*testing.T, string) string { return api.MapError(answer).Error() }
	}
	notInKey := &api.ErrorResponse{
		Code: "site_not_in_key", Message: "raw",
		Key:   &api.KeyInfo{ID: "3f2a9c1e", Name: "ci"},
		Sites: []api.LabeledSite{{ID: "a1b2c3d4", Label: "example.com"}},
		Site:  &api.LabeledSite{ID: "e5f6a7b8", Label: "other.example.com"},
	}
	unauthorized := &api.ErrorResponse{Code: "unauthorized", Message: "Unauthorized."}

	for _, tc := range []struct {
		name  string
		files map[string]string
		read  func(string) (*api.Site, error)
		want  func(*testing.T, string) string
	}{
		{"unauthorized", redirectsTree,
			func(string) (*api.Site, error) { return nil, unauthorized }, conclusive(unauthorized)},
		{"site not found", redirectsTree,
			func(string) (*api.Site, error) {
				return nil, &api.ErrorResponse{Code: "site_not_found", Message: "Site not found."}
			},
			conclusive(&api.ErrorResponse{Code: "site_not_found", Message: "Site not found."})},
		{"site not in key", redirectsTree,
			func(string) (*api.Site, error) { return nil, notInKey }, conclusive(notInKey)},
		{"upgrade required", redirectsTree,
			func(string) (*api.Site, error) { return nil, api.ErrUpgradeRequired }, conclusive(api.ErrUpgradeRequired)},
		{"torn down", redirectsTree,
			func(string) (*api.Site, error) { return &api.Site{ID: "site123", Status: "deleted"}, nil },
			func(*testing.T, string) string { return tornDown }},
		{"unauthorized, with a file under the reserved path", reservedTree,
			func(string) (*api.Site, error) { return nil, unauthorized }, conclusive(unauthorized)},
		{"site not found, with a bad _forms", formsTree,
			func(string) (*api.Site, error) {
				return nil, &api.ErrorResponse{Code: "site_not_found", Message: "Site not found."}
			},
			conclusive(&api.ErrorResponse{Code: "site_not_found", Message: "Site not found."})},
		{"torn down, with a bad _forms", formsTree,
			func(string) (*api.Site, error) { return &api.Site{ID: "site123", Status: "deleted"}, nil },
			func(*testing.T, string) string { return tornDown }},
		{"a transport failure leaves the _forms lint to refuse", formsTree,
			func(string) (*api.Site, error) { return nil, errors.New("connection refused") }, formsLintError},
		{"a transport failure leaves the lint to refuse", redirectsTree,
			func(string) (*api.Site, error) { return nil, errors.New("connection refused") }, redirectsLintError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			setupCredentials(t)
			setupProject(t)
			dir := filepath.Join(".", "dist")
			createFiles(t, dir, tc.files)
			client := refusingClient(t, tc.read)

			var stdout bytes.Buffer
			err := Run(client, dir, false, &stdout, io.Discard)
			if want := tc.want(t, dir); err == nil || err.Error() != want {
				t.Errorf("Run() error = %v, want %q", err, want)
			}
			if tc.name == "upgrade required" && err != api.ErrUpgradeRequired {
				t.Errorf("Run() error = %#v, want the upgrade sentinel itself", err)
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout = %q, want nothing before the refusal", stdout.String())
			}
			assertReadOnceBeforeDeploy(t, client)
		})
	}
}

// The _forms lint runs last among a directory's checks, and its refusal is the
// server's message for the same file, word for word, with nothing uploaded and
// nothing printed on stdout.
func TestDeployLintsFormsBeforeUpload(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)

	dir := filepath.Join(".", "dist")
	createFiles(t, dir, map[string]string{
		"index.html": "<html></html>",
		"_redirects": "/old/ /new/ 301\n",
		"_headers":   "/*\n  X-Custom: v\n",
		"_forms":     "# forms\ncontact to=info@toto.com\nnews colour=blue\n",
	})

	client := refusingClient(t, nil)

	var stdout bytes.Buffer
	err := Run(client, dir, false, &stdout, io.Discard)
	const want = "_forms line 3: unknown option colour=blue; the options are to= and success="
	if err == nil || err.Error() != want {
		t.Errorf("Run() error = %v, want %q", err, want)
	}
	if stdout.Len() != 0 {
		t.Errorf("stdout = %q, want nothing before the refusal", stdout.String())
	}
	assertReadOnceBeforeDeploy(t, client)
}

// The local lint cannot know the site's forms cap, so a _forms declaring more
// forms than the site may have is uploaded, and the server's refusal, which
// names the site and the cap, is returned as it stands.
func TestDeployReturnsTheServersFormsCapRefusal(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)

	dir := filepath.Join(".", "dist")
	createFiles(t, dir, map[string]string{
		"index.html": "<html></html>",
		"_forms":     "a\nb\nc\nd\ne\nf\ng to=info@toto.com\n",
	})

	const serverMsg = "too many forms: toto.com can have at most 5, and this deploy's _forms declares 7. Remove 2 and deploy again."
	client := &mockClient{
		deployFn: func(_ []byte, tarball io.Reader) (*api.DeployResult, error) {
			io.Copy(io.Discard, tarball)
			return nil, &api.ErrorResponse{Code: "form_limit_reached", Message: serverMsg}
		},
		getSiteFn: flunkGetSite(t),
	}

	err := Run(client, dir, false, io.Discard, io.Discard)
	if err == nil || err.Error() != serverMsg {
		t.Errorf("Run() error = %v, want the server message %q", err, serverMsg)
	}
	if !client.deployed {
		t.Error("Deploy was not called: the local lint must not count forms")
	}
}

// The _headers warnings are printed once every check has passed, the _forms
// lint included, so a deploy that _forms stops prints none.
func TestDeployPrintsTheHeadersWarningsOnlyOnceFormsPasses(t *testing.T) {
	const warnedHeaders = "/*\n  X-Custom: v\n  Server: leak\n"
	const warning = "_headers line 3: Server is managed by the platform and was dropped."

	t.Run("a bad _forms", func(t *testing.T) {
		t.Chdir(t.TempDir())
		setupCredentials(t)
		setupProject(t)
		dir := filepath.Join(".", "dist")
		createFiles(t, dir, map[string]string{"index.html": "home", "_headers": warnedHeaders, "_forms": "contact to=\n"})
		client := refusingClient(t, nil)

		var stdout bytes.Buffer
		err := Run(client, dir, false, &stdout, io.Discard)
		if want := "_forms line 1: to= is empty"; err == nil || err.Error() != want {
			t.Errorf("Run() error = %v, want %q", err, want)
		}
		if stdout.Len() != 0 {
			t.Errorf("stdout = %q, want no warning before the refusal", stdout.String())
		}
		assertReadOnceBeforeDeploy(t, client)
	})

	t.Run("a good _forms", func(t *testing.T) {
		t.Chdir(t.TempDir())
		setupCredentials(t)
		setupProject(t)
		dir := filepath.Join(".", "dist")
		createFiles(t, dir, map[string]string{"index.html": "home", "_headers": warnedHeaders, "_forms": "contact to=info@toto.com\n"})
		client := &mockClient{
			deployFn: func(_ []byte, tarball io.Reader) (*api.DeployResult, error) {
				io.Copy(io.Discard, tarball)
				return &api.DeployResult{URL: "https://shop.example.com", DeployID: "20260401-120000-000"}, nil
			},
			getSiteFn: flunkGetSite(t),
		}

		var stdout bytes.Buffer
		if err := Run(client, dir, true, &stdout, io.Discard); err != nil {
			t.Fatalf("Run() error = %v", err)
		}
		if first, _, _ := strings.Cut(stdout.String(), "\n"); first != warning {
			t.Errorf("stdout = %q, want it to open with %q", stdout.String(), warning)
		}
		if !client.deployed {
			t.Error("Deploy was not called")
		}
		assertReadOnceBeforeDeploy(t, client)
	})
}

// An archive is not checked, so a _forms in one that the server will refuse
// is uploaded as it is, for the server to refuse.
func TestDeployArchiveSkipsFormsLint(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)

	src := t.TempDir()
	createFiles(t, src, map[string]string{"index.html": "home", "_forms": "Contact\n"})
	archive := writeArchive(t, src)

	client := &mockClient{
		deployFn: func(_ []byte, tarball io.Reader) (*api.DeployResult, error) {
			entries := extractTarballEntries(t, tarball)
			found := false
			for _, name := range entries {
				if name == "_forms" {
					found = true
				}
			}
			if !found {
				t.Errorf("tarball entries %v missing _forms", entries)
			}
			return &api.DeployResult{URL: "https://shop.example.com", DeployID: "20260401-120000-000"}, nil
		},
		getSiteFn: flunkGetSite(t),
	}

	var stdout bytes.Buffer
	if err := Run(client, archive, true, &stdout, io.Discard); err != nil {
		t.Fatalf("Run(archive) error = %v, want nil (an archive is not checked)", err)
	}
	if !client.deployed {
		t.Error("Deploy was not called for the archive")
	}
	assertReadOnceBeforeDeploy(t, client)
}

// An archive is not scanned, so a file under the reserved path in one is left
// for the server to refuse, as its _redirects and _headers are.
func TestDeployArchiveIsNotCheckedForTheReservedPath(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)

	src := t.TempDir()
	createFiles(t, src, map[string]string{"index.html": "home", "_kamakiri/logo.png": "png"})
	archive := writeArchive(t, src)

	client := &mockClient{
		deployFn: func(_ []byte, tarball io.Reader) (*api.DeployResult, error) {
			io.Copy(io.Discard, tarball)
			return &api.DeployResult{URL: "https://shop.example.com", DeployID: "20260401-120000-000"}, nil
		},
		getSiteFn: flunkGetSite(t),
	}

	var stdout bytes.Buffer
	if err := Run(client, archive, true, &stdout, io.Discard); err != nil {
		t.Fatalf("Run(archive) error = %v, want nil (an archive is not scanned)", err)
	}
	if !client.deployed {
		t.Error("Deploy was not called for the archive")
	}
	assertReadOnceBeforeDeploy(t, client)
}

func writeArchive(t *testing.T, srcDir string) string {
	t.Helper()
	r, _, err := Create(srcDir, MaxTotalSize)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	path := filepath.Join(t.TempDir(), "deploy.tar.gz")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := io.Copy(f, r); err != nil {
		t.Fatal(err)
	}
	return path
}

// The deploy a block test uploads, its sync attempt and the form its change
// added, whose confirmation mail was sent.
const (
	blockDeployID      = "20260401-120000-000"
	blockSyncAttemptID = 42
)

// formsWithAChange answers SiteForms with a change of the deploy blockDeployID
// that added one form, sent its destination a confirmation mail and stopped
// declaring another.
func formsWithAChange(string, int64) (*api.FormList, error) {
	return &api.FormList{
		Forms: []api.Form{{
			ID: "f_7Hq2xK9pLm", Label: "toto.com/contact", State: "waiting",
			To: api.FormTo{Address: "info@toto.com", State: "waiting"},
		}},
		Site: &api.LabeledSite{ID: "site123", Label: "toto.com"},
		Change: &api.FormsChange{
			Kind: "deploy", DeployID: blockDeployID,
			Declared:         []api.DeclaredForm{{ID: "f_7Hq2xK9pLm", Label: "toto.com/contact", To: &api.ChangeDestination{Address: "info@toto.com"}}},
			Added:            []api.ChangedForm{{ID: "f_7Hq2xK9pLm", Label: "toto.com/contact"}},
			Confirmations:    []api.ChangeConfirmation{{Address: "info@toto.com", Status: "sent"}},
			NoLongerDeclared: []api.ChangedForm{{ID: "f_9Pm4wQ2zRt", Label: "toto.com/old-contact"}},
		},
	}, nil
}

func liveDeploy(string) ([]api.Deploy, error) {
	return []api.Deploy{{ID: blockDeployID, Status: "live"}}, nil
}

// wantFormsBlock is the block formsWithAChange and liveDeploy print.
const wantFormsBlock = "Forms:\n" +
	"  toto.com/contact  info@toto.com  waiting for confirmation  (new)\n" +
	"    We sent a confirmation link to info@toto.com, from Kamakiri.\n" +
	"    If it does not arrive, ask the owner of info@toto.com to look in spam.\n" +
	"    Posts are stored meanwhile, and mailed once it confirms. Run `kamakiri email register info@toto.com` to follow it.\n" +
	"! toto.com/old-contact is no longer declared by this deploy; posts to it are refused.\n" +
	"  If you did not remove it, check that your build copies _forms into the output.\n"

// blockClient deploys blockDeployID with its sync attempt, answers the wait's
// polls with poll, and answers the Forms block's reads with formsWithAChange
// and liveDeploy.
func blockClient(poll func(string) (*api.Site, error)) *mockClient {
	return &mockClient{
		deployFn: func(_ []byte, tarball io.Reader) (*api.DeployResult, error) {
			io.Copy(io.Discard, tarball)
			return &api.DeployResult{URL: "https://shop.example.com", DeployID: blockDeployID, SyncAttemptID: blockSyncAttemptID}, nil
		},
		getSiteFn:     poll,
		siteFormsFn:   formsWithAChange,
		listDeploysFn: liveDeploy,
	}
}

// setupBlockDeploy links a site and writes a directory to deploy, returning it.
func setupBlockDeploy(t *testing.T) string {
	t.Helper()
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)
	dir := filepath.Join(".", "dist")
	createFiles(t, dir, map[string]string{"index.html": "home"})
	return dir
}

// maskUpload replaces the measured upload duration and size, which are never
// the same twice.
func maskUpload(out string) string {
	masked := regexp.MustCompile(`\(\d+\.\d+s\)`).ReplaceAllString(out, "(Ns)")
	return regexp.MustCompile(`\(\d+\.\d+ KB\)`).ReplaceAllString(masked, "(N KB)")
}

const deployNarrative = "Uploading 1 file (N KB)... done (Ns).\n" +
	"Deploying...\n" +
	"\n" +
	"Deploy: " + blockDeployID + "\n"

// The block follows the line the wait ended on, on stdout, read with the
// deploy's own sync attempt, and the run returns the wait's own result.
func TestDeployPrintsTheFormsBlockAfterTheWait(t *testing.T) {
	blocked := blockedSite(api.Blocker{Provider: "webaccel", Host: "shop.example.com", Reason: "credentials_rejected"})
	for _, tc := range []struct {
		name    string
		site    *api.Site
		wantErr error
		ending  string
	}{
		{"live", freshSite("https://shop.example.com"), nil, "✓ live: https://shop.example.com\n"},
		{"a blocked flush", blocked, freshness.ErrFlushBlocked,
			"✗ Deployed, but the WebAccel cache was not flushed: the stored credentials were rejected.\n" +
				"  Run kamakiri cdn credentials to update them; once they are accepted the flush retries and completes on its own.\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := setupBlockDeploy(t)
			client := blockClient(func(string) (*api.Site, error) { return tc.site, nil })

			var stdout, stderr bytes.Buffer
			err := Run(client, dir, false, &stdout, &stderr)
			if err != tc.wantErr {
				t.Errorf("Run() error = %#v, want the wait's own %#v", err, tc.wantErr)
			}
			if got, want := maskUpload(stdout.String()), deployNarrative+tc.ending+wantFormsBlock; got != want {
				t.Errorf("stdout =\n%q\nwant:\n%q", got, want)
			}
			if stderr.Len() != 0 {
				t.Errorf("stderr = %q, want nothing", stderr.String())
			}
			if want := []siteFormsCall{{"site123", blockSyncAttemptID}}; !slices.Equal(client.siteFormsCalls, want) {
				t.Errorf("SiteForms calls = %v, want %v", client.siteFormsCalls, want)
			}
		})
	}
}

// A forms read that fails puts its line on stderr and nothing on stdout after
// the wait's own line, and changes nothing about the run's result.
func TestDeployPrintsTheCouldNotReadLineOnStderr(t *testing.T) {
	dir := setupBlockDeploy(t)
	client := blockClient(func(string) (*api.Site, error) { return freshSite("https://shop.example.com"), nil })
	client.siteFormsFn = func(string, int64) (*api.FormList, error) { return nil, errors.New("connection refused") }

	var stdout, stderr bytes.Buffer
	if err := Run(client, dir, false, &stdout, &stderr); err != nil {
		t.Errorf("Run() error = %v, want nil: the deploy went live", err)
	}
	if got, want := maskUpload(stdout.String()), deployNarrative+"✓ live: https://shop.example.com\n"; got != want {
		t.Errorf("stdout =\n%q\nwant:\n%q", got, want)
	}
	if got, want := stderr.String(), "Could not read this site's forms (connection refused). Run `kamakiri status` to see them.\n"; got != want {
		t.Errorf("stderr = %q, want %q", got, want)
	}
}

// A wait that ends on a hard error of its own still gets the block, and the
// run returns that error.
func TestDeployPrintsTheFormsBlockAfterAHardError(t *testing.T) {
	dir := setupBlockDeploy(t)
	client := blockClient(func(string) (*api.Site, error) { return blockedSite(), nil })

	var stdout, stderr bytes.Buffer
	err := Run(client, dir, false, &stdout, &stderr)
	if want := i18n.T("freshness.err_block_without_detail"); err == nil || err.Error() != want {
		t.Errorf("Run() error = %v, want the wait's own %q", err, want)
	}
	if got, want := maskUpload(stdout.String()), deployNarrative+wantFormsBlock; got != want {
		t.Errorf("stdout =\n%q\nwant:\n%q", got, want)
	}
	if stderr.Len() != 0 {
		t.Errorf("stderr = %q, want nothing", stderr.String())
	}
}

// interruptOnFirstPoll answers every poll of the wait with a pending verdict,
// and on the first sends this process an interrupt, which the wait's own
// signal handler, installed before its first poll, reads as a Ctrl-C.
func interruptOnFirstPoll(t *testing.T) func(string) (*api.Site, error) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("an interrupt cannot be sent to the process itself on Windows")
	}
	self, err := os.FindProcess(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	sent := false
	return func(string) (*api.Site, error) {
		if !sent {
			sent = true
			if err := self.Signal(os.Interrupt); err != nil {
				t.Errorf("sending the interrupt: %v", err)
			}
		}
		return &api.Site{Freshness: &api.Freshness{State: "pending", Pending: []api.PendingTarget{{Axis: "edge"}}}}, nil
	}
}

// Ctrl-C, a refused CLI version and a teardown each end the run with no Forms
// block and no forms read, and the run returns the wait's own error.
func TestDeployPrintsNoFormsBlockAfterThreeEndings(t *testing.T) {
	for _, tc := range []struct {
		name    string
		poll    func(t *testing.T) func(string) (*api.Site, error)
		wantErr error
	}{
		{"Ctrl-C", interruptOnFirstPoll, freshness.ErrInterrupted},
		{"a refused version", func(*testing.T) func(string) (*api.Site, error) {
			return func(string) (*api.Site, error) { return nil, api.ErrUpgradeRequired }
		}, api.ErrUpgradeRequired},
		{"a teardown", func(*testing.T) func(string) (*api.Site, error) {
			return func(string) (*api.Site, error) { return blockedSite(api.Blocker{Reason: "site_torn_down"}), nil }
		}, freshness.ErrSiteTornDown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := setupBlockDeploy(t)
			client := blockClient(tc.poll(t))

			var stdout, stderr bytes.Buffer
			err := Run(client, dir, false, &stdout, &stderr)
			if err != tc.wantErr {
				t.Errorf("Run() error = %#v, want the wait's own %#v", err, tc.wantErr)
			}
			if strings.Contains(stdout.String(), "Forms:") {
				t.Errorf("stdout = %q, want no Forms block", stdout.String())
			}
			if stderr.Len() != 0 {
				t.Errorf("stderr = %q, want nothing", stderr.String())
			}
			if len(client.siteFormsCalls) != 0 || client.listDeploys != 0 {
				t.Errorf("forms reads = %v and %d deploy lists, want none", client.siteFormsCalls, client.listDeploys)
			}
		})
	}
}

// --no-wait returns before the deploy is live, so it reads no forms.
func TestDeployNoWaitPrintsNoFormsBlock(t *testing.T) {
	dir := setupBlockDeploy(t)
	client := blockClient(flunkGetSite(t))

	var stdout, stderr bytes.Buffer
	if err := Run(client, dir, true, &stdout, &stderr); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if strings.Contains(stdout.String(), "Forms:") || stderr.Len() != 0 {
		t.Errorf("stdout = %q, stderr = %q, want no Forms block and nothing on stderr", stdout.String(), stderr.String())
	}
	if len(client.siteFormsCalls) != 0 || client.listDeploys != 0 {
		t.Errorf("forms reads = %v and %d deploy lists, want none", client.siteFormsCalls, client.listDeploys)
	}
}

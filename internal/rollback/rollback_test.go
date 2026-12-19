package rollback

import (
	"bytes"
	"errors"
	"io"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/kamakiri-labs/kamakiri/internal/api"
	"github.com/kamakiri-labs/kamakiri/internal/core"
	"github.com/kamakiri-labs/kamakiri/internal/freshness"
	"github.com/kamakiri-labs/kamakiri/internal/i18n"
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

// mockClient scripts the freshness verdict through getSiteFn; a path that must
// not poll sets it to flunkGetSite so a regression fails loudly.
type mockClient struct {
	rollbackFn func(siteID, deployID string) (*api.DeployResult, error)
	getSiteFn  func(id string) (*api.Site, error)
	getSiteHit bool

	// siteFormsFn left nil answers a listing with no change, which prints no
	// Forms block, so a test about anything else sees no Forms output.
	siteFormsFn    func(siteID string, change int64) (*api.FormList, error)
	listDeploysFn  func(siteID string) ([]api.Deploy, error)
	siteFormsCalls []siteFormsCall
}

// siteFormsCall is one SiteForms request a run made.
type siteFormsCall struct {
	siteID string
	change int64
}

func (m *mockClient) SiteForms(siteID string, change int64) (*api.FormList, error) {
	m.siteFormsCalls = append(m.siteFormsCalls, siteFormsCall{siteID, change})
	if m.siteFormsFn == nil {
		return &api.FormList{}, nil
	}
	return m.siteFormsFn(siteID, change)
}

func (m *mockClient) ListDeploys(siteID string) ([]api.Deploy, error) {
	if m.listDeploysFn == nil {
		return nil, errors.New("ListDeploys: no mock configured")
	}
	return m.listDeploysFn(siteID)
}

func (m *mockClient) Rollback(siteID, deployID string) (*api.DeployResult, error) {
	return m.rollbackFn(siteID, deployID)
}

func (m *mockClient) GetSite(id string) (*api.Site, error) {
	m.getSiteHit = true
	if m.getSiteFn == nil {
		return nil, errors.New("GetSite: no mock configured")
	}
	return m.getSiteFn(id)
}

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

// The deploy id lands before the wait's own lines, and "✓ live" only on fresh.
func TestRollbackHappyPath(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)

	client := &mockClient{
		rollbackFn: func(siteID, deployID string) (*api.DeployResult, error) {
			if siteID != "site123" {
				t.Errorf("siteID = %q, want site123", siteID)
			}
			if deployID != "20260401-100000-000" {
				t.Errorf("deployID = %q, want 20260401-100000-000", deployID)
			}
			return &api.DeployResult{URL: "https://shop.example.com", DeployID: "20260401-100000-000"}, nil
		},
		getSiteFn: func(id string) (*api.Site, error) {
			if id != "site123" {
				t.Errorf("GetSite id = %q, want site123 (from local config)", id)
			}
			return freshSite("https://shop.example.com"), nil
		},
	}

	var out bytes.Buffer
	if err := Run(client, "20260401-100000-000", false, &out, io.Discard); err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	output := out.String()
	if !strings.Contains(output, "Rolled back to 20260401-100000-000") {
		t.Errorf("missing rollback confirmation: %q", output)
	}
	if !strings.Contains(output, "✓ live: https://shop.example.com") {
		t.Errorf("missing the live milestone: %q", output)
	}
	if strings.Contains(output, "Rolling back... done.") {
		t.Errorf("the old 'Rolling back... done.' idiom must be gone: %q", output)
	}
	if strings.Contains(output, "Cache purged.") {
		t.Errorf("the 'Cache purged.' emit must be gone: %q", output)
	}
	if !client.getSiteHit {
		t.Error("GetSite was not called on the wait path")
	}
}

// A terminal flush block still leaves the user the deploy id.
func TestRollbackBlockedExitsWithEntry(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)

	client := &mockClient{
		rollbackFn: func(_, _ string) (*api.DeployResult, error) {
			return &api.DeployResult{URL: "https://shop.example.com", DeployID: "20260401-100000-000"}, nil
		},
		getSiteFn: func(string) (*api.Site, error) {
			return blockedSite(api.Blocker{
				Provider: "webaccel", Host: "shop.example.com", Reason: "credentials_rejected",
			}), nil
		},
	}

	var out bytes.Buffer
	err := Run(client, "20260401-100000-000", false, &out, io.Discard)
	if !errors.Is(err, freshness.ErrFlushBlocked) {
		t.Fatalf("Run() err = %v, want ErrFlushBlocked", err)
	}
	output := out.String()
	if !strings.Contains(output, "Rolled back to 20260401-100000-000") {
		t.Errorf("trailer must print before the wait, even on a blocked exit: %q", output)
	}
	if !strings.Contains(output, "✗ Rolled back, but the WebAccel cache was not flushed: the stored credentials were rejected.") {
		t.Errorf("output missing the blocked entry with the rollback lead: %q", output)
	}
	if strings.Contains(output, "✓ live") {
		t.Errorf("a blocked rollback must not report live: %q", output)
	}
}

// --no-wait must not poll.
func TestRollbackNoWait(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)

	client := &mockClient{
		rollbackFn: func(_, _ string) (*api.DeployResult, error) {
			return &api.DeployResult{URL: "https://shop.example.com", DeployID: "20260401-100000-000"}, nil
		},
		getSiteFn: flunkGetSite(t),
	}

	var out bytes.Buffer
	if err := Run(client, "20260401-100000-000", true, &out, io.Discard); err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	output := out.String()
	if !strings.Contains(output, "Rolling back to 20260401-100000-000 (queued, --no-wait).") {
		t.Errorf("output missing the queued line: %q", output)
	}
	if !strings.Contains(output, "→ https://shop.example.com") {
		t.Errorf("output missing the URL echo: %q", output)
	}
	if !strings.Contains(output, "Rollback continues in the background; check kamakiri status.") {
		t.Errorf("output missing the converging clause: %q", output)
	}
	if strings.Contains(output, "Cache purged.") {
		t.Errorf("output should NOT contain 'Cache purged.' on --no-wait: %q", output)
	}
	if client.getSiteHit {
		t.Error("GetSite was called on --no-wait path")
	}
}

func TestRollbackNotLoggedIn(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	client := &mockClient{getSiteFn: flunkGetSite(t)}
	var out bytes.Buffer
	err := Run(client, "20260401-100000-000", false, &out, io.Discard)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "not logged in") {
		t.Errorf("expected 'not logged in', got: %q", err.Error())
	}
}

func TestRollbackNoConfig(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)

	client := &mockClient{getSiteFn: flunkGetSite(t)}
	var out bytes.Buffer
	err := Run(client, "20260401-100000-000", false, &out, io.Discard)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "no site linked") {
		t.Errorf("expected 'no site linked', got: %q", err.Error())
	}
}

func TestRollbackDeployNotFound(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)

	client := &mockClient{
		rollbackFn: func(_, _ string) (*api.DeployResult, error) {
			return nil, &api.ErrorResponse{Code: "deploy_not_found", Message: "Deploy not found."}
		},
		getSiteFn: flunkGetSite(t),
	}

	var out bytes.Buffer
	err := Run(client, "99991231-235959-000", false, &out, io.Discard)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "Deploy not found: 99991231-235959-000") {
		t.Errorf("expected deploy ID in error, got: %q", err.Error())
	}
}

func TestRollbackRateLimited(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)

	const serverMsg = "You're rolling back very frequently. Wait a moment and try again."
	client := &mockClient{
		rollbackFn: func(_, _ string) (*api.DeployResult, error) {
			return nil, &api.ErrorResponse{Code: "rollback_rate_limited", Message: serverMsg}
		},
		getSiteFn: flunkGetSite(t),
	}

	var out bytes.Buffer
	err := Run(client, "20260401-100000-000", false, &out, io.Discard)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	want := "you're rolling back very frequently. Wait a moment and try again"
	if err.Error() != want {
		t.Errorf("error = %q, want the rollback copy %q", err.Error(), want)
	}
}

// The platform-budget refusal names the reset and the time left, which only the
// server holds, so the rollback reports its message as it is.
func TestRollbackPlatformBudgetExhausted(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)

	const serverMsg = "Rollbacks and deploys are paused for every account until 00:00 JST (in about 3h 12m), when the platform's daily upload budget resets. We are notified automatically when this happens. Sites already live keep serving."
	client := &mockClient{
		rollbackFn: func(_, _ string) (*api.DeployResult, error) {
			return nil, &api.ErrorResponse{Code: "platform_budget_exhausted", Message: serverMsg}
		},
		getSiteFn: flunkGetSite(t),
	}

	var out bytes.Buffer
	err := Run(client, "20260401-100000-000", false, &out, io.Discard)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if err.Error() != serverMsg {
		t.Errorf("error = %q, want the server message %q", err.Error(), serverMsg)
	}
}

// A rollback to a deploy whose _forms declares more forms than the site may have
// is refused with a message naming the site and the cap, which only the server
// holds, so the rollback reports it as it is.
func TestRollbackFormsCapRefusal(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)

	const serverMsg = "too many forms: toto.com can have at most 5, and the deploy you are rolling back to declares 7 in its _forms. Deploy its files again with 2 removed."
	client := &mockClient{
		rollbackFn: func(_, _ string) (*api.DeployResult, error) {
			return nil, &api.ErrorResponse{Code: "form_limit_reached", Message: serverMsg}
		},
		getSiteFn: flunkGetSite(t),
	}

	var out bytes.Buffer
	err := Run(client, "20260401-100000-000", false, &out, io.Discard)
	if err == nil || err.Error() != serverMsg {
		t.Errorf("error = %v, want the server message %q", err, serverMsg)
	}
	if out.Len() != 0 {
		t.Errorf("stdout = %q, want nothing", out.String())
	}
}

// A deploy that is already live must not enter the wait: with nothing enqueued,
// the wait would settle on an unrelated earlier reconcile and report success for
// work that never ran.
func TestRollbackAlreadyLive(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)

	client := &mockClient{
		rollbackFn: func(_, _ string) (*api.DeployResult, error) {
			return nil, &api.ErrorResponse{Code: "already_live", Message: "Deploy is already live."}
		},
		getSiteFn: flunkGetSite(t),
	}

	var out bytes.Buffer
	err := Run(client, "20260401-100000-000", false, &out, io.Discard)
	if err != nil {
		t.Fatalf("expected nil error (success), got: %v", err)
	}
	if !strings.Contains(out.String(), "Deploy 20260401-100000-000 is already live.") {
		t.Errorf("expected already-live message on stdout, got: %q", out.String())
	}
	if client.getSiteHit {
		t.Error("GetSite was called on already_live short-circuit")
	}
}

func TestRollbackSiteNotFound(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)

	client := &mockClient{
		rollbackFn: func(_, _ string) (*api.DeployResult, error) {
			return nil, &api.ErrorResponse{Code: "site_not_found", Message: "Site not found."}
		},
		getSiteFn: flunkGetSite(t),
	}

	var out bytes.Buffer
	err := Run(client, "20260401-100000-000", false, &out, io.Discard)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "site not found") {
		t.Errorf("expected mapped error, got: %q", err.Error())
	}
}

func TestRollbackUnauthorized(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)

	client := &mockClient{
		rollbackFn: func(_, _ string) (*api.DeployResult, error) {
			return nil, &api.ErrorResponse{Code: "unauthorized", Message: "Invalid API key."}
		},
		getSiteFn: flunkGetSite(t),
	}

	var out bytes.Buffer
	err := Run(client, "20260401-100000-000", false, &out, io.Discard)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "invalid API key") {
		t.Errorf("expected mapped error, got: %q", err.Error())
	}
}

// The deploy a block test rolls back to, and the rollback's sync attempt.
const (
	blockDeployID      = "20260228-091500-712"
	blockSyncAttemptID = 7
)

// formsWithAChange answers SiteForms with the change of a rollback to
// blockDeployID that stopped declaring one form and left a declined one.
func formsWithAChange(string, int64) (*api.FormList, error) {
	return &api.FormList{
		Forms: []api.Form{{
			ID: "f_7Hq2xK9pLm", Label: "toto.com/contact", State: "declined",
			To: api.FormTo{Address: "info@toto.com", State: "declined"},
		}},
		Site: &api.LabeledSite{ID: "site123", Label: "toto.com"},
		Change: &api.FormsChange{
			Kind: "rollback", DeployID: blockDeployID,
			Declared:         []api.DeclaredForm{{ID: "f_7Hq2xK9pLm", Label: "toto.com/contact", To: &api.ChangeDestination{Address: "info@toto.com"}}},
			NoLongerDeclared: []api.ChangedForm{{ID: "f_3Wd8nB5kQs", Label: "toto.com/newsletter"}},
		},
	}, nil
}

// wantFormsBlock is the block formsWithAChange prints when blockDeployID is
// live.
const wantFormsBlock = "Forms:\n" +
	"  toto.com/contact  info@toto.com  declined\n" +
	"    info@toto.com declined, so posts are stored but not mailed. Name another address in to= and deploy.\n" +
	"! toto.com/newsletter is not declared by " + blockDeployID + "; posts to it are refused.\n"

// blockClient rolls back to blockDeployID with its sync attempt, answers the
// wait's polls with poll, and answers the Forms block's reads with
// formsWithAChange and a deploy list naming blockDeployID live.
func blockClient(poll func(string) (*api.Site, error)) *mockClient {
	return &mockClient{
		rollbackFn: func(string, string) (*api.DeployResult, error) {
			return &api.DeployResult{URL: "https://shop.example.com", DeployID: blockDeployID, SyncAttemptID: blockSyncAttemptID}, nil
		},
		getSiteFn:   poll,
		siteFormsFn: formsWithAChange,
		listDeploysFn: func(string) ([]api.Deploy, error) {
			return []api.Deploy{{ID: blockDeployID, Status: "live"}}, nil
		},
	}
}

// The block follows the line the wait ended on, on stdout, read with the
// rollback's own sync attempt, and the run returns the wait's own result.
func TestRollbackPrintsTheFormsBlockAfterTheWait(t *testing.T) {
	blocked := blockedSite(api.Blocker{Provider: "webaccel", Host: "shop.example.com", Reason: "credentials_rejected"})
	for _, tc := range []struct {
		name    string
		site    *api.Site
		wantErr error
		ending  string
	}{
		{"live", freshSite("https://shop.example.com"), nil, "✓ live: https://shop.example.com\n"},
		{"a blocked flush", blocked, freshness.ErrFlushBlocked,
			"✗ Rolled back, but the WebAccel cache was not flushed: the stored credentials were rejected.\n" +
				"  Run kamakiri cdn credentials to update them; once they are accepted the flush retries and completes on its own.\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			setupCredentials(t)
			setupProject(t)
			client := blockClient(func(string) (*api.Site, error) { return tc.site, nil })

			var stdout, stderr bytes.Buffer
			err := Run(client, blockDeployID, false, &stdout, &stderr)
			if err != tc.wantErr {
				t.Errorf("Run() error = %#v, want the wait's own %#v", err, tc.wantErr)
			}
			if got, want := stdout.String(), "Rolled back to "+blockDeployID+"\n"+tc.ending+wantFormsBlock; got != want {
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
func TestRollbackPrintsTheCouldNotReadLineOnStderr(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)
	client := blockClient(func(string) (*api.Site, error) { return freshSite("https://shop.example.com"), nil })
	client.siteFormsFn = func(string, int64) (*api.FormList, error) { return nil, errors.New("connection refused") }

	var stdout, stderr bytes.Buffer
	if err := Run(client, blockDeployID, false, &stdout, &stderr); err != nil {
		t.Errorf("Run() error = %v, want nil: the rollback went live", err)
	}
	if got, want := stdout.String(), "Rolled back to "+blockDeployID+"\n✓ live: https://shop.example.com\n"; got != want {
		t.Errorf("stdout =\n%q\nwant:\n%q", got, want)
	}
	if got, want := stderr.String(), "Could not read this site's forms (connection refused). Run `kamakiri status` to see them.\n"; got != want {
		t.Errorf("stderr = %q, want %q", got, want)
	}
}

// A wait that ends on a hard error of its own still gets the block, and the
// run returns that error.
func TestRollbackPrintsTheFormsBlockAfterAHardError(t *testing.T) {
	t.Chdir(t.TempDir())
	setupCredentials(t)
	setupProject(t)
	client := blockClient(func(string) (*api.Site, error) { return blockedSite(), nil })

	var stdout, stderr bytes.Buffer
	err := Run(client, blockDeployID, false, &stdout, &stderr)
	if want := i18n.T("freshness.err_block_without_detail"); err == nil || err.Error() != want {
		t.Errorf("Run() error = %v, want the wait's own %q", err, want)
	}
	if got, want := stdout.String(), "Rolled back to "+blockDeployID+"\n"+wantFormsBlock; got != want {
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

// Ctrl-C, a refused CLI version, a teardown, --no-wait and a rollback to the
// deploy already live each end the run with no Forms block and no forms read,
// and the run returns what it returns without one.
func TestRollbackPrintsNoFormsBlock(t *testing.T) {
	for _, tc := range []struct {
		name     string
		poll     func(t *testing.T) func(string) (*api.Site, error)
		noWait   bool
		rollback func(string, string) (*api.DeployResult, error)
		wantErr  error
	}{
		{name: "Ctrl-C", poll: interruptOnFirstPoll, wantErr: freshness.ErrInterrupted},
		{name: "a refused version", poll: func(*testing.T) func(string) (*api.Site, error) {
			return func(string) (*api.Site, error) { return nil, api.ErrUpgradeRequired }
		}, wantErr: api.ErrUpgradeRequired},
		{name: "a teardown", poll: func(*testing.T) func(string) (*api.Site, error) {
			return func(string) (*api.Site, error) { return blockedSite(api.Blocker{Reason: "site_torn_down"}), nil }
		}, wantErr: freshness.ErrSiteTornDown},
		{name: "--no-wait", poll: flunkGetSite, noWait: true},
		{name: "already live", poll: flunkGetSite, rollback: func(string, string) (*api.DeployResult, error) {
			return nil, &api.ErrorResponse{Code: "already_live", Message: "Deploy is already live."}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			setupCredentials(t)
			setupProject(t)
			client := blockClient(tc.poll(t))
			if tc.rollback != nil {
				client.rollbackFn = tc.rollback
			}

			var stdout, stderr bytes.Buffer
			err := Run(client, blockDeployID, tc.noWait, &stdout, &stderr)
			if err != tc.wantErr {
				t.Errorf("Run() error = %#v, want %#v", err, tc.wantErr)
			}
			if strings.Contains(stdout.String(), "Forms:") {
				t.Errorf("stdout = %q, want no Forms block", stdout.String())
			}
			if stderr.Len() != 0 {
				t.Errorf("stderr = %q, want nothing", stderr.String())
			}
			if len(client.siteFormsCalls) != 0 {
				t.Errorf("SiteForms calls = %v, want none", client.siteFormsCalls)
			}
		})
	}
}

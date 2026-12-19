package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kamakiri-labs/kamakiri/internal/i18n"
	"github.com/kamakiri-labs/kamakiri/internal/keyname"
)

// devVersion is the token a build that was never stamped with a version states.
// The server accepts it: local builds are run against production deliberately,
// and since any client can claim any version, refusing it would hold nothing.
const devVersion = "dev"

// version is the CLI version every client built from here on states. main sets
// it once at startup; until then it is devVersion, since a request that states
// no version at all is refused by a server enforcing a minimum.
var version = devVersion

// SetVersion records the CLI version to state on every subsequent request. It
// is called once at startup with the build's version string and normalizes it:
// one leading "v" is dropped, and an unstamped build's "(dev)" marker becomes
// the plain dev token. An empty string leaves the current value alone, so a
// build with no version stamped in still states dev.
func SetVersion(v string) {
	if v == "" {
		return
	}
	if v == "(dev)" {
		version = devVersion
		return
	}
	version = strings.TrimPrefix(v, "v")
}

// keyFromEnvironment records whether the key the run authenticates with came
// from KAMAKIRI_API_KEY rather than from the credentials file, which is what
// decides the wording of the unauthorized error. It is package state because no
// site that renders that copy can read the answer off what it holds: MapError
// takes no receiver, and the two commands which render it themselves take
// their client as an interface that carries no provenance. Like the version
// value, it is race-free by being written once before the command runs and read
// only afterwards.
//
// The invariant every reader depends on: the value was stamped by the path that
// loads the credentials before the command runs, so a command that skips that
// path must never render the unauthorized copy. `login` is the one such command,
// and it has no unauthorized arm. `status` takes the loading path without the
// exit, so it is stamped like the rest, and a failed load stamps false: the load
// answers from the environment before it touches any file, so a load error
// means no environment key.
//
// A test that flips this value stays serial and restores it, since nothing
// synchronizes it and a parallel test would race it with nothing to notice.
var keyFromEnvironment bool

// SetKeyFromEnvironment records where the run's API key came from. It is called
// once per run, before the command runs, with true when the key was resolved
// from the environment.
func SetKeyFromEnvironment(fromEnvironment bool) {
	keyFromEnvironment = fromEnvironment
}

// UnauthorizedError is the error a rejected API key renders as. It names the
// environment variable when that is where the key came from, since re-running
// `kamakiri login` fixes nothing on a runner that reads its key from there.
func UnauthorizedError() error {
	if keyFromEnvironment {
		return errors.New(i18n.T("api.err_unauthorized_env"))
	}
	return errors.New(i18n.T("api.err_unauthorized"))
}

// latestVersionHeader is the response header a server names its newest
// published CLI release in. It is advisory: it refuses nothing, and a server
// that sets none is the normal case.
const latestVersionHeader = "X-Kamakiri-Cli-Latest-Version"

// maxLatestVersionBytes is the longest header value that is recorded at all.
// The value is a version string, so this is generous by an order of magnitude,
// and a bound is needed because the value is chosen by whatever answered the
// request: the transport allows megabytes of headers, and a reader further on
// allocates in proportion to what it is handed. A longer value is dropped where
// it arrives, so nothing holds it and nothing downstream can reach it.
const maxLatestVersionBytes = 64

// latestAdvertised is the newest release the server named, held across the
// whole command. Unlike version, which is set once at startup, it is written
// from every response, so a command issuing concurrent requests would race on
// it without the mutex.
var (
	latestMu         sync.Mutex
	latestAdvertised string
)

// LatestAdvertised returns the newest CLI release the server named in a
// response to this process, or an empty string when no response named one. One
// leading "v" is already stripped, so the value is a bare version.
func LatestAdvertised() string {
	latestMu.Lock()
	defer latestMu.Unlock()
	return latestAdvertised
}

// recordLatestAdvertised keeps the release named by raw, which is the header
// exactly as it arrived. A value longer than the bound is dropped here, where
// it enters the process, rather than by whatever reads it later: refusing at
// the boundary means it is never stored, never held for the length of the
// command, and out of reach of anything that consumes the getter. An absent
// header and an overlong one are the same non-event, and neither clears what an
// earlier response named.
//
// One leading "v" is dropped after the check rather than before it, so a value
// that would fit only once shortened is still refused. The server publishes the
// bare form, and dropping a "v" if one turns up keeps the getter single-valued.
func recordLatestAdvertised(raw string) {
	if raw == "" || len(raw) > maxLatestVersionBytes {
		return
	}

	latestMu.Lock()
	defer latestMu.Unlock()
	latestAdvertised = strings.TrimPrefix(raw, "v")
}

// Client talks to the Kamakiri API.
type Client struct {
	BaseURL string
	APIKey  string
	// Version is the token stated in the User-Agent; NewClient stamps the
	// current package value onto it.
	Version    string
	HTTPClient *http.Client
}

// NewClient creates a new API client pointing at the given base URL.
func NewClient(baseURL string) *Client {
	return &Client{
		BaseURL:    baseURL,
		Version:    version,
		HTTPClient: &http.Client{},
	}
}

// Site is the response from site endpoints.
type Site struct {
	ID                       string  `json:"id"`
	Subdomain                string  `json:"subdomain"`
	SubdomainEnabled         bool    `json:"subdomain_enabled"`
	SubdomainObserved        *string `json:"subdomain_observed,omitempty"`         // nil = never reconciled
	SubdomainEnabledObserved *bool   `json:"subdomain_enabled_observed,omitempty"` // nil = never reconciled
	// Status is the desired site status, "active" or "deleted"; StatusObserved
	// is the reconciler's teardown progress, "active" | "soft_deleted" |
	// "deleted". Together they are the teardown lifecycle.
	Status         string `json:"status,omitempty"`
	StatusObserved string `json:"status_observed,omitempty"`
	URL            string `json:"url"`
	SiteID         string `json:"site_id,omitempty"`
	SyncAttemptID  int64  `json:"sync_attempt_id,omitempty"` // present only on 202 mutation responses
	Sync           *Sync  `json:"sync,omitempty"`

	// RetainedWebAccelResources is populated only on the DELETE (teardown) 202.
	// WebAccel resources live in the customer's own Sakura account, so teardown
	// leaves them for the user to remove; a Cloudflare hostname, which we own,
	// goes automatically.
	RetainedWebAccelResources []WebAccelResource `json:"retained_webaccel_resources,omitempty"`

	// Quota carries usage against the account's plan limits, present only on the
	// GET /v1/pages/sites/:id read and nil against an older server.
	Quota *Quota `json:"quota,omitempty"`

	// Freshness is the server's site-level "is the new site actually live"
	// verdict, emitted only on the GET /v1/pages/sites/:id read where the domains
	// are preloaded. A pointer, so an absent block decodes to nil, which the
	// freshness wait treats as a hard error rather than as pending or fresh.
	Freshness *Freshness `json:"freshness,omitempty"`

	// Site-level edge cache purge health, emitted alongside Freshness: the
	// server-derived verdict ("ok" | "failing" | "broken"), the short tag behind
	// a failing one, and the anchor for the "since" age. The raw
	// requested/flushed timestamps are deliberately off the wire, their verdict
	// carried by Freshness.Axes.Edge and their age by the edge Pending entry.
	EdgePurgeHealth      string `json:"edge_purge_health,omitempty"`
	EdgePurgeErrorReason string `json:"edge_purge_error_reason,omitempty"`
	EdgePurgeLastOkAt    string `json:"edge_purge_last_ok_at,omitempty"`
}

// Freshness is the site-level freshness verdict: has every cache a visitor
// could hit (our origin, our edge, each fronting CDN edge) caught up to the
// current deploy. The freshness wait polls it until State is "fresh".
type Freshness struct {
	// State is the tri-state verdict and the only field the wait's return
	// decision reads: "fresh" (return live), "pending" (keep waiting) or
	// "blocked" (a terminal flush failure the user must act on). Any other
	// value, "" included, is a hard error, never treated as pending or fresh.
	State string `json:"state"`

	// LiveURL is the address the verdict is about: the serving canonical custom
	// domain, else the managed subdomain when enabled, else "" (the milestone
	// then renders bare rather than naming a host that serves nothing). Site.URL
	// cannot stand in for it, since that one hardcodes the managed subdomain.
	LiveURL string `json:"live_url,omitempty"`

	// Axes are the per-axis facts behind the verdict; the wait itself reads
	// State, Pending and Blockers, not these. All three keys ship regardless, so
	// folding further axes in later adds keys rather than reshaping the block.
	Axes FreshnessAxes `json:"axes"`

	// Pending is one entry per outstanding target, always present and empty when
	// State is "fresh", ordered origin, edge, then host-sorted CDN. The CLI
	// cannot derive it: identifying a pending CDN domain is a server-side
	// requested-versus-flushed comparison. Disjoint from Blockers, so a blocked
	// domain is never reported twice.
	Pending []PendingTarget `json:"pending"`

	// Blockers is one entry per terminal flush failure, always present and empty
	// unless State is "blocked".
	Blockers []Blocker `json:"blockers"`
}

// FreshnessAxes carries the three freshness axes as their read-time verdicts.
// Origin is "satisfied" | "pending" (does the edge serve the current live
// deploy), Edge is "flushed" | "flushing" (our own cache), and Cdn is
// "flushed" | "flushing" | "blocked" (every fronting active-CDN domain).
type FreshnessAxes struct {
	Origin string `json:"origin"`
	Edge   string `json:"edge"`
	Cdn    string `json:"cdn"`
}

// PendingTarget is one outstanding flush the wait may name. Axis is "origin" |
// "edge" | "cdn"; Provider and Host are set only for a CDN entry, since origin
// and edge are ours and single. OwedSince (RFC3339) is that axis's own
// owed-since anchor: the origin sync attempt's start, the edge purge request, or
// the domain's purge request. An empty OwedSince means the age parenthetical is
// dropped rather than computed from nothing.
type PendingTarget struct {
	Axis      string `json:"axis"`
	Provider  string `json:"provider,omitempty"`
	Host      string `json:"host,omitempty"`
	OwedSince string `json:"owed_since,omitempty"`
}

// Blocker is one terminal flush failure, rendered as an actionable entry by the
// freshness wait and by `kamakiri status`.
// Reason is the closed set "credentials_rejected" | "resource_deleted" |
// "provider_rejected" | "site_torn_down", and the CLI branches on it to pick the
// remediation. Provider ("webaccel" | "cloudflare") and Host name the affected
// CDN domain, both empty for the site-level "site_torn_down" arm. Detail carries
// the provider's own rejection message, server-truncated and sanitized.
type Blocker struct {
	Provider string `json:"provider,omitempty"`
	Host     string `json:"host,omitempty"`
	Reason   string `json:"reason"`
	Detail   string `json:"detail,omitempty"`
}

// Quota is the per-account storage usage block on the site read. SitesUsed and
// SitesMax are account-scoped; SnapshotsUsed and SnapshotsMax are for the site
// being read; MaxSnapshotBytes is the per-deploy size ceiling.
type Quota struct {
	SitesUsed        int   `json:"sites_used"`
	SitesMax         int   `json:"sites_max"`
	SnapshotsUsed    int   `json:"snapshots_used"`
	SnapshotsMax     int   `json:"snapshots_max"`
	MaxSnapshotBytes int64 `json:"max_snapshot_bytes"`
}

// Sync is the site's latest reconcile attempt. Error carries the reconciler's
// own failure reason, which the CLI's own-side wait surfaces verbatim rather
// than replacing with a generic message; an empty one falls back to pointing at
// `kamakiri status`.
type Sync struct {
	LatestAttemptID int64    `json:"latest_attempt_id"`
	Outcome         string   `json:"outcome"`
	AttemptedAt     string   `json:"attempted_at"`
	FinishedAt      string   `json:"finished_at,omitempty"`
	TriggeredBy     string   `json:"triggered_by,omitempty"`
	Changes         []string `json:"changes,omitempty"`
	Error           string   `json:"error,omitempty"` // populated when Outcome == "error"
}

// DeployResult is the 202 response from POST /v1/pages/deploy and POST
// /v1/pages/rollback. Liveness is gated on the freshness wait polling GET
// /v1/pages/sites/:id, not on this response. There is no site_id: the CLI
// already holds it locally.
type DeployResult struct {
	URL      string `json:"url"`
	DeployID string `json:"deploy_id"`
	// SyncAttemptID names the deploy's or rollback's go-live to the forms
	// route: the Forms block sends it to read what this deploy changed about
	// the site's forms. The wait itself polls site.freshness, not this handle.
	SyncAttemptID int64 `json:"sync_attempt_id,omitempty"`
}

// Deploy is a single deploy entry from GET /v1/pages/deploys.
type Deploy struct {
	ID        string `json:"id"`
	Status    string `json:"status"`
	CreatedAt string `json:"created_at"`
}

// DeployList is the response from GET /v1/pages/deploys.
type DeployList struct {
	Deploys []Deploy `json:"deploys"`
}

// CdnHealth is the read-time CDN health verdict the server derives from the
// row's lifecycle position and observed facts, the CDN-axis analogue of
// CertVerdict. The CLI dispatches verdict-first on it: a problem verdict
// (degraded | broken | timed_out | misconfigured | unverified) renders from
// CdnHealth, otherwise the lifecycle position from CdnState does.
//
// Verdict is the closed set off | healthy | pending | degraded | broken |
// timed_out | misconfigured | unverified, or "" from a server too old to derive
// it. Reason is a closed-set problem tag or "", the ones this CLI branches on
// being named in internal/cdn. Since (RFC3339) is the age anchor for
// whichever clock the verdict is about, "" when none applies.
type CdnHealth struct {
	Verdict string `json:"verdict"`
	Reason  string `json:"reason"`
	Since   string `json:"since"`
}

// Domain is the response from domain endpoints.
type Domain struct {
	Domain         string `json:"domain"`
	Role           string `json:"role"`
	RedirectStatus int    `json:"redirect_status,omitempty"`
	DnsTarget      string `json:"dns_target,omitempty"`
	CreatedAt      string `json:"created_at,omitempty"`

	// SyncAttemptID is populated on the 202 from SetCanonical and AddDomain;
	// RemoveDomain returns it via RemoveDomainResult instead.
	SyncAttemptID int64 `json:"sync_attempt_id,omitempty"`

	// State is the derived per-domain state, one of awaiting_dns |
	// awaiting_edge | awaiting_cert | serving | degraded | tearing_down.
	State string `json:"state,omitempty"`

	// HasLiveDeploy is the site-level fact that the domain's site has a published
	// deploy. A deploy-less site emits no edge route, so a domain past DNS rests
	// in awaiting_edge and can get neither a route nor a certificate until the
	// site is deployed. A pointer, so nil (an older server that omits the field)
	// is distinguishable from an explicit false: the copy flips to deploy-first
	// only on the explicit false, never on the unknown case.
	HasLiveDeploy *bool `json:"has_live_deploy,omitempty"`

	DeleteRequestedAt string `json:"delete_requested_at,omitempty"`

	// Customer-DNS axis, server-derived. DnsVerdict compares the observed value
	// against the current expected, one of "correct" | "present_but_wrong" |
	// "absent" | "unreachable"; the CLI renders it rather than re-implementing
	// apex/alternative matching. "unreachable" tracks the delivery (primary)
	// record alone, and each record's own transient error rides per-entry in
	// DNSRecordsObserved, so there is no top-level DNS error field.
	// DnsMatchedAlternative is the apex user-intent signal ("a" |
	// "alias_or_aname" | ""); DnsCheckedAt is the last probe attempt.
	DnsVerdict            string `json:"dns_verdict,omitempty"`
	DnsCheckedAt          string `json:"dns_checked_at,omitempty"`
	DnsMatchedAlternative string `json:"dns_matched_alternative,omitempty"`

	// Cert axis, server-derived like the DNS one: the CLI renders the verdict
	// rather than deriving one from the latch columns. CdnMode (the site row's
	// mode) drives the terminal copy on go-live: direct mode claims the
	// certificate, Cloudflare and WebAccel say the domain is routed via that
	// vendor instead, since we issue no certificate in those modes.
	//
	// CertVerdict is the read-time verdict against the current expected:
	// "correct" | "wrong" | "absent" | "unreachable", or "" from an older server.
	// CertError is the closed-set category naming why ("cert_unavailable",
	// "wrong_subject", "expired", "renewal_overdue", "chain_invalid") or "",
	// never a raw error term. CertObservedLastAt is the last confirmation of the
	// observed cert; CertCheckedAt is the last probe attempt and anchors the
	// degraded "last checked" copy.
	CdnMode            string `json:"cdn_mode,omitempty"`
	CertRequired       bool   `json:"cert_required,omitempty"`
	CertVerdict        string `json:"cert_verdict,omitempty"`
	CertError          string `json:"cert_error,omitempty"`
	CertObservedLastAt string `json:"cert_observed_last_at,omitempty"`
	CertCheckedAt      string `json:"cert_checked_at,omitempty"`
	CertObserveError   string `json:"cert_observe_error,omitempty"`
	CertObserveErrorAt string `json:"cert_observe_error_at,omitempty"`

	// Per-domain CDN lifecycle position plus the derived health verdict.
	// CdnState is the lifecycle position: off | awaiting_provisioning |
	// awaiting_verification | awaiting_cf_validation | ready_to_flip | active
	// (the constants live in internal/cdn/state.go). The "is it any good"
	// verdict lives in CdnHealth, which the CLI dispatches on first, falling back
	// to the position; a problem condition arrives as a CdnHealth verdict, so the
	// CLI never re-derives one from the position. CfLastCheckedAt and
	// WebaccelLastCheckedAt are the last probe attempt; the degraded "since" and
	// the validation age come from CdnHealth.Since instead.
	CdnState              string    `json:"cdn_state,omitempty"`
	CdnStateObserved      string    `json:"cdn_state_observed,omitempty"`
	CdnHealth             CdnHealth `json:"cdn_health"`
	CfLastCheckedAt       string    `json:"cf_last_checked_at,omitempty"`
	WebaccelLastCheckedAt string    `json:"webaccel_last_checked_at,omitempty"`

	// DNSRecordsExpected is the source of truth for the DNS records the customer
	// must add at their registrar; DNSRecordsObserved is the most recent probe's
	// per-record observation. The match verdict lives on the top-level
	// DnsVerdict and DnsMatchedAlternative, never on the entries, though each
	// entry does carry its own transient probe error.
	DNSRecordsExpected []DNSRecord         `json:"dns_records_expected,omitempty"`
	DNSRecordsObserved []DNSRecordObserved `json:"dns_observed,omitempty"`

	// Per-domain CDN purge-health axis, ok | failing | broken. An empty value is
	// a server that predates the axis, and the renderer treats it as healthy
	// rather than as an unrecognised value to warn about.
	// CdnPurgeErrorReason is a short tag ("http_401", "network_timeout") the CLI
	// maps to a user-facing hint.
	CdnPurgeHealth              string `json:"cdn_purge_health"`
	CdnPurgeLastOkAt            string `json:"cdn_purge_last_ok_at,omitempty"`
	CdnPurgeLastFailedAt        string `json:"cdn_purge_last_failed_at,omitempty"`
	CdnPurgeConsecutiveFailures int    `json:"cdn_purge_consecutive_failures,omitempty"`
	CdnPurgeErrorReason         string `json:"cdn_purge_error_reason,omitempty"`

	// CdnPurgeBlocked says this domain appears in its site's freshness Blockers.
	// The CLI deliberately does not consume it for per-domain suppression:
	// `kamakiri status` reads the site payload and the domain rows in two
	// separate requests, so this flag could disagree with the site response
	// within one frame and drop a blocker line nothing site-level then renders.
	// Suppression keys off the site payload's own blocker-host set instead.
	CdnPurgeBlocked bool `json:"cdn_purge_blocked,omitempty"`
}

// WebAccelResource names a customer-owned WebAccel resource that teardown leaves
// in place. Subdomain is the delivery hostname the user recognizes in their
// Sakura panel; ID is the WebAccel "Site" resource id, the fallback label when
// the subdomain was never captured.
type WebAccelResource struct {
	ID        string `json:"id"`
	Subdomain string `json:"subdomain,omitempty"`
}

// UnsetCanonicalResult is the response from DELETE /v1/pages/domains/canonical.
// The async unset returns the queued sync_attempt_id to wait on.
type UnsetCanonicalResult struct {
	SyncAttemptID int64 `json:"sync_attempt_id"`
}

// RemoveDomainResult is the response from DELETE /v1/pages/domains/:domain. The
// async remove returns site_id as well, since the CLI knows only the domain name
// and the wait that follows reads the site back until the attempt resolves.
type RemoveDomainResult struct {
	SiteID        string `json:"site_id"`
	SyncAttemptID int64  `json:"sync_attempt_id"`
}

// DomainList is the response from GET /v1/pages/domains.
type DomainList struct {
	Domains []Domain `json:"domains"`
}

// RegistrationTXT is the `_kamakiri-verify` record the user must publish to
// prove ownership, returned on the register response.
type RegistrationTXT struct {
	Name  string `json:"name"`
	Type  string `json:"type"`
	Value string `json:"value"`
}

// RegistrationAttachment is one of the account's active site attachments at or
// under a registration's name. RedirectStatus is 0 for non-redirect roles.
type RegistrationAttachment struct {
	SiteID         string `json:"site_id"`
	Host           string `json:"host"`
	Role           string `json:"role"`
	RedirectStatus int    `json:"redirect_status,omitempty"`
}

// Registration is an account-level domain ownership row. One struct serves both
// responses: the POST populates Name/Status/VerifyToken/TXT/VerifiedAt, a GET
// list entry Name/Status/VerifiedAt/Attachments, and the unused fields are zero.
// Status is "awaiting" or "verified"; a registration claims no exclusivity, so
// another account can never spoil one.
type Registration struct {
	Name        string                   `json:"name"`
	Status      string                   `json:"status"`
	VerifyToken string                   `json:"verify_token,omitempty"`
	VerifiedAt  string                   `json:"verified_at,omitempty"`
	TXT         RegistrationTXT          `json:"txt"`
	Attachments []RegistrationAttachment `json:"attachments,omitempty"`
}

// RegistrationList is the response from GET /v1/pages/registrations.
type RegistrationList struct {
	Registrations []Registration `json:"registrations"`
}

// CDNSetResponse is the 202 response from POST /v1/pages/cdn/set, an async
// write-and-enqueue: the new desired cdn_mode plus the queued sync_attempt_id to
// wait on. Cloudflare DCV records and per-domain WebAccel state are not on this
// body; they surface afterwards via GET /v1/pages/cdn/status.
//
// ApexARecordsToUpdate carries the post-flip A IPs for every apex domain whose
// observed matched_alternative is "a", so the user can update their registrar;
// empty when no apex is on A records. ApexARecordsPending carries the apexes
// whose IPs are not known yet because provisioning has not finished, which the
// CLI names without IPs, telling the user to re-run `kamakiri status` shortly
// rather than misadvising cluster IPs that would bypass the CDN.
type CDNSetResponse struct {
	CDNMode              string                 `json:"cdn_mode"`
	SyncAttemptID        int64                  `json:"sync_attempt_id,omitempty"`
	ApexARecordsToUpdate []ApexARecordsToUpdate `json:"apex_a_records_to_update,omitempty"`
	ApexARecordsPending  []ApexARecordsPending  `json:"apex_a_records_pending,omitempty"`
}

// ApexARecordsToUpdate carries the per-apex A-record advice the server computes
// after a mode flip: the apex hostname and what the customer must set at their
// registrar for the new mode.
type ApexARecordsToUpdate struct {
	Domain           string   `json:"domain"`
	ExpectedARecords []string `json:"expected_a_records"`
}

// ApexARecordsPending carries an apex whose post-flip A IPs are not available
// yet because the reconciler has not captured them (under WebAccel, before the
// per-domain Subdomain capture runs). Reason is a stable identifier
// ("webaccel_pending") the CLI may switch on.
type ApexARecordsPending struct {
	Domain string `json:"domain"`
	Reason string `json:"reason"`
}

// CDNPurgeResponse is the 202 response from POST /v1/pages/cdn/purge, a manual
// cache purge, identifying the site and the attempt the flush runs in. The CLI
// does not wait on that attempt: it waits on the site's Freshness verdict, which
// holds only once every cache a visitor could hit serves the current deploy.
type CDNPurgeResponse struct {
	SiteID        string `json:"site_id"`
	SyncAttemptID int64  `json:"sync_attempt_id"`
}

// CDNCleanupResponse is the 202 response from POST /v1/pages/cdn/cleanup: the
// count of orphaned WebAccel resources the server will delete and how many are
// terminally blocked on invalid credentials, a pre-arm snapshot the CLI echoes.
// Completion is tracked by polling CDNStatus's cleanup_requested_count, or its
// cleanup_orphan_count from a server that does not send the former.
type CDNCleanupResponse struct {
	SiteID        string `json:"site_id"`
	SyncAttemptID int64  `json:"sync_attempt_id"`
	OrphanCount   int    `json:"orphan_count"`
	BlockedCount  int    `json:"blocked_count"`
}

// CDNStatusResponse is the response from GET /v1/pages/cdn/status.
type CDNStatusResponse struct {
	CDNMode         string            `json:"cdn_mode"`
	CDNModeObserved string            `json:"cdn_mode_observed,omitempty"`
	Provider        string            `json:"provider,omitempty"`
	Domains         []CDNDomainStatus `json:"domains,omitempty"`

	// Site-level WebAccel credential-health axis. It is site-level, not
	// per-domain, because the WebAccel API token gates our control plane (purge,
	// probe, rotate) rather than Sakura's edge: a failing token never collapses
	// into a per-domain cdn_state, and the rows still render as routed via
	// WebAccel.
	CdnCredentialsHealth              string `json:"cdn_credentials_health"`
	CdnCredentialsLastOkAt            string `json:"cdn_credentials_last_ok_at,omitempty"`
	CdnCredentialsLastFailedAt        string `json:"cdn_credentials_last_failed_at,omitempty"`
	CdnCredentialsConsecutiveFailures int    `json:"cdn_credentials_consecutive_failures,omitempty"`
	CdnCredentialsErrorReason         string `json:"cdn_credentials_error_reason,omitempty"`

	// WebAccel resources awaiting `cdn cleanup`, counted over both active
	// non-webaccel-mode rows and tombstoned rows (so a removed domain's orphan
	// still counts), plus the subset blocked by credentials that are no longer
	// valid.
	CleanupOrphanCount  int `json:"cleanup_orphan_count,omitempty"`
	CleanupBlockedCount int `json:"cleanup_blocked_count,omitempty"`

	// The resources a pending `cdn cleanup` still has to delete, and those of
	// them blocked by credentials that are no longer valid; both zero when no
	// cleanup is pending. A cleanup covers only the resources that were
	// orphaned when it was asked for, so these can fall to zero while the pair
	// above still counts a resource orphaned later. Pointers, because an older
	// server sends neither and its absence must not read as a finished cleanup.
	CleanupRequestedCount        *int `json:"cleanup_requested_count,omitempty"`
	CleanupRequestedBlockedCount *int `json:"cleanup_requested_blocked_count,omitempty"`
}

// DNSRecord is one entry in dns_records_expected, a record the customer must
// (or for Cloudflare DCV, may) add at their registrar.
//
// Type is one of "a" | "cname" | "txt" | "alias_or_aname". The "alias_or_aname"
// type is virtual: the customer's provider resolves it to A records, so probes
// never query it directly and renderers offer it as ALIAS or ANAME, whichever
// that provider supports.
//
// Purpose is "primary" (gates the DNS-axis state to "serving"), "validation"
// (Cloudflare DCV, orthogonal to state, gates cdn_state) or "ownership" (the
// WebAccel TXT proving domain ownership before the flip-last go-live).
//
// AlternativeGroup is "" for a standalone record, or a group name
// ("apex_primary") meaning this record is one option in a pick-one set,
// satisfied as soon as any required member matches. Apex domains use it, where A
// records and ALIAS/ANAME are mutually exclusive at the same name.
type DNSRecord struct {
	Name             string `json:"name"`
	Type             string `json:"type"`
	Value            string `json:"value"`
	Purpose          string `json:"purpose"`
	Required         bool   `json:"required"`
	AlternativeGroup string `json:"alternative_group,omitempty"`
}

// DNSRecordObserved is one entry in the server's dns_observed value, the most
// recent probe's resolver answers grouped by (Name, Type). It is a pure
// observation: the match verdict is derived server-side and surfaced on
// Domain.DnsVerdict and Domain.DnsMatchedAlternative, never baked into the
// entries.
//
// Values is the union of resolver answers (deduped, sorted), nil for
// alias_or_aname placeholders since the type is not queryable and the sibling A
// entry carries the wire-level result. AliasResolved is the resolved dns_target
// A set carried alongside the apex (name, a) entry, the comparison source for
// the ALIAS/ANAME path.
//
// ObserveError and ObserveErrorAt carry this record's last transient probe
// failure, where the resolver could not be reached (SERVFAIL, timeout, network).
// The server clears both on the next definitive observation, so a set error
// always means the latest probe of this record could not confirm it. The
// alias_or_aname placeholders never carry them; the sibling A entry does.
type DNSRecordObserved struct {
	Name             string   `json:"name"`
	Type             string   `json:"type"`
	Values           []string `json:"values"`
	AlternativeGroup string   `json:"alternative_group,omitempty"`
	AliasResolved    []string `json:"alias_resolved,omitempty"`
	ObserveError     string   `json:"observe_error,omitempty"`
	ObserveErrorAt   string   `json:"observe_error_at,omitempty"`
}

// CDNDomainStatus is a single domain entry in the CDN status response. CDNID is
// the per-domain provider-specific identifier (a WebAccel site ID, say), present
// only when the site uses a CDN mode that requires per-domain IDs. DCV records
// arrive in DNSRecordsExpected with Purpose "validation"; there is no dedicated
// field for them.
type CDNDomainStatus struct {
	Domain string `json:"domain"`
	CDNID  string `json:"cdn_id,omitempty"`

	CdnState              string    `json:"cdn_state,omitempty"`
	CdnStateObserved      string    `json:"cdn_state_observed,omitempty"`
	CdnHealth             CdnHealth `json:"cdn_health"`
	CfLastCheckedAt       string    `json:"cf_last_checked_at,omitempty"`
	WebaccelLastCheckedAt string    `json:"webaccel_last_checked_at,omitempty"`

	// WebAccel go-live observed facts: per-domain timestamp latches plus an
	// ownership status, which the CLI projects into the go-live milestones
	// (resource ready, ownership verified, enabled, routed).
	//
	// Under BYO, WebaccelRoutedObservedAt means the customer's delivery CNAME
	// resolves directly to the subdomain, a record they published and we observe,
	// not that our own indirection flip landed; no consumer may read it that way.
	// WebaccelEnabledObservedAt is also the key the renderer dispatches on to
	// tell the two awaiting_verification sub-states apart, publish-TXT from
	// publish-delivery. The cert latch is best-effort: the SSL milestone gates on
	// the client's own check. All the latches are forward-only, so a Ctrl-C and
	// re-run resumes where it left off.
	WebaccelSubdomain           string `json:"webaccel_subdomain,omitempty"`
	WebaccelOwnershipObservedAt string `json:"webaccel_ownership_observed_at,omitempty"`
	WebaccelOwnershipStatus     string `json:"webaccel_ownership_status,omitempty"`
	WebaccelEnabledObservedAt   string `json:"webaccel_enabled_observed_at,omitempty"`
	WebaccelRoutedObservedAt    string `json:"webaccel_routed_observed_at,omitempty"`
	WebaccelCertObservedAt      string `json:"webaccel_cert_observed_at,omitempty"`

	// The customer-DNS axis fields the cdn status endpoint shares with the domain
	// payload, carrying the same server-derived verdict.
	DNSRecordsExpected    []DNSRecord         `json:"dns_records_expected,omitempty"`
	DNSRecordsObserved    []DNSRecordObserved `json:"dns_observed,omitempty"`
	DnsVerdict            string              `json:"dns_verdict,omitempty"`
	DnsMatchedAlternative string              `json:"dns_matched_alternative,omitempty"`

	// Per-domain purge-health fields, the same five Domain carries and with the
	// same meaning.
	CdnPurgeHealth              string `json:"cdn_purge_health"`
	CdnPurgeLastOkAt            string `json:"cdn_purge_last_ok_at,omitempty"`
	CdnPurgeLastFailedAt        string `json:"cdn_purge_last_failed_at,omitempty"`
	CdnPurgeConsecutiveFailures int    `json:"cdn_purge_consecutive_failures,omitempty"`
	CdnPurgeErrorReason         string `json:"cdn_purge_error_reason,omitempty"`
}

// ErrorResponse is returned by the API on errors.
type ErrorResponse struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	SiteID  string `json:"site_id,omitempty"`

	// Subdomain is the subdomain of the site a domain_on_other_site refusal
	// names: the one of the account's sites the host is attached to.
	Subdomain string `json:"subdomain,omitempty"`

	// RetryAfter is the whole seconds the server asks the client to wait.
	// Register's rate_limited refusal carries it in the body, beside a Retry-After
	// header holding the same number, which is not read. StartFormTest's
	// form_test_rate_limited refusal carries it in the Retry-After header alone,
	// and that one route fills it from the header. Zero means the server did not
	// say, as an older one does not.
	RetryAfter int `json:"retry_after,omitempty"`

	// State is the form's state a form_not_mailing refusal of a form test names:
	// waiting, declined or bouncing.
	State string `json:"state,omitempty"`

	// AttemptsLeft is how many failed attempts the code has left, carried by an
	// invalid_code refusal from verify only when the request's secret is the one
	// the code was issued to. It is a pointer because 0, no attempts left, is an
	// answer of its own, while nil means the server did not say.
	AttemptsLeft *int `json:"attempts_left,omitempty"`

	// Key and Sites are carried by the two refusals of a deploy key that
	// reached past its scope, deploy_key_refused and site_not_in_key: the key
	// the request was made with, and the sites it is bound to, in the key's
	// order. Site, on site_not_in_key only, is the site of the account the key
	// was refused.
	Key   *KeyInfo      `json:"key,omitempty"`
	Sites []LabeledSite `json:"sites,omitempty"`
	Site  *LabeledSite  `json:"site,omitempty"`

	// Reference is the site that a key_site_not_found refusal, or the
	// site_not_found answer to a forms listing, could not match, as the server
	// echoes it: normalized, and expanded to a full subdomain host when it
	// holds no dot, so it may name a host the user never typed.
	Reference string `json:"reference,omitempty"`

	// Limit is the most deploy keys an account may hold, carried by a
	// deploy_key_limit refusal. Zero means the server did not say.
	Limit int `json:"limit,omitempty"`
}

// LabeledSite is a site as the API names it to a person: its ID, and its
// label, the site's canonical domain when it has one and its full subdomain
// host otherwise. A site that is no longer active is labelled with its ID.
type LabeledSite struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

func (e *ErrorResponse) Error() string {
	return e.Message
}

// ErrUpgradeRequired is returned when the server refuses this CLI version. Its
// text is the whole message the user sees, so callers that print an error
// verbatim need no arm of their own; callers that render per-code copy match it
// with errors.Is. The message is looked up when it is printed rather than here,
// since this value is built during package initialization, before the language
// is resolved.
var ErrUpgradeRequired = i18n.NewError("api.err_upgrade_required")

// MapError translates common API error codes into user-friendly error messages,
// looked up from the message catalog so they render in the language the CLI
// settled on. It returns the original error unchanged if it is not an
// *ErrorResponse (possibly wrapped) or its code is unrecognized.
//
// Several arms return the server's own message verbatim rather than a local
// copy: that message names a particular thing this side does not hold (a size,
// a cap, a host, a colliding id, or what made an upload invalid), which a copy
// here would lose.
//
// The daily upload budget refusals, upload_budget_exhausted and
// platform_budget_exhausted, have no arm on purpose: their message names things
// only the server holds, such as the deploy's charge, what is left of the budget
// and when it resets, so the server's message is the copy.
func MapError(err error) error {
	var apiErr *ErrorResponse
	if !errors.As(err, &apiErr) {
		return err
	}
	switch apiErr.Code {
	case "site_deleted":
		// The server refuses every state-changing request on a site whose
		// teardown was accepted. The deploy guard prints the same line before it
		// packs anything, so one entry serves both.
		return errors.New(i18n.T("api.err_site_torn_down"))
	case "site_not_found":
		return errors.New(i18n.T("api.err_site_not_found"))
	case "unauthorized":
		return UnauthorizedError()
	case "tarball_invalid":
		return errors.New(apiErr.Message)
	case "deploy_too_large", "deploy_too_many_files", "config_too_large":
		return errors.New(apiErr.Message)
	case "site_limit_reached":
		return errors.New(apiErr.Message)
	case "invalid_subdomain":
		return errors.New(i18n.T("api.err_invalid_subdomain"))
	case "subdomain_reserved":
		return errors.New(i18n.T("api.err_subdomain_reserved"))
	case "subdomain_taken":
		return errors.New(i18n.T("api.err_subdomain_taken"))
	case "domain_taken":
		// The server never says whose site holds the host, since a foreign one
		// must stay invisible, so the copy can only name the remedy for the case
		// the user can act on.
		return errors.New(i18n.T("api.err_domain_taken"))
	case "domain_not_registered":
		// The set/add gate: attaching requires a verified registration covering
		// the host.
		return errors.New(apiErr.Message)
	case "domain_in_use":
		// Unregister blocked while a site still attaches a host under the
		// registration.
		return errors.New(apiErr.Message)
	case "registration_limit":
		return errors.New(i18n.T("api.err_registration_limit"))
	case "domain_reserved":
		return errors.New(i18n.T("api.err_domain_reserved"))
	case "canonical_exists":
		return errors.New(i18n.T("api.err_canonical_exists"))
	case "no_canonical":
		return errors.New(i18n.T("api.err_no_canonical"))
	case "has_redirect_domains":
		return errors.New(i18n.T("api.err_has_redirect_domains"))
	case "is_canonical":
		return errors.New(i18n.T("api.err_is_canonical"))
	case "domain_not_found":
		return errors.New(i18n.T("api.err_domain_not_found"))
	case "rate_limited":
		// The per-account recheck limiter. Automatic checks keep running
		// regardless, so this is not a failure the user must act on.
		return errors.New(i18n.T("api.err_rate_limited"))
	case "deploy_rate_limited":
		// A distinct code from rate_limited so a deploy flood never inherits the
		// recheck copy above.
		return errors.New(i18n.T("api.err_deploy_rate_limited"))
	case "register_rate_limited":
		// Distinct again, so a register flood inherits neither copy above.
		return errors.New(i18n.T("api.err_register_rate_limited"))
	case "rollback_rate_limited":
		// Distinct again, so a rollback flood inherits none of the copies above.
		return errors.New(i18n.T("api.err_rollback_rate_limited"))
	case "key_create_rate_limited":
		// Distinct again. The limit is counted over an hour, so the copy says
		// later rather than in a moment.
		return errors.New(i18n.T("api.err_key_create_rate_limited"))
	case "email_rate_limited":
		// Distinct again, so a flood of address registrations inherits none of
		// the copies above.
		return errors.New(i18n.T("api.err_email_rate_limited"))
	case "confirmation_queue_full":
		// Worded by the catalog rather than echoed, so the refusal has its
		// Japanese. The line names 10, the published cap; the server's own
		// message names the cap it runs with, which is the same in production.
		return errors.New(i18n.T("api.err_confirmation_queue_full"))
	case "deploy_key_refused", "site_not_in_key", "key_site_not_found", "deploy_key_limit":
		return deployKeyError(apiErr)
	case "invalid_domain":
		return errors.New(i18n.T("api.err_invalid_domain"))
	case "deploy_not_found":
		return errors.New(i18n.T("api.err_deploy_not_found"))
	case "already_live":
		return errors.New(i18n.T("api.err_already_live"))
	case "deploy_id_conflict":
		return errors.New(apiErr.Message)
	case "invalid_mode":
		return errors.New(i18n.T("api.err_invalid_mode"))
	case "no_cdn_configured":
		return errors.New(i18n.T("api.err_no_cdn_configured"))
	case "no_live_deploy":
		return errors.New(i18n.T("api.err_no_live_deploy"))
	case "apex_unsupported_for_cloudflare":
		// Cloudflare for SaaS cannot route an apex content-serving domain on our
		// plan. The server's message lists each offending domain with its www
		// suggestion.
		return errors.New(apiErr.Message)
	case "requires_webaccel_mode":
		return errors.New(i18n.T("api.err_requires_webaccel_mode"))
	case "invalid_webaccel_credentials":
		// Eager validation: the token was checked at set time and Sakura rejected
		// it (401), so the copy can say exactly where to re-mint one.
		return errors.New(i18n.T("api.err_invalid_webaccel_credentials"))
	default:
		return err
	}
}

// deployKeyError words the refusals a deploy key, or the creation of one, can
// meet, from the fields their bodies carry. The server always fills those
// fields, but a body that leaves a slot with nothing to show gets the line that
// names no particulars, so no sentence prints with a hole in it.
func deployKeyError(apiErr *ErrorResponse) error {
	switch apiErr.Code {
	case "deploy_key_refused":
		name, sites := deployKeyName(apiErr.Key), siteLabels(apiErr.Sites)
		if name == "" || sites == "" {
			return errors.New(i18n.T("api.err_deploy_key_refused_generic"))
		}
		return errors.New(i18n.Tf("api.err_deploy_key_refused", name, sites))
	case "site_not_in_key":
		name, sites := deployKeyName(apiErr.Key), siteLabels(apiErr.Sites)
		var refused string
		if apiErr.Site != nil {
			refused = siteLabel(*apiErr.Site)
		}
		if name == "" || sites == "" || refused == "" {
			return errors.New(i18n.T("api.err_site_not_in_key_generic"))
		}
		return errors.New(i18n.Tf("api.err_site_not_in_key", name, refused, sites))
	case "key_site_not_found":
		if apiErr.Reference == "" {
			return errors.New(i18n.T("api.err_key_site_not_found_generic"))
		}
		return errors.New(i18n.Tf("api.err_key_site_not_found", keyname.Escape(apiErr.Reference)))
	case "deploy_key_limit":
		if apiErr.Limit <= 0 {
			return errors.New(i18n.T("api.err_deploy_key_limit_generic"))
		}
		return errors.New(i18n.Tf("api.err_deploy_key_limit", apiErr.Limit))
	default:
		return apiErr
	}
}

// deployKeyName is the escaped name of the key a refusal names, or "" when it
// names none.
func deployKeyName(key *KeyInfo) string {
	if key == nil {
		return ""
	}
	return keyname.Escape(key.Name)
}

// siteLabel is how a site is shown in a line of copy: its label, or its ID when
// it has none, as the server labels a site that is no longer active, escaped
// either way since both come from the server. It is "" for a site with
// neither.
func siteLabel(site LabeledSite) string {
	if site.Label != "" {
		return keyname.Escape(site.Label)
	}
	return keyname.Escape(site.ID)
}

// siteLabels joins the labels of sites, in their order, with the list
// separator of the language in force. A site with nothing to show is left out,
// and it is "" when none has anything. It is the one rendering of a list of
// sites: the deploy-key refusals here, the Sites column of `key list` and the
// Sites row of `status` all print it, so a label is escaped and joined the same
// way wherever it appears.
func siteLabels(sites []LabeledSite) string {
	labels := make([]string, 0, len(sites))
	for _, site := range sites {
		if label := siteLabel(site); label != "" {
			labels = append(labels, label)
		}
	}
	return strings.Join(labels, i18n.T("common.list_separator"))
}

// RegisterResponse is the response from POST /v1/auth/register.
type RegisterResponse struct {
	Message string `json:"message"`

	// Status is "sent" when a new code went out, or "pending" when nothing was
	// sent because the request's secret hash is the one stored with a code that
	// can still be used. An older server leaves it empty, and it sent a code.
	Status string `json:"status"`

	// ExpiresIn is the seconds until the code the client should now use
	// expires. Zero means the server did not send it; it never answers 0.
	ExpiresIn int `json:"expires_in"`
}

// VerifyResponse is the response from POST /v1/auth/verify. Key is nil when the
// server does not report the key it issued, as an older one does not. Revoked
// lists the other keys of the account the verify revoked, in list order; the
// server sends it only when the request asked for the revoke.
type VerifyResponse struct {
	APIKey  string    `json:"api_key"`
	Key     *KeyInfo  `json:"key"`
	Revoked []KeyInfo `json:"revoked"`
}

// KeyInfo identifies an API key: the ID that is its public handle, and its
// name.
type KeyInfo struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Key is an API key of the account as the key routes describe it. Kind and
// ResourceIDs say what the key may act on: a login key acts on the whole
// account and carries no resource IDs, while a deploy key names the sites it is
// bound to. Sites is those same sites, labelled, in the order of ResourceIDs; it
// is nil for a login key, which the server sends as null, and for a server too
// old to send it at all. CreatedAt is when the key was issued, and LastUsedAt
// when it was last used, both RFC 3339 in UTC; LastUsedAt is nil for a key
// never used. Current marks the key the request was made with.
type Key struct {
	ID          string        `json:"id"`
	Name        string        `json:"name"`
	Kind        string        `json:"kind"`
	ResourceIDs []string      `json:"resource_ids"`
	Sites       []LabeledSite `json:"sites"`
	CreatedAt   string        `json:"created_at"`
	LastUsedAt  *string       `json:"last_used_at"`
	Current     bool          `json:"current"`
}

// SitesText is the text that names the sites a limited key may act on: the
// labels the server sent, or, when those yield nothing (no sites at all, an
// empty list, or entries with neither label nor ID), the resource IDs the key
// names, rendered the same way. It is "" only when the key names nothing to
// show, so a limited key is never shown with a hole. It is meaningful for a
// non-login key; a login key acts on the whole account.
func (k Key) SitesText() string {
	if text := siteLabels(k.Sites); text != "" {
		return text
	}
	byID := make([]LabeledSite, len(k.ResourceIDs))
	for i, id := range k.ResourceIDs {
		byID[i] = LabeledSite{ID: id}
	}
	return siteLabels(byID)
}

// KindText is the key's kind as the CLI prints it: the two kinds it knows,
// login and deploy, in the words of the language in force, and any other kind
// as the server sent it, so a kind added on the server later still shows
// something true. It is for display only; a decision on the kind reads Kind.
func (k Key) KindText() string {
	switch k.Kind {
	case "login":
		return i18n.T("key.kind_login")
	case "deploy":
		return i18n.T("key.kind_deploy")
	default:
		return k.Kind
	}
}

// KeyList is the response from GET /v1/keys.
type KeyList struct {
	Keys []Key `json:"keys"`
}

type keyResponse struct {
	Key Key `json:"key"`
}

type revokedKeyResponse struct {
	Key KeyInfo `json:"key"`
}

// Register calls POST /v1/auth/register. With resend false the server answers
// "pending" instead of sending a code when secretHash is the one stored with a
// code that can still be used; with resend true it asks for a new code. The
// field always goes out as a JSON boolean, since the server refuses any other
// value.
func (c *Client) Register(email string, tosAccepted bool, secretHash string, resend bool) (*RegisterResponse, error) {
	body := map[string]any{
		"email":        email,
		"tos_accepted": tosAccepted,
		"secret_hash":  secretHash,
		"resend":       resend,
	}

	var result RegisterResponse
	if err := c.doJSON("POST", "/v1/auth/register", body, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// Verify calls POST /v1/auth/verify. The name is what the issued key will be
// called. An empty one is left out of the body, since the server refuses an
// empty name and names the key itself when none is sent. With revokeOthers the
// server also revokes every other key of the account, in the same step that
// issues this one; without it the field is left out, which the server reads as
// false.
func (c *Client) Verify(email, code, secret, name string, revokeOthers bool) (*VerifyResponse, error) {
	body := map[string]any{
		"email":  email,
		"code":   code,
		"secret": secret,
	}
	if name != "" {
		body["name"] = name
	}
	if revokeOthers {
		body["revoke_others"] = true
	}

	var result VerifyResponse
	if err := c.doJSON("POST", "/v1/auth/verify", body, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// ListKeys calls GET /v1/keys (authenticated, account-scoped). It returns every
// key of the account, oldest first.
func (c *Client) ListKeys() ([]Key, error) {
	var result KeyList
	if err := c.doJSON("GET", "/v1/keys", nil, &result); err != nil {
		return nil, err
	}
	return result.Keys, nil
}

// CurrentKey calls GET /v1/keys/current (authenticated): the key this client
// authenticates with, as the list would show it.
//
// An answer that names no key is an error, as it is for RevokeCurrentKey, since
// a 200 may carry an empty object and status, which renders the Key row from
// the key, would misread one.
func (c *Client) CurrentKey() (*Key, error) {
	var result keyResponse
	if err := c.doJSON("GET", "/v1/keys/current", nil, &result); err != nil {
		return nil, err
	}
	if result.Key.ID == "" {
		return nil, errResponseNamesNoKey()
	}
	return &result.Key, nil
}

// RenameKey calls PATCH /v1/keys/:id (authenticated) and returns the key as the
// server stored it. An id that is no key of the account fails with
// key_not_found.
func (c *Client) RenameKey(id, name string) (*Key, error) {
	body := map[string]string{"name": name}
	var result keyResponse
	if err := c.doJSON("PATCH", "/v1/keys/"+url.PathEscape(id), body, &result); err != nil {
		return nil, err
	}
	return &result.Key, nil
}

// CreatedKey is the answer to POST /v1/keys: the new deploy key, described as
// the list describes a key, and APIKey, the key itself, which the server shows
// in this answer only.
type CreatedKey struct {
	Key    Key    `json:"key"`
	APIKey string `json:"api_key"`
}

// CreateKey calls POST /v1/keys (authenticated) to create a deploy key bound to
// the sites named, in the order given. An empty name is left out of the body
// rather than sent, since the server refuses an empty or null name and applies
// its default only to an absent one, so the default lives on the server alone.
//
// An answer that carries no key is an error: a 2xx may carry an empty object,
// and the caller would print an empty line where the key belongs.
func (c *Client) CreateKey(name string, sites []string) (*CreatedKey, error) {
	body := map[string]any{"sites": sites}
	if name != "" {
		body["name"] = name
	}

	var result CreatedKey
	if err := c.doJSON("POST", "/v1/keys", body, &result); err != nil {
		return nil, err
	}
	if result.APIKey == "" {
		return nil, errResponseNamesNoKey()
	}
	return &result, nil
}

// RotatedKey is the answer to POST /v1/keys/:id/rotate. Key describes the new
// deploy key as the list describes a key. APIKey is the key itself, which the
// server shows in this answer only. Replaced holds the ID and name of the key
// it replaced, which no longer exists.
type RotatedKey struct {
	Key      Key     `json:"key"`
	APIKey   string  `json:"api_key"`
	Replaced KeyInfo `json:"replaced"`
}

// RotateKey calls POST /v1/keys/:id/rotate (authenticated) to replace the
// deploy key id with a new one of the same name and sites, revoking the old
// one in the same step. The request carries no body. A login key is refused
// with key_not_rotatable, and an id that is no key of the account fails with
// key_not_found.
//
// An answer that carries no key is an error, as it is for CreateKey: the
// caller would print an empty line where the key belongs, and the old key may
// already be gone.
func (c *Client) RotateKey(id string) (*RotatedKey, error) {
	var result RotatedKey
	if err := c.doJSON("POST", "/v1/keys/"+url.PathEscape(id)+"/rotate", nil, &result); err != nil {
		return nil, err
	}
	if result.APIKey == "" {
		return nil, errResponseNamesNoKey()
	}
	return &result, nil
}

// RevokeKey calls DELETE /v1/keys/:id (authenticated) and returns the ID and
// name of the key it revoked. The key this client authenticates with is refused
// with current_key, and an id that is no key of the account fails with
// key_not_found.
func (c *Client) RevokeKey(id string) (*KeyInfo, error) {
	var result revokedKeyResponse
	if err := c.doJSON("DELETE", "/v1/keys/"+url.PathEscape(id), nil, &result); err != nil {
		return nil, err
	}
	return &result.Key, nil
}

// errUnsafeRedirect is what a request fails with when the server redirects it
// to one of another method, one that no longer carries the API key, or one that
// moves from https to http; doRaw says why each is refused. Its message is
// looked up when it is printed, since this value is built before the language
// is resolved.
var errUnsafeRedirect = i18n.NewError("api.err_unsafe_redirect")

// errResponseNamesNoKey is what a read or revoke of the current key fails with
// when its answer names no key. It is built on each call so it renders in the
// language in force.
func errResponseNamesNoKey() error {
	return fmt.Errorf("%s: %w", i18n.T("api.err_parse_response"), errors.New(i18n.T("api.err_response_names_no_key")))
}

// RevokeCurrentKey calls DELETE /v1/keys/current (authenticated): it revokes
// the key this client authenticates with and returns its ID and name.
//
// An answer that names no key is an error: a 200 may carry an empty object,
// which does not say which key was revoked, and the caller deletes the saved
// key on success.
func (c *Client) RevokeCurrentKey() (*KeyInfo, error) {
	var result revokedKeyResponse
	if err := c.doJSON("DELETE", "/v1/keys/current", nil, &result); err != nil {
		return nil, err
	}
	if result.Key.ID == "" {
		return nil, errResponseNamesNoKey()
	}
	return &result.Key, nil
}

// Form is one form of the account as the forms routes describe it. Label is
// its form address, the site's printed host and the form's name joined by `/`.
// State is the form's state (ready, waiting, declined, bouncing, or
// not_declared for a form Declared false). SuccessPath is nil for a form with
// no success page. Hosts are the site's hosts, sorted, and empty for a form no
// longer declared. Every string that came from a `_forms` file (Name, Label,
// Path, SuccessPath, To.Address) is untrusted text, returned as stored.
type Form struct {
	ID          string      `json:"id"`
	Name        string      `json:"name"`
	Label       string      `json:"label"`
	Site        LabeledSite `json:"site"`
	Path        string      `json:"path"`
	Declared    bool        `json:"declared"`
	State       string      `json:"state"`
	To          FormTo      `json:"to"`
	SuccessPath *string     `json:"success_path"`
	Hosts       []string    `json:"hosts"`
	Stored      FormStored  `json:"stored"`
	MailedToday int         `json:"mailed_today"`
	Refused     FormRefused `json:"refused"`
}

// FormTo is a form's destination with its address state. The account's login
// address is LoginAddress true, with no Address: the forms routes never return
// it. Otherwise State is waiting, confirmed, declined or bouncing.
type FormTo struct {
	LoginAddress bool   `json:"login_address"`
	Address      string `json:"address,omitempty"`
	State        string `json:"state"`
}

// FormStored counts a form's stored submissions. Total leaves the honeypot hits
// out, and Honeypot counts them apart. WaitingForNotice is how many of the
// waiting ones wait for a deploy's account notice.
type FormStored struct {
	Total            int             `json:"total"`
	Honeypot         int             `json:"honeypot"`
	ByMailState      MailStateCounts `json:"by_mail_state"`
	WaitingForNotice int             `json:"waiting_for_notice"`
}

// MailStateCounts counts a form's stored submissions, honeypot hits apart, in
// each mail state they can be in.
type MailStateCounts struct {
	Mailed   int `json:"mailed"`
	Waiting  int `json:"waiting"`
	Retrying int `json:"retrying"`
	Failed   int `json:"failed"`
	Held     int `json:"held"`
}

// FormRefused counts the posts a form refused in the last 14 days. ByReason
// holds a non-zero count for each rule that refused any, keyed by the rule.
type FormRefused struct {
	Total    int            `json:"total"`
	ByReason map[string]int `json:"by_reason"`
}

// FormList is the answer to GET /v1/forms. Site is the site the listing was
// asked for, nil when it covers the whole account. UnknownNames counts the
// posts of the last 14 days refused to a name the site has no form for, and is
// nil when the listing covers the whole account. Change is what a deploy or
// rollback changed about the site's forms, asked for by its sync attempt; it
// is nil when it was not asked for, and when the server keeps no record for
// that sync attempt, which reads as a change that changed nothing.
type FormList struct {
	Forms        []Form       `json:"forms"`
	Site         *LabeledSite `json:"site"`
	UnknownNames *FormRefused `json:"unknown_names"`
	Change       *FormsChange `json:"change"`
}

// FormsChange is what one deploy or rollback changed about its site's forms
// when it went live. Kind is deploy or rollback, and DeployID the deploy whose
// `_forms` was applied. Declared lists every form that `_forms` declared, with
// the destination it gave the form; Added and NoLongerDeclared the forms it
// added and stopped declaring; DestinationChanged the forms whose destination
// it changed; Confirmations the confirmation mails it prompted. Notice is the
// state of the account notice the change prompted (sending, gathered or sent),
// nil when it prompted none. Every label and address came from a `_forms` file
// and is untrusted text, returned as stored; the deploy id is the server's,
// shown under the same rule.
type FormsChange struct {
	Kind               string               `json:"kind"`
	DeployID           string               `json:"deploy_id"`
	AppliedAt          string               `json:"applied_at"`
	Declared           []DeclaredForm       `json:"declared"`
	Added              []ChangedForm        `json:"added"`
	NoLongerDeclared   []ChangedForm        `json:"no_longer_declared"`
	DestinationChanged []DestinationChange  `json:"destination_changed"`
	Confirmations      []ChangeConfirmation `json:"confirmations"`
	Notice             *string              `json:"notice"`
}

// ChangedForm names a form in a change by its ID and its form address.
type ChangedForm struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// DeclaredForm is a form a change's `_forms` declared. To is the destination
// it gave the form, nil when the server no longer holds that address.
type DeclaredForm struct {
	ID    string             `json:"id"`
	Label string             `json:"label"`
	To    *ChangeDestination `json:"to"`
}

// DestinationChange is a form whose destination a change replaced. From and
// To are the destination before and after, each nil when the server no longer
// holds that address.
type DestinationChange struct {
	Form ChangedForm        `json:"form"`
	From *ChangeDestination `json:"from"`
	To   *ChangeDestination `json:"to"`
}

// ChangeDestination is a destination as a change records it: the account's
// login address is LoginAddress true, with no Address, since the forms routes
// never return it; any other is its Address.
type ChangeDestination struct {
	LoginAddress bool   `json:"login_address"`
	Address      string `json:"address,omitempty"`
}

// ChangeConfirmation is a confirmation mail a change prompted to Address.
// Status is sending, sent, failed, after_notice, queued or dropped. Reason and
// NotBefore are set only for a queued mail, as EmailQueued's are, and are left
// out of the encoding otherwise, as the wire leaves them out. An address the
// change named whose mail the server will not send, or did not, has no entry.
type ChangeConfirmation struct {
	Address   string `json:"address"`
	Status    string `json:"status"`
	Reason    string `json:"reason,omitempty"`
	NotBefore string `json:"not_before,omitempty"`
}

type formResponse struct {
	Form *Form `json:"form"`
}

// Submission is one stored submission of a form. ReceivedAt is an ISO 8601
// UTC time to the second. Origin is the host of the post's Origin, nil for a
// post with none. Flags holds any of no_origin, honeypot and test. WaitingFor is
// destination or deploy_notice for a waiting submission that waits on one of
// them, and nil otherwise. MailedTo is where its mail was handed over, nil
// until it has been. Host, Origin and every field are untrusted text, returned
// as stored.
type Submission struct {
	ID         string            `json:"id"`
	ReceivedAt string            `json:"received_at"`
	Host       string            `json:"host"`
	Origin     *string           `json:"origin"`
	Flags      []string          `json:"flags"`
	MailState  string            `json:"mail_state"`
	WaitingFor *string           `json:"waiting_for"`
	MailedTo   *MailedTo         `json:"mailed_to"`
	Fields     []SubmissionField `json:"fields"`
}

// SubmissionField is one posted field, in the order the visitor posted them.
type SubmissionField struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// MailedTo names where a submission's mail was handed over: Address is nil when
// it went to the account's login address, which the forms routes never return.
type MailedTo struct {
	LoginAddress bool    `json:"login_address"`
	Address      *string `json:"address"`
}

// SubmissionPage is one page of GET /v1/forms/:id/submissions, newest first.
// Next is the cursor of the following page, nil on the last one.
type SubmissionPage struct {
	Submissions []Submission `json:"submissions"`
	Next        *string      `json:"next"`
}

// ListForms calls GET /v1/forms (authenticated): the account's forms, or with
// site the forms of the one site it names, ordered by label. An empty site
// sends no query, and the server refuses a deploy key that listing with
// deploy_key_refused. A site that names no active site of the account fails
// with site_not_found, whose Reference is the site as the server normalised
// it. A deploy key may name one of its own sites, and any other site fails
// with site_not_found, as a site that matches nothing.
func (c *Client) ListForms(site string) (*FormList, error) {
	path := "/v1/forms"
	if site != "" {
		path += "?" + url.Values{"site": {site}}.Encode()
	}
	var result FormList
	if err := c.doJSON("GET", path, nil, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// SiteForms calls GET /v1/forms for the site with ID siteID (authenticated; a
// deploy key may call it for one of its own sites). A non-zero change is the
// sync attempt id a deploy or rollback of that site answered with, sent as
// `change`, so the answer's Change says what that deploy or rollback changed
// about the site's forms; a zero change sends no `change`, and Change is nil.
func (c *Client) SiteForms(siteID string, change int64) (*FormList, error) {
	query := url.Values{"site": {siteID}}
	if change != 0 {
		query.Set("change", strconv.FormatInt(change, 10))
	}
	var result FormList
	if err := c.doJSON("GET", "/v1/forms?"+query.Encode(), nil, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// GetForm calls GET /v1/forms/:id (authenticated, login key only). An id that
// names no form the account's listing holds fails with form_not_found.
//
// An answer that names no form is an error, as it is for CurrentKey, since the
// caller would otherwise print a form with every row empty.
func (c *Client) GetForm(id string) (*Form, error) {
	var result formResponse
	if err := c.doJSON("GET", "/v1/forms/"+url.PathEscape(id), nil, &result); err != nil {
		return nil, err
	}
	if result.Form == nil || result.Form.ID == "" {
		return nil, fmt.Errorf("%s: %w", i18n.T("api.err_parse_response"), errors.New(i18n.T("api.err_response_names_no_form")))
	}
	return result.Form, nil
}

// ListSubmissions calls GET /v1/forms/:id/submissions (authenticated, login key
// only): one page of the form's stored submissions, newest first. limit is
// always sent; before, a previous page's Next, only when it is not empty; and
// honeypot=true only when honeypot hits are asked for, which are left out
// otherwise.
func (c *Client) ListSubmissions(id, before string, limit int, honeypot bool) (*SubmissionPage, error) {
	query := url.Values{"limit": {strconv.Itoa(limit)}}
	if before != "" {
		query.Set("before", before)
	}
	if honeypot {
		query.Set("honeypot", "true")
	}
	var result SubmissionPage
	if err := c.doJSON("GET", "/v1/forms/"+url.PathEscape(id)+"/submissions?"+query.Encode(), nil, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// StartedFormTest is the answer to starting a form test: the test's ID, the
// URL a test post goes to, the token that marks that post as this test, and
// when the token expires. The token is a secret: it is sent in the test post's
// header and shown nowhere, never printed, logged or put in an error.
type StartedFormTest struct {
	ID        string `json:"id"`
	URL       string `json:"url"`
	Token     string `json:"token"`
	ExpiresAt string `json:"expires_at"`
}

// FormTest is a form test as the server judged it. State is issued, expired,
// stored, refused or failed; Refusal is the key of the rule that refused the
// test post, nil unless it was refused; Submission is the stored test
// submission, nil until one is stored and again once it is purged.
type FormTest struct {
	ID         string      `json:"id"`
	State      string      `json:"state"`
	Refusal    *string     `json:"refusal"`
	Submission *Submission `json:"submission"`
}

type startedFormTestResponse struct {
	Test *StartedFormTest `json:"test"`
}

type formTestResponse struct {
	Test *FormTest `json:"test"`
}

// StartFormTest calls POST /v1/forms/:id/tests (authenticated, login key
// only) with no body. Its form_test_rate_limited refusal carries the wait in
// the Retry-After header alone, so that refusal comes back with RetryAfter set
// from the header; every other refusal is returned as doRaw returns it.
//
// An answer that names no test, or one without the URL or the token a test
// post needs, is an error. The token is only ever held in the returned struct.
func (c *Client) StartFormTest(id string) (*StartedFormTest, error) {
	var result startedFormTestResponse
	var header http.Header
	if err := c.doJSONHeader("POST", "/v1/forms/"+url.PathEscape(id)+"/tests", nil, &result, &header); err != nil {
		var apiErr *ErrorResponse
		if errors.As(err, &apiErr) && apiErr.Code == "form_test_rate_limited" && apiErr.RetryAfter == 0 {
			apiErr.RetryAfter = retryAfterSeconds(header.Get("Retry-After"))
		}
		return nil, err
	}
	if result.Test == nil || result.Test.ID == "" || result.Test.URL == "" || result.Test.Token == "" {
		return nil, errResponseNamesNoTest()
	}
	return result.Test, nil
}

// retryAfterSeconds reads a Retry-After value that is a whole number of
// seconds, digits and nothing else, and 0 for anything else: a date, a sign,
// a fraction, or a number too large for an int.
func retryAfterSeconds(value string) int {
	if value == "" || strings.Trim(value, "0123456789") != "" {
		return 0
	}
	seconds, err := strconv.Atoi(value)
	if err != nil {
		return 0
	}
	return seconds
}

func errResponseNamesNoTest() error {
	return fmt.Errorf("%s: %w", i18n.T("api.err_parse_response"), errors.New(i18n.T("api.err_response_names_no_test")))
}

// GetFormTest calls GET /v1/forms/:id/tests/:test_id (authenticated, login key
// only). A test or form the account cannot see fails with form_not_found. An
// answer that names no test, or no state, is an error.
func (c *Client) GetFormTest(id, testID string) (*FormTest, error) {
	var result formTestResponse
	if err := c.doJSON("GET", "/v1/forms/"+url.PathEscape(id)+"/tests/"+url.PathEscape(testID), nil, &result); err != nil {
		return nil, err
	}
	if result.Test == nil || result.Test.ID == "" || result.Test.State == "" {
		return nil, errResponseNamesNoTest()
	}
	return result.Test, nil
}

// Email is one address of the account as the email routes describe it: the
// account's login address (LoginAddress true, State login_address) or an
// address registered for its forms to mail. State is login_address, waiting,
// confirmed, declined or bouncing. RegisteredAt and Confirmation are nil for
// the login address, whose rendering carries neither. Forms are the declared
// forms that mail the address, ordered by label. Address and every label are
// untrusted text, returned as stored.
type Email struct {
	Address      string             `json:"address"`
	LoginAddress bool               `json:"login_address"`
	State        string             `json:"state"`
	RegisteredAt *string            `json:"registered_at"`
	Confirmation *EmailConfirmation `json:"confirmation"`
	Forms        []EmailForm        `json:"forms"`
}

// EmailConfirmation is where an address's confirmation mails stand, each time
// an ISO 8601 UTC time to the second. LastSentAt is when the last confirmation
// mail was handed to the mail service, and LastBouncedAt when a confirmation
// mail of this account to the address last hard-bounced. LinkExpiresAt is when
// the address's confirm and decline links stop working, past or future, and
// nil before the first mail is taken on, once a link has been used, and
// whenever Pending is not nil. Pending is sending, after_notice or queued
// while a confirmation mail is on its way, and nil otherwise. Queued is set
// only while Pending is queued, and says why the mail waits.
type EmailConfirmation struct {
	LastSentAt    *string      `json:"last_sent_at"`
	LastBouncedAt *string      `json:"last_bounced_at"`
	LinkExpiresAt *string      `json:"link_expires_at"`
	Pending       *string      `json:"pending"`
	Queued        *EmailQueued `json:"queued"`
}

// EmailQueued is why a queued confirmation mail waits. Reason is account_daily
// when the account has sent its 3 confirmation mails of the day, or
// address_unanswered when the address has 3 from this account unanswered.
// NotBefore is the ISO 8601 UTC time that wait ends. Asked is true for a mail
// the account asked for, and false for one a deploy or rollback prompted.
type EmailQueued struct {
	Reason    string `json:"reason"`
	NotBefore string `json:"not_before"`
	Asked     bool   `json:"asked"`
}

// EmailForm is a form that mails an address, named by its ID and its form
// address.
type EmailForm struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

type emailList struct {
	Emails []Email `json:"emails"`
}

// ListEmails calls GET /v1/emails (authenticated, login key only): the
// account's login address first, then every address registered on it, ordered
// by address. A non-empty address is sent as the query value the server
// matches one address by, and an address it matches nothing by answers an
// empty list. The query is built with url.Values, since an address may hold a
// `+`, which the server would read as a space if it were written bare.
func (c *Client) ListEmails(address string) ([]Email, error) {
	path := "/v1/emails"
	if address != "" {
		path += "?" + url.Values{"address": {address}}.Encode()
	}
	var result emailList
	if err := c.doJSON("GET", path, nil, &result); err != nil {
		return nil, err
	}
	return result.Emails, nil
}

// EmailRegistration is the answer to POST /v1/emails. Email is the address's
// rendering after the request, the login address's own when the address named
// is the account's login address. Registered is true when the request added
// the address to the account. Confirmation is sending or queued when this
// request took a confirmation mail on, queued exactly when the rendering's
// Pending is queued, and none otherwise, a mail already on its way included.
type EmailRegistration struct {
	Email        Email  `json:"email"`
	Registered   bool   `json:"registered"`
	Confirmation string `json:"confirmation"`
}

// RegisterEmail calls POST /v1/emails (authenticated, login key only) to
// register an address for the account's forms to mail. The address is sent as
// given, and the server normalises it. resend asks for a new confirmation mail
// to an address already waiting or bouncing, and is always sent, false
// included. Registering an address already on the account is not an error:
// the answer then says what the request did, which may be nothing.
func (c *Client) RegisterEmail(address string, resend bool) (*EmailRegistration, error) {
	body := map[string]any{"address": address, "resend": resend}
	var result EmailRegistration
	if err := c.doJSON("POST", "/v1/emails", body, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// CreateSite calls POST /v1/pages/sites (authenticated).
func (c *Client) CreateSite(subdomain string) (*Site, error) {
	body := map[string]string{"subdomain": subdomain}
	var result Site
	if err := c.doJSON("POST", "/v1/pages/sites", body, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// GetSite calls GET /v1/pages/sites/:id (authenticated).
func (c *Client) GetSite(id string) (*Site, error) {
	var result Site
	if err := c.doJSON("GET", "/v1/pages/sites/"+id, nil, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// DeleteSite calls DELETE /v1/pages/sites/:id (authenticated). It returns the
// 202 body so callers can read sync_attempt_id: teardown is async, and the CLI
// polls that handle until status_observed reaches "deleted".
func (c *Client) DeleteSite(id string) (*Site, error) {
	var result Site
	if err := c.doJSON("DELETE", "/v1/pages/sites/"+id, nil, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// UpdateSubdomain calls PUT /v1/pages/sites/subdomain (authenticated).
func (c *Client) UpdateSubdomain(siteID, subdomain string) (*Site, error) {
	body := map[string]string{"site_id": siteID, "subdomain": subdomain}
	var result Site
	if err := c.doJSON("PUT", "/v1/pages/sites/subdomain", body, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// SetCanonical calls PUT /v1/pages/domains/canonical (authenticated).
// Under cdn_mode=webaccel the server auto-provisions the WebAccel resource
// for the domain (managed mode), so no per-domain CDN id is sent.
func (c *Client) SetCanonical(siteID, domain string) (*Domain, error) {
	body := map[string]any{"site_id": siteID, "domain": domain}
	var result Domain
	if err := c.doJSON("PUT", "/v1/pages/domains/canonical", body, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// UnsetCanonical calls DELETE /v1/pages/domains/canonical (authenticated). It
// returns the queued sync_attempt_id from the 202 response.
func (c *Client) UnsetCanonical(siteID string) (*UnsetCanonicalResult, error) {
	body := map[string]string{"site_id": siteID}
	var result UnsetCanonicalResult
	if err := c.doJSON("DELETE", "/v1/pages/domains/canonical", body, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// AddDomain calls POST /v1/pages/domains (authenticated).
// Under cdn_mode=webaccel the server auto-provisions the WebAccel resource
// for the domain (managed mode), so no per-domain CDN id is sent.
func (c *Client) AddDomain(siteID, domain, role string, redirectStatus int) (*Domain, error) {
	body := map[string]any{
		"site_id": siteID,
		"domain":  domain,
		"role":    role,
	}
	if redirectStatus > 0 {
		body["redirect_status"] = redirectStatus
	}
	var result Domain
	if err := c.doJSON("POST", "/v1/pages/domains", body, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// RemoveDomain calls DELETE /v1/pages/domains/:domain?site_id=:id
// (authenticated). It returns the queued sync_attempt_id and site_id to wait on.
//
// The server finds the domain by name across the account's sites; siteID scopes
// the removal to the linked site, so a host attached to another of the
// account's sites is refused with 409 domain_on_other_site, whose Subdomain
// names that site. An empty siteID reads as no scope.
func (c *Client) RemoveDomain(siteID, domain string) (*RemoveDomainResult, error) {
	params := url.Values{"site_id": {siteID}}.Encode()
	var result RemoveDomainResult
	if err := c.doJSON("DELETE", "/v1/pages/domains/"+url.PathEscape(domain)+"?"+params, nil, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// RecheckDomain calls POST /v1/pages/domains/:domain/recheck?site_id=:id
// (authenticated). It does not probe: it only opens or extends the domain's
// verify-priority (Burst) window server-side, so the next one-minute
// verification tick picks the domain up. The response has the same shape as a
// domain list entry, so the CLI can render fresh status straight after.
//
// A 404 domain_not_found covers both an unknown and a non-owned domain, so the
// :domain path param cannot leak another tenant's domain existence; 429
// rate_limited comes from the per-account recheck limiter.
//
// siteID scopes the recheck to the linked site: a host attached to another of
// the account's sites is refused with 409 domain_on_other_site, whose Subdomain
// names that site, and no check is requested. An empty siteID reads as no
// scope.
func (c *Client) RecheckDomain(siteID, domain string) (*Domain, error) {
	params := url.Values{"site_id": {siteID}}.Encode()
	var result Domain
	if err := c.doJSON("POST", "/v1/pages/domains/"+url.PathEscape(domain)+"/recheck?"+params, nil, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// ListDomains calls GET /v1/pages/domains?site_id=:id (authenticated).
func (c *Client) ListDomains(siteID string) (*DomainList, error) {
	params := url.Values{"site_id": {siteID}}.Encode()
	var result DomainList
	if err := c.doJSON("GET", "/v1/pages/domains?"+params, nil, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// RegisterDomain calls POST /v1/pages/registrations (authenticated,
// account-scoped, no site). Idempotent: it creates or finds the account's
// registration of name and returns it with the `_kamakiri-verify` TXT to
// publish. A name already covered by a verified ancestor comes back as that
// ancestor. Named so as not to collide with the auth-side Register.
func (c *Client) RegisterDomain(name string) (*Registration, error) {
	body := map[string]string{"name": name}
	var result Registration
	if err := c.doJSON("POST", "/v1/pages/registrations", body, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// UnregisterDomain calls DELETE /v1/pages/registrations/:name (authenticated,
// account-scoped). Synchronous and idempotent: an unknown name is a no-op
// success. Fails with `409 domain_in_use` while a host under it is attached.
func (c *Client) UnregisterDomain(name string) error {
	return c.doJSON("DELETE", "/v1/pages/registrations/"+url.PathEscape(name), nil, nil)
}

// ListRegistrations calls GET /v1/pages/registrations (authenticated,
// account-scoped, no project required). It returns every registration the
// account owns with its derived status and the account's attachments under it.
func (c *Client) ListRegistrations() (*RegistrationList, error) {
	var result RegistrationList
	if err := c.doJSON("GET", "/v1/pages/registrations", nil, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// DisableSubdomain calls POST /v1/pages/sites/subdomain/disable (authenticated).
func (c *Client) DisableSubdomain(siteID string) (*Site, error) {
	body := map[string]string{"site_id": siteID}
	var result Site
	if err := c.doJSON("POST", "/v1/pages/sites/subdomain/disable", body, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// EnableSubdomain calls POST /v1/pages/sites/subdomain/enable (authenticated).
func (c *Client) EnableSubdomain(siteID string) (*Site, error) {
	body := map[string]string{"site_id": siteID}
	var result Site
	if err := c.doJSON("POST", "/v1/pages/sites/subdomain/enable", body, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// Deploy calls POST /v1/pages/deploy with a multipart form (authenticated).
func (c *Client) Deploy(config []byte, tarball io.Reader) (*DeployResult, error) {
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)

	// The body is built in a goroutine so the tarball streams through the pipe
	// into the request instead of being buffered in memory first.
	go func() {
		defer pw.Close()

		configField, err := mw.CreateFormField("config")
		if err != nil {
			pw.CloseWithError(err)
			return
		}
		if _, err := configField.Write(config); err != nil {
			pw.CloseWithError(err)
			return
		}

		tarballField, err := mw.CreateFormFile("tarball", "deploy.tar.gz")
		if err != nil {
			pw.CloseWithError(err)
			return
		}
		if _, err := io.Copy(tarballField, tarball); err != nil {
			pw.CloseWithError(err)
			return
		}

		mw.Close()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "POST", c.BaseURL+"/v1/pages/deploy", pr)
	if err != nil {
		pr.Close()
		return nil, fmt.Errorf("%s: %w", i18n.T("api.err_create_request"), err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}

	var result DeployResult
	if err := c.doRaw(req, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// ListDeploys calls GET /v1/pages/deploys?site_id=:id (authenticated).
func (c *Client) ListDeploys(siteID string) ([]Deploy, error) {
	params := url.Values{"site_id": {siteID}}.Encode()
	var result DeployList
	if err := c.doJSON("GET", "/v1/pages/deploys?"+params, nil, &result); err != nil {
		return nil, err
	}
	return result.Deploys, nil
}

// Rollback calls POST /v1/pages/rollback (authenticated).
func (c *Client) Rollback(siteID, deployID string) (*DeployResult, error) {
	body := map[string]string{"site_id": siteID, "deploy_id": deployID}
	var result DeployResult
	if err := c.doJSON("POST", "/v1/pages/rollback", body, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// SetCDN calls POST /v1/pages/cdn/set for modes that need no extra params
// (cloudflare, none). For webaccel use SetCDNWebAccel.
//
// A mode flip only stops routing; it never deletes a WebAccel resource, so a
// `cdn none` from webaccel leaves the resource in the customer's Sakura account
// and surfaces it for the dedicated `cdn cleanup` command.
func (c *Client) SetCDN(siteID, mode string) (*CDNSetResponse, error) {
	body := map[string]any{"site_id": siteID, "mode": mode}
	var result CDNSetResponse
	if err := c.doJSON("POST", "/v1/pages/cdn/set", body, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// CleanupCDN calls POST /v1/pages/cdn/cleanup (authenticated), the dedicated
// command that deletes the site's orphaned WebAccel resources. The server arms
// the cleanup marker, enqueues a reconcile that deletes each orphan, and returns
// 202 with the orphan count and the blocked subset. The wait then polls
// CDNStatus until the orphan count reaches zero, or every remaining orphan is
// blocked.
func (c *Client) CleanupCDN(siteID string) (*CDNCleanupResponse, error) {
	body := map[string]string{"site_id": siteID}
	var result CDNCleanupResponse
	if err := c.doJSON("POST", "/v1/pages/cdn/cleanup", body, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// SetCDNWebAccel calls POST /v1/pages/cdn/set with mode=webaccel and the
// per-site WebAccel credentials. token and secret may be empty when the server
// already has credentials on file: it reuses the stored pair when both are
// omitted from the body.
func (c *Client) SetCDNWebAccel(siteID, token, secret string) (*CDNSetResponse, error) {
	body := map[string]any{
		"site_id": siteID,
		"mode":    "webaccel",
	}
	if token != "" {
		body["token"] = token
	}
	if secret != "" {
		body["secret"] = secret
	}
	var result CDNSetResponse
	if err := c.doJSON("POST", "/v1/pages/cdn/set", body, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// RotateCDNCredentials calls POST /v1/pages/cdn/credentials (authenticated),
// rotating the stored WebAccel token and secret while the server preserves the
// domain-to-resource-id mapping. Async write-and-enqueue: it returns 202 with
// the same body shape as `set`, and the new credentials are validated lazily on
// the enqueued reconcile. A rotate changes no per-domain cdn_state, so waiting
// on that one sync attempt is the whole wait.
//
// A 409 requires_webaccel_mode means the site is not in webaccel mode or has no
// stored mapping.
func (c *Client) RotateCDNCredentials(siteID, token, secret string) (*CDNSetResponse, error) {
	body := map[string]string{"site_id": siteID, "token": token, "secret": secret}
	var result CDNSetResponse
	if err := c.doJSON("POST", "/v1/pages/cdn/credentials", body, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// PurgeCDN calls POST /v1/pages/cdn/purge (authenticated), a manual cache purge.
// It returns 202 with site_id and sync_attempt_id, the accepted flush; what the
// CLI then waits on is described on CDNPurgeResponse.
func (c *Client) PurgeCDN(siteID string) (*CDNPurgeResponse, error) {
	body := map[string]string{"site_id": siteID}
	var result CDNPurgeResponse
	if err := c.doJSON("POST", "/v1/pages/cdn/purge", body, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// CDNStatus calls GET /v1/pages/cdn/status (authenticated).
func (c *Client) CDNStatus(siteID string) (*CDNStatusResponse, error) {
	params := url.Values{"site_id": {siteID}}.Encode()
	var result CDNStatusResponse
	if err := c.doJSON("GET", "/v1/pages/cdn/status?"+params, nil, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

func (c *Client) doJSON(method, path string, body any, result any) error {
	return c.doJSONHeader(method, path, body, result, nil)
}

// doJSONHeader is doJSON that also hands back the answer's header through
// header when it is not nil, for the one route whose refusal carries what the
// caller needs in a header.
func (c *Client) doJSONHeader(method, path string, body any, result any, header *http.Header) error {
	var reqBody io.Reader
	if body != nil {
		jsonBody, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("%s: %w", i18n.T("api.err_marshal_request"), err)
		}
		reqBody = bytes.NewReader(jsonBody)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, reqBody)
	if err != nil {
		return fmt.Errorf("%s: %w", i18n.T("api.err_create_request"), err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}

	return c.doRawHeader(req, result, header)
}

// userAgent is what a request states about this client: its version and the
// platform the binary was built for. A Client built as a bare struct literal
// carries no version and falls back to the dev token rather than stating none,
// which a server enforcing a minimum version refuses.
func (c *Client) userAgent() string {
	token := c.Version
	if token == "" {
		token = devVersion
	}
	return fmt.Sprintf("kamakiri/%s (%s/%s)", token, runtime.GOOS, runtime.GOARCH)
}

// doRaw executes req and unmarshals a success body into result. It is the one
// place every request passes through, JSON calls and the deploy multipart
// alike, so the User-Agent is stamped, redirects are guarded, a version refusal
// is recognized, and the release the server advertises is picked up here rather
// than per endpoint.
//
// The request goes out through a copy of HTTPClient made for this call, whose
// CheckRedirect compares each redirect Go is about to follow with the original
// request and refuses three kinds. A redirect that changes the method: Go
// re-sends a DELETE or POST redirected by a 301, 302 or 303 as a GET, and a 200
// to that GET would read as the change having been made, so teardown's DELETE
// would report a site deleted that never was. A redirect that drops the
// Authorization header, which Go does when it leaves the original host name and
// its subdomains: the API's answer to a keyless request would read as the key
// being invalid. A redirect from https to http: Go keeps the header when the
// host name stays the same, so the key would cross the network in cleartext.
// Everything else is followed, http to https and http to http alike (local
// development runs the API over plain http), and so is a 307 or 308 to another
// port of the same host, which keeps both the method and the key. A
// CheckRedirect the caller set runs after the guard; without one, the chain
// stops after 10 redirects as Go's default does. The caller's HTTPClient is
// never changed, and a nil one stands for Go's defaults.
//
// Only a 2xx is decoded as a success. A 3xx reaching the status check is one Go
// did not follow (a 301 with no Location, a 304, or a 307 or 308 on a deploy,
// whose streamed body cannot be sent twice), and a 1xx there is a final answer
// such as a 101, which Go's HTTP/1 transport hands back as it is; neither is
// the API's answer, so each fails with a line naming the status code and
// nothing else, as does a 4xx or 5xx whose body does not parse as JSON. A JSON
// error with no message takes that line as its message and keeps its code. Not
// every failure from here carries a server message.
func (c *Client) doRaw(req *http.Request, result any) error {
	return c.doRawHeader(req, result, nil)
}

// doRawHeader is doRaw that also stores the answer's header in header when it
// is not nil, on every answer, refusals included.
func (c *Client) doRawHeader(req *http.Request, result any, header *http.Header) error {
	req.Header.Set("User-Agent", c.userAgent())

	resp, err := guardRedirects(c.HTTPClient).Do(req)
	if err != nil {
		return fmt.Errorf("%s: %w", i18n.T("api.err_request_failed"), err)
	}
	defer resp.Body.Close()
	if header != nil {
		*header = resp.Header
	}

	// Before the status is looked at, since a command can exit 0 having seen a
	// response that was not a success: a best-effort read whose failure changes
	// nothing (the prior-mode read before a CDN flip, the nudge inside a watch),
	// a watch poll that is retried, and a `kamakiri status --recheck` whose nudge
	// the server did not perform all do, so recording only on success would drop
	// the release such a run was told about.
	recordLatestAdvertised(resp.Header.Get(latestVersionHeader))

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("%s: %w", i18n.T("api.err_read_response"), err)
	}

	if resp.StatusCode >= 400 {
		// The refusal is recognized by status before the body is looked at, so a
		// 426 that carries no JSON still renders the upgrade copy instead of the
		// bare status-code line; the code check below catches the same refusal
		// arriving under any other error status.
		if resp.StatusCode == http.StatusUpgradeRequired {
			return ErrUpgradeRequired
		}

		var apiErr ErrorResponse
		if err := json.Unmarshal(respBody, &apiErr); err != nil {
			return errors.New(i18n.Tf("api.err_server_returned", resp.StatusCode))
		}
		if apiErr.Code == "upgrade_required" {
			return ErrUpgradeRequired
		}
		// An empty message would print as a blank line. Only the text is filled
		// in, so every switch on the code still matches.
		if apiErr.Message == "" {
			apiErr.Message = i18n.Tf("api.err_server_returned", resp.StatusCode)
		}
		return &apiErr
	}

	// Ahead of the decode rather than inside it, since a call that decodes no
	// result would otherwise take an unfollowed redirect as its success.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return errors.New(i18n.Tf("api.err_server_returned", resp.StatusCode))
	}

	if result != nil {
		if err := json.Unmarshal(respBody, result); err != nil {
			return fmt.Errorf("%s: %w", i18n.T("api.err_parse_response"), err)
		}
	}
	return nil
}

// guardRedirects returns a copy of hc whose CheckRedirect is the guard doRaw
// describes, wrapping any CheckRedirect hc already had.
func guardRedirects(hc *http.Client) *http.Client {
	var guarded http.Client
	if hc != nil {
		guarded = *hc
	}
	inner := guarded.CheckRedirect
	guarded.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		// Go has already applied its header policy to req by the time this
		// runs, so a key it stripped shows here as a header that differs.
		original := via[0]
		if req.Method != original.Method ||
			req.Header.Get("Authorization") != original.Header.Get("Authorization") ||
			(original.URL.Scheme == "https" && req.URL.Scheme == "http") {
			return errUnsafeRedirect
		}
		if inner != nil {
			return inner(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &guarded
}

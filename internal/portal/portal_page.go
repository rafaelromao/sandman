package portal

import (
	"fmt"
	"html/template"
	"strconv"
	"time"
)

// portalStateStorageKeyPrefix is the sessionStorage key prefix used by
// the portal's persistPortalViewState / normalizePortalViewState pair.
// The :%s suffix scopes the key by repoRoot so different repos get
// independent storage. When the schema next needs a breaking change,
// bump the suffix (v1 → v2) and re-test sessionStorage migration.
const portalStateStorageKeyPrefix = "sandman.portal.view-state.v1"

// portalQueuedMarker is the server-side fallback string stamped into run.Log
// when a state-less active batch issue has not yet received any real
// output. The portal strips it on stream open; keep the writer
// (portal_runs_view.go) and the reader (portal.html) in sync via this
// single constant.
const portalQueuedMarker = "Queued. Waiting to start."

type portalPageData struct {
	RepoRoot              string
	PollInterval          int
	RunsPath              string
	InstancesPath         string
	RefreshPath           string
	PortalTitle           string
	PortalSubtitle        string
	PortalStateStorageKey string
	ThemeOptionsHTML      template.HTML
	SupportedThemesJSON   template.JS
	PortalStateJS         template.JS
	PortalScrollJS        template.JS
	PortalDiffJS          template.JS
	PortalLogJS           template.JS
	PortalAbortSupported  bool
	QueuedMarker          template.JS
	// CSPNonce is the per-response nonce the page's Content-Security-Policy
	// allows; every inline <script> and <style> carries it.
	CSPNonce string
}

func buildPortalPageData(repoRoot string) (*portalPageData, error) {
	return &portalPageData{
		RepoRoot:              repoRoot,
		PollInterval:          int(portalPollInterval / time.Millisecond),
		RunsPath:              "/api/runs",
		InstancesPath:         "/api/instances",
		RefreshPath:           "/api/runs",
		PortalTitle:           "Sleep while your agents code",
		PortalSubtitle:        "AFK coding agents orchestration in isolated sandboxes.",
		PortalStateStorageKey: fmt.Sprintf("%s:%s", portalStateStorageKeyPrefix, repoRoot),
		ThemeOptionsHTML:      portalThemeOptionsHTML,
		SupportedThemesJSON:   portalSupportedThemesJSON,
		PortalStateJS:         portalStateJS,
		PortalScrollJS:        portalScrollJS,
		PortalDiffJS:          portalDiffJS,
		PortalLogJS:           portalLogJS,
		PortalAbortSupported:  portalAbortSupported(),
		QueuedMarker:          template.JS(strconv.Quote(portalQueuedMarker)),
	}, nil
}

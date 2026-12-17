package nas

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"godsend/services/library"
	"godsend/services/metadata"
)

// Phase 5B Title Update Manager HTTP surface. All routes sit behind the
// authenticated mux (session + CSRF on POST). Providers are opt-in and
// off by default; downloads stage under /downloads only and nothing
// here installs or activates an update on a console.

type tuSummaryDTO struct {
	DownloadsAvailable            bool  `json:"downloadsAvailable"`
	DownloadsFreeBytes            int64 `json:"downloadsFreeBytes"`
	GamesChecked                  int   `json:"gamesChecked"`
	GamesWithLocalUpdates         int   `json:"gamesWithLocalUpdates"`
	GamesWithCompatibleUpdates    int   `json:"gamesWithCompatibleUpdates"`
	GamesWithUnknownCompatibility int   `json:"gamesWithUnknownCompatibility"`
	PendingDownloads              int   `json:"pendingDownloads"`
	FailedDownloads               int   `json:"failedDownloads"`
	ActiveJobID                   int64 `json:"activeJobId"`
}

type tuEditionDTO struct {
	Name    string `json:"name"`
	MediaID string `json:"mediaId"`
	Disc    int    `json:"disc"`
	Discs   int    `json:"discs"`
	Version uint32 `json:"version"`
}

type tuGameDTO struct {
	TitleID           string         `json:"titleId"`
	Name              string         `json:"name"`
	MediaIDs          []string       `json:"mediaIds"`
	Editions          []tuEditionDTO `json:"editions"`
	LocalUpdateCount  int            `json:"localUpdateCount"`
	RemoteUpdateCount int            `json:"remoteUpdateCount"`
	CompatibleCount   int            `json:"compatibleCount"`
	UnknownCount      int            `json:"unknownCount"`
	IncompatibleCount int            `json:"incompatibleCount"`
	DownloadedCount   int            `json:"downloadedCount"`
	CheckedMS         int64          `json:"checkedMs"`
	CheckStatus       string         `json:"checkStatus"`
}

type tuBaseDTO struct {
	MediaID     string `json:"mediaId"`
	Edition     string `json:"edition"`
	Disc        int    `json:"disc"`
	Discs       int    `json:"discs"`
	Version     uint32 `json:"version"`
	BaseVersion uint32 `json:"baseVersion"`
}

type tuLocalDTO struct {
	PackageID     int64  `json:"packageId"`
	Name          string `json:"name"`
	MediaID       string `json:"mediaId"`
	TUNumber      uint32 `json:"tuNumber"`
	RawVersion    uint32 `json:"rawVersion"`
	BaseVersion   uint32 `json:"baseVersion"`
	Compatibility string `json:"compatibility"`
	Confirmed     bool   `json:"confirmed"`
	LegacyCache   bool   `json:"legacyCache"`
}

type tuUpdateDTO struct {
	ID                  int64  `json:"id"`
	Provider            string `json:"provider"`
	MediaID             string `json:"mediaId"`
	BaseVersion         uint32 `json:"baseVersion"`
	TUNumber            uint32 `json:"tuNumber"`
	RawVersion          uint32 `json:"rawVersion"`
	Name                string `json:"name"`
	Size                int64  `json:"size"`
	ContentID           string `json:"contentId"`
	Filename            string `json:"filename"`
	Status              string `json:"status"`
	Verification        string `json:"verification"`
	Compatibility       string `json:"compatibility"`
	CompatibilityReason string `json:"compatibilityReason"`
	ErrorKind           string `json:"errorKind"`
	SourceHost          string `json:"sourceHost"`
	DiscoveredMS        int64  `json:"discoveredMs"`
	DownloadedMS        int64  `json:"downloadedMs"`
	VerifiedMS          int64  `json:"verifiedMs"`
	SHA256              string `json:"sha256"`
}

func projectTUUpdate(u library.TitleUpdate) tuUpdateDTO {
	return tuUpdateDTO{
		ID: u.ID, Provider: u.Provider, MediaID: u.MediaID,
		BaseVersion: u.BaseVersion, TUNumber: u.TUNumber, RawVersion: u.RawVersion,
		Name: displayText(u.Name), Size: u.Size, ContentID: u.ContentID,
		Filename: u.Filename, Status: u.Status, Verification: u.Verification,
		Compatibility: u.Compatibility, CompatibilityReason: u.CompatibilityReason,
		ErrorKind: u.ErrorKind, SourceHost: u.SourceHost,
		DiscoveredMS: u.DiscoveredMS, DownloadedMS: u.DownloadedMS,
		VerifiedMS: u.VerifiedMS, SHA256: u.SHA256,
	}
}

type tuTitleDTO struct {
	TitleID      string        `json:"titleId"`
	Name         string        `json:"name"`
	Bases        []tuBaseDTO   `json:"bases"`
	LocalUpdates []tuLocalDTO  `json:"localUpdates"`
	Updates      []tuUpdateDTO `json:"updates"`
	CheckedMS    int64         `json:"checkedMs"`
	CheckStatus  string        `json:"checkStatus"`
	CheckError   string        `json:"checkError"`
}

type tuJobDTO struct {
	ID               int64  `json:"id"`
	Kind             string `json:"kind"`
	Status           string `json:"status"`
	Total            int    `json:"total"`
	Pending          int    `json:"pending"`
	Running          int    `json:"running"`
	Success          int    `json:"success"`
	Failed           int    `json:"failed"`
	Skipped          int    `json:"skipped"`
	BytesDone        int64  `json:"bytesDone"`
	BytesTotal       int64  `json:"bytesTotal"`
	SpeedBPS         int64  `json:"speedBps"`
	Percent          int    `json:"percent"`
	EtaSeconds       int64  `json:"etaSeconds"`
	UnknownSizeItems int    `json:"unknownSizeItems"`
	CreatedMS        int64  `json:"createdMs"`
	StartedMS        int64  `json:"startedMs"`
	FinishedMS       int64  `json:"finishedMs"`
	Error            string `json:"error"`
}

func projectTUJob(j library.TitleUpdateJob) tuJobDTO {
	return tuJobDTO{
		ID: j.ID, Kind: j.Kind, Status: j.Status, Total: j.Total,
		Pending: j.Pending, Running: j.Running, Success: j.Success,
		Failed: j.Failed, Skipped: j.Skipped, BytesDone: j.BytesDone,
		BytesTotal: j.BytesTotal, SpeedBPS: j.SpeedBPS, Percent: j.Percent,
		EtaSeconds: j.EtaSeconds, UnknownSizeItems: j.UnknownSizeItems,
		CreatedMS: j.CreatedMS,
		StartedMS: j.StartedMS, FinishedMS: j.FinishedMS, Error: j.Error,
	}
}

type tuJobItemDTO struct {
	ItemKey      string `json:"itemKey"`
	TitleID      string `json:"titleId"`
	UpdateID     int64  `json:"updateId"`
	Status       string `json:"status"`
	BytesDone    int64  `json:"bytesDone"`
	BytesTotal   int64  `json:"bytesTotal"`
	SpeedBPS     int64  `json:"speedBps"`
	Attempts     int    `json:"attempts"`
	ErrorKind    string `json:"errorKind"`
	Name         string `json:"name"`
	TUNumber     uint32 `json:"tuNumber"`
	Provider     string `json:"provider"`
	Filename     string `json:"filename"`
	ErrorMessage string `json:"errorMessage"`
}

type tuPlanUpdateDTO struct {
	ID       int64  `json:"id"`
	TUNumber uint32 `json:"tuNumber"`
	MediaID  string `json:"mediaId"`
	Provider string `json:"provider"`
	Size     int64  `json:"size"`
	Filename string `json:"filename"`
}

type tuPlanGameDTO struct {
	TitleID string            `json:"titleId"`
	Name    string            `json:"name"`
	Updates []tuPlanUpdateDTO `json:"updates"`
}

type tuPlanSkippedDTO struct {
	AlreadyDownloaded int `json:"alreadyDownloaded"`
	AlreadyLocal      int `json:"alreadyLocal"`
	Unknown           int `json:"unknown"`
	Incompatible      int `json:"incompatible"`
	Duplicate         int `json:"duplicate"`
	NoCompatible      int `json:"noCompatible"`
}

type tuPlanDTO struct {
	PlanHash         string           `json:"planHash"`
	Mode             string           `json:"mode"`
	Scope            string           `json:"scope"`
	GameCount        int              `json:"gameCount"`
	UpdateCount      int              `json:"updateCount"`
	TotalBytes       int64            `json:"totalBytes"`
	UnknownSizeCount int              `json:"unknownSizeCount"`
	Destination      string           `json:"destination"`
	Skipped          tuPlanSkippedDTO `json:"skipped"`
	Games            []tuPlanGameDTO  `json:"games"`
}

func projectTUPlan(plan library.TitleUpdatePlan) tuPlanDTO {
	out := tuPlanDTO{
		PlanHash: plan.Hash, Mode: plan.Mode, Scope: plan.Scope,
		GameCount: plan.GameCount, UpdateCount: plan.UpdateCount,
		TotalBytes: plan.TotalBytes, UnknownSizeCount: plan.UnknownSizeCount,
		Destination: plan.Destination, Games: []tuPlanGameDTO{},
		Skipped: tuPlanSkippedDTO{
			AlreadyDownloaded: plan.Skipped.AlreadyDownloaded,
			AlreadyLocal:      plan.Skipped.AlreadyLocal,
			Unknown:           plan.Skipped.Unknown,
			Incompatible:      plan.Skipped.Incompatible,
			Duplicate:         plan.Skipped.Duplicate,
			NoCompatible:      plan.Skipped.NoCompatible,
		},
	}
	for _, game := range plan.Games {
		projected := tuPlanGameDTO{
			TitleID: game.TitleID, Name: displayText(game.Name),
			Updates: []tuPlanUpdateDTO{},
		}
		for _, u := range game.Updates {
			projected.Updates = append(projected.Updates, tuPlanUpdateDTO{
				ID: u.ID, TUNumber: u.TUNumber, MediaID: u.MediaID,
				Provider: u.Provider, Size: u.Size, Filename: u.Filename,
			})
		}
		out.Games = append(out.Games, projected)
	}
	return out
}

type tuSettingsDTO struct {
	XboxUnityTitleUpdatesEnabled bool     `json:"xboxUnityTitleUpdatesEnabled"`
	InternetArchiveEnabled       bool     `json:"internetArchiveEnabled"`
	ArchiveItems                 []string `json:"archiveItems"`
	AutoDownloadCompatible       bool     `json:"autoDownloadCompatible"`
	DownloadsAvailable           bool     `json:"downloadsAvailable"`
	DownloadsFreeBytes           int64    `json:"downloadsFreeBytes"`
	XboxUnityProviderEnabled     bool     `json:"xboxUnityProviderEnabled"`
}

// tuProviderAdapter adapts a metadata title-update provider to the
// library engine, classifying errors into sanitized kinds. Candidate
// refs pass through opaquely; URLs never reach the library or clients.
type tuProviderAdapter struct{ provider metadata.TitleUpdateProvider }

func (a tuProviderAdapter) Name() string { return a.provider.Name() }

func tuAdapterError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &library.BatchError{Kind: "timeout"}
	}
	if errors.Is(err, context.Canceled) {
		return err
	}
	return &library.BatchError{Kind: providerErrorCode(err)}
}

func (a tuProviderAdapter) ListTitleUpdates(ctx context.Context, titleID string) ([]library.TitleUpdateCandidate, error) {
	found, err := a.provider.ListTitleUpdates(ctx, titleID)
	if err != nil {
		return nil, tuAdapterError(err)
	}
	out := make([]library.TitleUpdateCandidate, len(found))
	for i, cand := range found {
		out[i] = library.TitleUpdateCandidate{
			Provider: a.provider.Name(), Ref: cand.Ref, TitleID: cand.TitleID,
			MediaID: cand.MediaID, BaseVersion: cand.BaseVersion,
			TUNumber: cand.TUNumber, RawVersion: cand.RawVersion, Name: cand.Name,
			Size: cand.Size, ContentID: cand.ContentID, Filename: cand.Filename,
			SourceHost: cand.SourceHost,
		}
	}
	return out, nil
}

func (a tuProviderAdapter) FetchTitleUpdate(ctx context.Context, cand library.TitleUpdateCandidate, maxBytes int64, w io.Writer, progress func(done, total int64)) (library.TitleUpdateFetchResult, error) {
	result, err := a.provider.FetchTitleUpdate(ctx, metadata.TUCandidate{
		Ref: cand.Ref, TitleID: cand.TitleID, MediaID: cand.MediaID,
		BaseVersion: cand.BaseVersion, TUNumber: cand.TUNumber,
		RawVersion: cand.RawVersion, Name: cand.Name, Size: cand.Size,
		ContentID: cand.ContentID, Filename: cand.Filename, SourceHost: cand.SourceHost,
	}, maxBytes, w, progress)
	if err != nil {
		return library.TitleUpdateFetchResult{}, tuAdapterError(err)
	}
	return library.TitleUpdateFetchResult{
		Filename: result.Filename, ContentType: result.ContentType,
		SourceHost: result.SourceHost, Bytes: result.Bytes, SHA256: result.SHA256,
	}, nil
}

// Shared Internet Archive instances keyed by allowlist so metadata
// caching and health/backoff survive across jobs.
var archiveProviderCache = struct {
	sync.Mutex
	byKey map[string]*metadata.InternetArchive
}{byKey: map[string]*metadata.InternetArchive{}}

func archiveProvider(items []string) *metadata.InternetArchive {
	key := strings.Join(items, "\x00")
	archiveProviderCache.Lock()
	defer archiveProviderCache.Unlock()
	if existing, ok := archiveProviderCache.byKey[key]; ok {
		return existing
	}
	provider := &metadata.InternetArchive{Items: append([]string{}, items...)}
	archiveProviderCache.byKey[key] = provider
	return provider
}

// resolveTUProviders builds the enabled title-update providers from
// persisted settings. XboxUnity requires both the metadata provider
// and the separate title-update opt-in; Internet Archive requires its
// opt-in and a non-empty allowlist. No provider is added to the
// metadata provider UI (knownProviders) for title updates.
func resolveTUProviders(idx *library.Index) func(ctx context.Context) ([]library.TitleUpdateProvider, error) {
	return func(ctx context.Context) ([]library.TitleUpdateProvider, error) {
		settings, err := idx.TitleUpdateSettings(ctx)
		if err != nil {
			return nil, err
		}
		out := []library.TitleUpdateProvider{}
		if settings.XboxUnityEnabled {
			cfg, _, err := idx.ProviderConfig(ctx, "xboxunity")
			if err != nil {
				return nil, err
			}
			if cfg.Enabled {
				provider, err := buildProvider(cfg)
				if err == nil {
					if tu, ok := provider.(metadata.TitleUpdateProvider); ok {
						out = append(out, tuProviderAdapter{tu})
					}
				}
			}
		}
		if settings.InternetArchiveEnabled && len(settings.ArchiveItems) > 0 {
			out = append(out, tuProviderAdapter{archiveProvider(settings.ArchiveItems)})
		}
		return out, nil
	}
}

func tuError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, sql.ErrNoRows):
		fail(w, 404, "not_found")
	case errors.Is(err, library.ErrTUBusy):
		fail(w, 409, "busy")
	case errors.Is(err, library.ErrTUProviderDisabled):
		fail(w, 409, "provider_disabled")
	case errors.Is(err, library.ErrTUTransition):
		fail(w, 409, "invalid_transition")
	case errors.Is(err, library.ErrTUTitle):
		fail(w, 404, "title_not_found")
	case errors.Is(err, library.ErrTUDownloadsUnavailable):
		fail(w, 409, "downloads_unavailable")
	case errors.Is(err, library.ErrTUInsufficientSpace):
		fail(w, 409, "insufficient_space")
	case errors.Is(err, library.ErrTUIncompatible):
		fail(w, 409, "incompatible_update")
	case errors.Is(err, library.ErrTUConfirmation):
		fail(w, 409, "confirmation_required")
	case errors.Is(err, library.ErrTUPlanChanged):
		fail(w, 409, "plan_changed")
	case errors.Is(err, library.ErrTUNothingToDownload):
		fail(w, 409, "nothing_to_download")
	case errors.Is(err, library.ErrTUInvalid):
		fail(w, 400, "invalid_request")
	default:
		fail(w, 500, "catalog_unavailable")
	}
}

func tuIDParam(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("id")), 10, 64)
	if err != nil || id < 1 {
		fail(w, 400, "invalid_request")
		return 0, false
	}
	return id, true
}

func tuTitleParam(w http.ResponseWriter, r *http.Request) (string, bool) {
	raw := r.PathValue("titleId")
	if !hexTitle.MatchString(raw) || strings.EqualFold(raw, "00000000") || strings.EqualFold(raw, "FFFFFFFF") {
		fail(w, 400, "invalid_request")
		return "", false
	}
	return strings.ToUpper(raw), true
}

func registerTitleUpdates(mux *http.ServeMux, idx *library.Index, engine *library.TitleUpdateEngine) {
	const base = "/api/v1/title-updates"

	mux.HandleFunc("GET "+base+"/summary", func(w http.ResponseWriter, r *http.Request) {
		summary, err := engine.Summary(r.Context())
		if err != nil {
			tuError(w, err)
			return
		}
		respond(w, 200, tuSummaryDTO{
			DownloadsAvailable: summary.DownloadsAvailable, DownloadsFreeBytes: summary.DownloadsFreeBytes,
			GamesChecked: summary.GamesChecked, GamesWithLocalUpdates: summary.GamesWithLocalUpdates,
			GamesWithCompatibleUpdates:    summary.GamesWithCompatibleUpdates,
			GamesWithUnknownCompatibility: summary.GamesWithUnknownCompatibility,
			PendingDownloads:              summary.PendingDownloads, FailedDownloads: summary.FailedDownloads,
			ActiveJobID: summary.ActiveJobID,
		})
	})

	mux.HandleFunc("GET "+base+"/games", func(w http.ResponseWriter, r *http.Request) {
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			fail(w, 400, "invalid_request")
			return
		}
		search, filter := "", "all"
		for key, values := range q {
			if len(values) != 1 || len(values[0]) > 512 {
				fail(w, 400, "invalid_request")
				return
			}
			switch key {
			case "search":
				search = strings.TrimSpace(values[0])
			case "filter":
				filter = values[0]
			default:
				fail(w, 400, "invalid_request")
				return
			}
		}
		games, err := engine.Games(r.Context(), search, filter)
		if err != nil {
			tuError(w, err)
			return
		}
		out := make([]tuGameDTO, len(games))
		for i, game := range games {
			editions := make([]tuEditionDTO, len(game.Editions))
			for j, edition := range game.Editions {
				editions[j] = tuEditionDTO{
					Name: displayText(edition.Name), MediaID: edition.MediaID,
					Disc: edition.Disc, Discs: edition.Discs, Version: edition.Version,
				}
			}
			out[i] = tuGameDTO{
				TitleID: game.TitleID, Name: displayText(game.Name), MediaIDs: game.MediaIDs,
				Editions: editions, LocalUpdateCount: game.LocalUpdateCount,
				RemoteUpdateCount: game.RemoteUpdateCount, CompatibleCount: game.CompatibleCount,
				UnknownCount: game.UnknownCount, IncompatibleCount: game.IncompatibleCount,
				DownloadedCount: game.DownloadedCount, CheckedMS: game.CheckedMS,
				CheckStatus: game.CheckStatus,
			}
			if out[i].MediaIDs == nil {
				out[i].MediaIDs = []string{}
			}
		}
		respond(w, 200, map[string]any{"games": out})
	})

	mux.HandleFunc("GET "+base+"/titles/{titleId}", func(w http.ResponseWriter, r *http.Request) {
		titleID, ok := tuTitleParam(w, r)
		if !ok {
			return
		}
		title, err := engine.Title(r.Context(), titleID)
		if err != nil {
			tuError(w, err)
			return
		}
		out := tuTitleDTO{
			TitleID: title.TitleID, Name: displayText(title.Name),
			Bases: []tuBaseDTO{}, LocalUpdates: []tuLocalDTO{}, Updates: []tuUpdateDTO{},
			CheckedMS: title.CheckedMS, CheckStatus: title.CheckStatus, CheckError: title.CheckError,
		}
		for _, b := range title.Bases {
			out.Bases = append(out.Bases, tuBaseDTO{
				MediaID: b.MediaID, Edition: b.Edition, Disc: b.Disc, Discs: b.Discs,
				Version: b.Version, BaseVersion: b.BaseVersion,
			})
		}
		for _, local := range title.LocalUpdates {
			out.LocalUpdates = append(out.LocalUpdates, tuLocalDTO{
				PackageID: local.PackageID, Name: displayText(local.Name), MediaID: local.MediaID,
				TUNumber: local.TUNumber, RawVersion: local.RawVersion, BaseVersion: local.BaseVersion,
				Compatibility: local.Compatibility, Confirmed: local.Confirmed, LegacyCache: local.LegacyCache,
			})
		}
		for _, u := range title.Updates {
			out.Updates = append(out.Updates, projectTUUpdate(u))
		}
		respond(w, 200, out)
	})

	mux.HandleFunc("POST "+base+"/titles/{titleId}/check", func(w http.ResponseWriter, r *http.Request) {
		titleID, ok := tuTitleParam(w, r)
		if !ok {
			return
		}
		var body struct{}
		if !decode(w, r, &body) {
			return
		}
		job, err := engine.StartCheck(r.Context(), []string{titleID}, false)
		if err != nil {
			tuError(w, err)
			return
		}
		respond(w, 202, projectTUJob(job))
	})

	mux.HandleFunc("POST "+base+"/check", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			TitleIDs []string `json:"titleIds"`
			All      bool     `json:"all"`
		}
		if !decodeLarge(w, r, &body, 1<<20) {
			return
		}
		job, err := engine.StartCheck(r.Context(), body.TitleIDs, body.All)
		if err != nil {
			tuError(w, err)
			return
		}
		respond(w, 202, projectTUJob(job))
	})

	mux.HandleFunc("POST "+base+"/download", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			UpdateIDs    []int64 `json:"updateIds"`
			Confirm      bool    `json:"confirm"`
			AllowUnknown bool    `json:"allowUnknown"`
		}
		if !decode(w, r, &body) {
			return
		}
		job, err := engine.StartDownload(r.Context(), body.UpdateIDs, body.Confirm, body.AllowUnknown)
		if err != nil {
			tuError(w, err)
			return
		}
		respond(w, 202, projectTUJob(job))
	})

	// Bulk download plan: dry-run preview, then confirm by hash.
	// Unknown/incompatible updates are never selected; confirming
	// only stages downloads under /downloads.
	mux.HandleFunc("POST "+base+"/download-plan", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Mode     string   `json:"mode"`
			Scope    string   `json:"scope"`
			TitleIDs []string `json:"titleIds"`
		}
		if !decodeLarge(w, r, &body, 1<<20) {
			return
		}
		plan, err := engine.PlanDownload(r.Context(), body.Mode, body.Scope, body.TitleIDs)
		if err != nil {
			tuError(w, err)
			return
		}
		respond(w, 200, projectTUPlan(plan))
	})

	mux.HandleFunc("POST "+base+"/download-plan/confirm", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Mode     string   `json:"mode"`
			Scope    string   `json:"scope"`
			TitleIDs []string `json:"titleIds"`
			PlanHash string   `json:"planHash"`
		}
		if !decodeLarge(w, r, &body, 1<<20) {
			return
		}
		job, err := engine.ConfirmPlan(r.Context(), body.Mode, body.Scope, body.TitleIDs, body.PlanHash)
		if err != nil {
			tuError(w, err)
			return
		}
		respond(w, 202, projectTUJob(job))
	})

	mux.HandleFunc("POST "+base+"/retry-failed-downloads", func(w http.ResponseWriter, r *http.Request) {
		var body struct{}
		if !decode(w, r, &body) {
			return
		}
		job, err := engine.RetryFailedDownloads(r.Context())
		if err != nil {
			tuError(w, err)
			return
		}
		respond(w, 202, projectTUJob(job))
	})

	mux.HandleFunc("GET "+base+"/jobs", func(w http.ResponseWriter, r *http.Request) {
		jobs, err := engine.Jobs(r.Context(), 50)
		if err != nil {
			tuError(w, err)
			return
		}
		out := make([]tuJobDTO, len(jobs))
		for i, job := range jobs {
			out[i] = projectTUJob(job)
		}
		respond(w, 200, map[string]any{"jobs": out})
	})

	mux.HandleFunc("GET "+base+"/jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := tuIDParam(w, r)
		if !ok {
			return
		}
		job, err := engine.Job(r.Context(), id)
		if err != nil {
			tuError(w, err)
			return
		}
		respond(w, 200, projectTUJob(job))
	})

	mux.HandleFunc("GET "+base+"/jobs/{id}/items", func(w http.ResponseWriter, r *http.Request) {
		id, ok := tuIDParam(w, r)
		if !ok {
			return
		}
		items, err := engine.JobItems(r.Context(), id)
		if err != nil {
			tuError(w, err)
			return
		}
		out := make([]tuJobItemDTO, len(items))
		for i, item := range items {
			out[i] = tuJobItemDTO{
				ItemKey: item.ItemKey, TitleID: item.TitleID, UpdateID: item.UpdateID,
				Status: item.Status, BytesDone: item.BytesDone, BytesTotal: item.BytesTotal,
				SpeedBPS: item.SpeedBPS, Attempts: item.Attempts, ErrorKind: item.ErrorKind,
				Name: displayText(item.Name), TUNumber: item.TUNumber,
				Provider: item.Provider, Filename: item.Filename,
				ErrorMessage: item.ErrorMessage,
			}
		}
		respond(w, 200, map[string]any{"items": out})
	})

	for action, fn := range map[string]func(context.Context, int64) (library.TitleUpdateJob, error){
		"pause": engine.Pause, "resume": engine.Resume,
		"cancel": engine.Cancel, "retry-failed": engine.RetryFailed,
	} {
		mux.HandleFunc("POST "+base+"/jobs/{id}/"+action, func(w http.ResponseWriter, r *http.Request) {
			id, ok := tuIDParam(w, r)
			if !ok {
				return
			}
			var body struct{}
			if !decode(w, r, &body) {
				return
			}
			job, err := fn(r.Context(), id)
			if err != nil {
				tuError(w, err)
				return
			}
			respond(w, 202, projectTUJob(job))
		})
	}

	mux.HandleFunc("POST "+base+"/updates/{id}/verify", func(w http.ResponseWriter, r *http.Request) {
		id, ok := tuIDParam(w, r)
		if !ok {
			return
		}
		var body struct{}
		if !decode(w, r, &body) {
			return
		}
		result, err := engine.Verify(r.Context(), id)
		if err != nil {
			tuError(w, err)
			return
		}
		respond(w, 200, map[string]any{
			"id": result.ID, "verification": result.Verification,
			"sha256": result.SHA256, "errorKind": result.ErrorKind,
		})
	})

	mux.HandleFunc("GET "+base+"/imports", func(w http.ResponseWriter, r *http.Request) {
		imports, available, err := engine.Imports(r.Context())
		if err != nil {
			tuError(w, err)
			return
		}
		out := make([]map[string]any, len(imports))
		for i, file := range imports {
			out[i] = map[string]any{"filename": file.Filename, "size": file.Size}
		}
		respond(w, 200, map[string]any{"imports": out, "available": available})
	})

	mux.HandleFunc("POST "+base+"/import", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Filename string `json:"filename"`
		}
		if !decode(w, r, &body) {
			return
		}
		update, err := engine.Import(r.Context(), body.Filename)
		if err != nil {
			tuError(w, err)
			return
		}
		respond(w, 201, projectTUUpdate(update))
	})

	settingsDTO := func(ctx context.Context) (tuSettingsDTO, error) {
		settings, err := idx.TitleUpdateSettings(ctx)
		if err != nil {
			return tuSettingsDTO{}, err
		}
		cfg, _, err := idx.ProviderConfig(ctx, "xboxunity")
		if err != nil {
			return tuSettingsDTO{}, err
		}
		available, free := engine.DownloadsStatus()
		items := settings.ArchiveItems
		if items == nil {
			items = []string{}
		}
		return tuSettingsDTO{
			XboxUnityTitleUpdatesEnabled: settings.XboxUnityEnabled,
			InternetArchiveEnabled:       settings.InternetArchiveEnabled,
			ArchiveItems:                 items,
			AutoDownloadCompatible:       settings.AutoDownloadCompatible,
			DownloadsAvailable:           available,
			DownloadsFreeBytes:           free,
			XboxUnityProviderEnabled:     cfg.Enabled,
		}, nil
	}

	mux.HandleFunc("GET "+base+"/settings", func(w http.ResponseWriter, r *http.Request) {
		dto, err := settingsDTO(r.Context())
		if err != nil {
			tuError(w, err)
			return
		}
		respond(w, 200, dto)
	})

	// Partial update: omitted fields keep their current values.
	mux.HandleFunc("POST "+base+"/settings", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			XboxUnityTitleUpdatesEnabled *bool     `json:"xboxUnityTitleUpdatesEnabled"`
			InternetArchiveEnabled       *bool     `json:"internetArchiveEnabled"`
			ArchiveItems                 *[]string `json:"archiveItems"`
			AutoDownloadCompatible       *bool     `json:"autoDownloadCompatible"`
		}
		if !decode(w, r, &body) {
			return
		}
		settings, err := idx.TitleUpdateSettings(r.Context())
		if err != nil {
			tuError(w, err)
			return
		}
		if body.XboxUnityTitleUpdatesEnabled != nil {
			settings.XboxUnityEnabled = *body.XboxUnityTitleUpdatesEnabled
		}
		if body.InternetArchiveEnabled != nil {
			settings.InternetArchiveEnabled = *body.InternetArchiveEnabled
		}
		if body.ArchiveItems != nil {
			settings.ArchiveItems = *body.ArchiveItems
		}
		if body.AutoDownloadCompatible != nil {
			settings.AutoDownloadCompatible = *body.AutoDownloadCompatible
		}
		if _, err := idx.SetTitleUpdateSettings(r.Context(), settings); err != nil {
			tuError(w, err)
			return
		}
		dto, err := settingsDTO(r.Context())
		if err != nil {
			tuError(w, err)
			return
		}
		respond(w, 200, dto)
	})
}

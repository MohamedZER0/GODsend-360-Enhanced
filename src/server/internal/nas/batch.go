package nas

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"godsend/services/library"
	"godsend/services/metadata"
)

// Phase 5A.1 batch metadata/artwork jobs and their settings. All routes sit
// behind the authenticated mux (session + CSRF on POST), like the rest of
// the library tools. Providers stay opt-in: a job only runs providers the
// operator enabled, in the persisted priority order.

type batchJobDTO struct {
	ID          int64  `json:"id"`
	Mode        string `json:"mode"`
	Status      string `json:"status"`
	Force       bool   `json:"force"`
	Trigger     string `json:"trigger"`
	Concurrency int    `json:"concurrency"`
	Total       int    `json:"total"`
	Done        int    `json:"done"`
	Success     int    `json:"success"`
	Partial     int    `json:"partial"`
	Failed      int    `json:"failed"`
	Skipped     int    `json:"skipped"`
	Remaining   int    `json:"remaining"`
	Running     int    `json:"running"`
	CreatedAt   string `json:"createdAt"`
	StartedAt   string `json:"startedAt,omitempty"`
	FinishedAt  string `json:"finishedAt,omitempty"`
	Error       string `json:"error,omitempty"`
}

func projectBatchJob(j library.BatchJob) batchJobDTO {
	dto := batchJobDTO{
		ID: j.ID, Mode: j.Mode, Status: j.Status, Force: j.Force,
		Trigger: j.Trigger, Concurrency: j.Concurrency, Total: j.Total,
		Done: j.Done, Success: j.Success, Partial: j.Partial, Failed: j.Failed,
		Skipped: j.Skipped, Remaining: j.Remaining, Running: j.Running,
		CreatedAt: j.Created.Format(time.RFC3339Nano), Error: j.Error,
	}
	if !j.Started.IsZero() {
		dto.StartedAt = j.Started.Format(time.RFC3339Nano)
	}
	if !j.Finished.IsZero() {
		dto.FinishedAt = j.Finished.Format(time.RFC3339Nano)
	}
	return dto
}

type batchItemDTO struct {
	TitleID       string `json:"titleId"`
	Name          string `json:"name"`
	Status        string `json:"status"`
	MetadataOK    bool   `json:"metadataOk"`
	ArtworkOK     bool   `json:"artworkOk"`
	ArtworkStored int    `json:"artworkStored"`
	Attempts      int    `json:"attempts"`
	ErrorKind     string `json:"errorKind,omitempty"`
	Provider      string `json:"provider,omitempty"`
	UpdatedAt     string `json:"updatedAt,omitempty"`
}

type batchSettingsDTO struct {
	ProviderPriority      []string `json:"providerPriority"`
	AutoRetrieveMissing   bool     `json:"autoRetrieveMissing"`
	Concurrency           int      `json:"concurrency"`
	RequestTimeoutSeconds int      `json:"requestTimeoutSeconds"`
	MinRequestIntervalMS  int      `json:"minRequestIntervalMs"`
}

// effectivePriority returns the stored priority completed with any known
// providers it omits (in default order), so clients always see the full
// ordering. Unknown stored names are dropped.
func effectivePriority(stored []string) []string {
	out := []string{}
	for _, name := range stored {
		for _, known := range knownProviders {
			if name == known {
				out = append(out, name)
			}
		}
	}
	for _, known := range knownProviders {
		found := false
		for _, name := range out {
			found = found || name == known
		}
		if !found {
			out = append(out, known)
		}
	}
	return out
}

func projectBatchSettings(s library.BatchSettings) batchSettingsDTO {
	return batchSettingsDTO{
		ProviderPriority:      effectivePriority(s.ProviderPriority),
		AutoRetrieveMissing:   s.AutoRetrieveMissing,
		Concurrency:           s.Concurrency,
		RequestTimeoutSeconds: s.RequestTimeoutSeconds,
		MinRequestIntervalMS:  s.MinRequestIntervalMS,
	}
}

// batchProviderAdapter adapts a metadata.Provider to the library batch
// engine, classifying errors into sanitized kinds. Result data returned
// alongside an error is passed through so partial provider semantics keep
// working if providers grow them.
type batchProviderAdapter struct{ provider metadata.Provider }

func (a batchProviderAdapter) Name() string { return a.provider.Name() }

func (a batchProviderAdapter) Lookup(ctx context.Context, titleID, name string) (library.BatchLookup, error) {
	found, err := a.provider.Lookup(ctx, metadata.Query{TitleID: titleID, Name: name})
	out := library.BatchLookup{
		CanonicalTitle: found.CanonicalTitle, Description: found.Description,
		Publisher: found.Publisher, Developer: found.Developer,
		ReleaseDate: found.ReleaseDate, Region: found.Region,
		Edition: found.Edition, ProviderRef: found.ProviderRef,
		Partial: found.Partial, Warnings: found.Warnings,
	}
	for _, cand := range found.Artwork {
		out.Artwork = append(out.Artwork, library.BatchArtworkCandidate{
			Kind: cand.Kind, URL: cand.URL, ProviderRef: cand.ProviderRef,
			External: cand.External,
		})
	}
	if err != nil {
		return out, &library.BatchError{Kind: providerErrorCode(err)}
	}
	return out, nil
}

func (a batchProviderAdapter) FetchArtwork(ctx context.Context, c library.BatchArtworkCandidate) ([]byte, error) {
	data, err := a.provider.FetchArtwork(ctx, metadata.ArtworkCandidate{
		Kind: c.Kind, URL: c.URL, ProviderRef: c.ProviderRef, External: c.External,
	})
	if err != nil {
		return nil, &library.BatchError{Kind: providerErrorCode(err)}
	}
	return data, nil
}

// resolveBatchProviders builds the enabled providers in priority order.
func resolveBatchProviders(idx *library.Index) func(ctx context.Context) ([]library.BatchProvider, error) {
	return func(ctx context.Context) ([]library.BatchProvider, error) {
		configs, err := idx.ProviderConfigs(ctx)
		if err != nil {
			return nil, err
		}
		settings, err := idx.BatchSettings(ctx)
		if err != nil {
			return nil, err
		}
		byName := map[string]library.ProviderConfig{}
		for _, c := range configs {
			byName[c.Name] = c
		}
		out := []library.BatchProvider{}
		for _, name := range effectivePriority(settings.ProviderPriority) {
			cfg := byName[name]
			cfg.Name = name
			if !cfg.Enabled {
				continue
			}
			provider, err := buildProvider(cfg)
			if err != nil {
				continue
			}
			out = append(out, batchProviderAdapter{provider})
		}
		return out, nil
	}
}

func batchError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, sql.ErrNoRows):
		fail(w, 404, "not_found")
	case errors.Is(err, library.ErrBatchBusy):
		fail(w, 409, "busy")
	case errors.Is(err, library.ErrNoProviders):
		fail(w, 409, "provider_disabled")
	case errors.Is(err, library.ErrBatchTransition):
		fail(w, 409, "invalid_transition")
	case errors.Is(err, library.ErrBatchTitle):
		fail(w, 404, "title_not_found")
	case errors.Is(err, library.ErrBatchInvalid):
		fail(w, 400, "invalid_request")
	default:
		fail(w, 500, "catalog_unavailable")
	}
}

func registerBatch(mux *http.ServeMux, idx *library.Index, engine *library.BatchEngine) {
	const base = "/api/v1/library"

	mux.HandleFunc("POST "+base+"/metadata-jobs", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Mode     string   `json:"mode"`
			TitleIDs []string `json:"titleIds"`
			Force    bool     `json:"force"`
		}
		if !decode(w, r, &body) {
			return
		}
		job, err := engine.Start(r.Context(), library.BatchRequest{
			Mode: body.Mode, TitleIDs: body.TitleIDs, Force: body.Force,
		})
		if err != nil {
			batchError(w, err)
			return
		}
		respond(w, 202, projectBatchJob(job))
	})

	mux.HandleFunc("GET "+base+"/metadata-jobs", func(w http.ResponseWriter, r *http.Request) {
		jobs, err := idx.BatchJobs(r.Context(), 50)
		if err != nil {
			catalogError(w, err)
			return
		}
		items := make([]batchJobDTO, len(jobs))
		for i, j := range jobs {
			items[i] = projectBatchJob(j)
		}
		respond(w, 200, map[string]any{"items": items})
	})

	mux.HandleFunc("GET "+base+"/metadata-jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := batchJobID(w, r)
		if !ok {
			return
		}
		job, err := idx.BatchJob(r.Context(), id)
		if err != nil {
			batchError(w, err)
			return
		}
		respond(w, 200, projectBatchJob(job))
	})

	mux.HandleFunc("GET "+base+"/metadata-jobs/{id}/items", func(w http.ResponseWriter, r *http.Request) {
		id, ok := batchJobID(w, r)
		if !ok {
			return
		}
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			fail(w, 400, "invalid_filter")
			return
		}
		status, limit, offset := "", 100, 0
		for key, values := range q {
			if len(values) != 1 || len(values[0]) > 512 {
				fail(w, 400, "invalid_filter")
				return
			}
			switch key {
			case "status":
				status = values[0]
			case "limit", "offset":
				n, err := strconv.ParseUint(values[0], 10, 31)
				if err != nil || (key == "limit" && (n == 0 || n > 500)) {
					fail(w, 400, "invalid_filter")
					return
				}
				if key == "limit" {
					limit = int(n)
				} else {
					offset = int(n)
				}
			default:
				fail(w, 400, "invalid_filter")
				return
			}
		}
		items, total, err := idx.BatchItems(r.Context(), id, status, limit, offset)
		if err != nil {
			if errors.Is(err, library.ErrBatchInvalid) {
				fail(w, 400, "invalid_filter")
				return
			}
			batchError(w, err)
			return
		}
		out := make([]batchItemDTO, len(items))
		for i, it := range items {
			out[i] = batchItemDTO{
				TitleID: it.TitleID, Name: displayText(it.Name), Status: it.Status,
				MetadataOK: it.MetadataOK, ArtworkOK: it.ArtworkOK,
				ArtworkStored: it.ArtworkStored, Attempts: it.Attempts,
				ErrorKind: it.ErrorKind, Provider: it.Provider,
			}
			if !it.Updated.IsZero() {
				out[i].UpdatedAt = it.Updated.Format(time.RFC3339Nano)
			}
		}
		respond(w, 200, map[string]any{"items": out, "total": total})
	})

	for action, fn := range map[string]func(context.Context, int64) (library.BatchJob, error){
		"pause": engine.Pause, "resume": engine.Resume,
		"cancel": engine.Cancel, "retry-failed": engine.RetryFailed,
	} {
		mux.HandleFunc("POST "+base+"/metadata-jobs/{id}/"+action,
			func(w http.ResponseWriter, r *http.Request) {
				id, ok := batchJobID(w, r)
				if !ok {
					return
				}
				var body struct{}
				if !decode(w, r, &body) {
					return
				}
				job, err := fn(r.Context(), id)
				if err != nil {
					batchError(w, err)
					return
				}
				respond(w, 202, projectBatchJob(job))
			})
	}

	mux.HandleFunc("GET "+base+"/metadata-settings", func(w http.ResponseWriter, r *http.Request) {
		settings, err := idx.BatchSettings(r.Context())
		if err != nil {
			catalogError(w, err)
			return
		}
		respond(w, 200, projectBatchSettings(settings))
	})

	// Partial update: omitted fields keep their current values.
	mux.HandleFunc("POST "+base+"/metadata-settings", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ProviderPriority      *[]string `json:"providerPriority"`
			AutoRetrieveMissing   *bool     `json:"autoRetrieveMissing"`
			Concurrency           *int      `json:"concurrency"`
			RequestTimeoutSeconds *int      `json:"requestTimeoutSeconds"`
			MinRequestIntervalMS  *int      `json:"minRequestIntervalMs"`
		}
		if !decode(w, r, &body) {
			return
		}
		settings, err := idx.BatchSettings(r.Context())
		if err != nil {
			catalogError(w, err)
			return
		}
		if body.ProviderPriority != nil {
			// Must be an ordering of known providers without duplicates;
			// omitted providers are appended in default order.
			seen := map[string]bool{}
			for _, name := range *body.ProviderPriority {
				known := false
				for _, candidate := range knownProviders {
					known = known || candidate == name
				}
				if !known || seen[name] {
					fail(w, 400, "invalid_provider")
					return
				}
				seen[name] = true
			}
			settings.ProviderPriority = effectivePriority(*body.ProviderPriority)
		}
		if body.AutoRetrieveMissing != nil {
			settings.AutoRetrieveMissing = *body.AutoRetrieveMissing
		}
		if body.Concurrency != nil {
			settings.Concurrency = *body.Concurrency
		}
		if body.RequestTimeoutSeconds != nil {
			settings.RequestTimeoutSeconds = *body.RequestTimeoutSeconds
		}
		if body.MinRequestIntervalMS != nil {
			settings.MinRequestIntervalMS = *body.MinRequestIntervalMS
		}
		if err := idx.SetBatchSettings(r.Context(), settings); err != nil {
			if errors.Is(err, library.ErrBatchInvalid) {
				fail(w, 400, "invalid_request")
				return
			}
			catalogError(w, err)
			return
		}
		respond(w, 200, projectBatchSettings(settings))
	})
}

func batchJobID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("id")), 10, 64)
	if err != nil || id < 1 {
		fail(w, 400, "invalid_id")
		return 0, false
	}
	return id, true
}

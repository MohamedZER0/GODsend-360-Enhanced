package nas

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"godsend/services/library"
	"godsend/services/metadata"
)

// Phase 5C Conversion Workshop HTTP surface. All routes sit behind
// the authenticated mux (session + CSRF on POST). Conversions read
// the library and write only to the workspace/output areas; existing
// outputs are never overwritten. The Compressatorium token is
// write-only and never returned or logged.

type conversionRouteDTO struct {
	ID           string `json:"id"`
	Label        string `json:"label"`
	SourceFormat string `json:"sourceFormat"`
	TargetFormat string `json:"targetFormat"`
	Available    bool   `json:"available"`
	Reason       string `json:"reason"`
}

type conversionSettingsDTO struct {
	Concurrency   int     `json:"concurrency"`
	CPULimit      float64 `json:"cpuLimit"`
	MemoryLimitMB int     `json:"memoryLimitMB"`
	AutoVerify    bool    `json:"autoVerify"`
}

type compressatoriumDTO struct {
	Configured    bool                        `json:"configured"`
	Enabled       bool                        `json:"enabled"`
	HasToken      bool                        `json:"hasToken"`
	BaseURL       string                      `json:"baseUrl"`
	Capabilities  []string                    `json:"capabilities"`
	LastTestOK    bool                        `json:"lastTestOk"`
	LastTestError string                      `json:"lastTestError"`
	PathMappings  []compressatoriumMappingDTO `json:"pathMappings"`
}

type compressatoriumMappingDTO struct {
	Local  string `json:"local"`
	Remote string `json:"remote"`
}

type conversionSummaryDTO struct {
	WorkspaceAvailable bool                  `json:"workspaceAvailable"`
	OutputAvailable    bool                  `json:"outputAvailable"`
	DownloadsAvailable bool                  `json:"downloadsAvailable"`
	WorkspaceFreeBytes int64                 `json:"workspaceFreeBytes"`
	OutputFreeBytes    int64                 `json:"outputFreeBytes"`
	Routes             []conversionRouteDTO  `json:"routes"`
	Settings           conversionSettingsDTO `json:"settings"`
	Compressatorium    compressatoriumDTO    `json:"compressatorium"`
	Stats              conversionStatsDTO    `json:"stats"`
}

type conversionStatsDTO struct {
	Queued      int   `json:"queued"`
	Running     int   `json:"running"`
	Completed   int   `json:"completed"`
	Failed      int   `json:"failed"`
	Outputs     int   `json:"outputs"`
	OutputBytes int64 `json:"outputBytes"`
}

func projectConversionSettings(s library.ConversionSettings) conversionSettingsDTO {
	return conversionSettingsDTO{
		Concurrency: s.Concurrency, CPULimit: s.CPULimit,
		MemoryLimitMB: s.MemoryLimitMB, AutoVerify: s.AutoVerify,
	}
}

func projectCompressatorium(s library.ConversionSettings) compressatoriumDTO {
	mappings := make([]compressatoriumMappingDTO, len(s.Compressatorium.PathMappings))
	for i, m := range s.Compressatorium.PathMappings {
		mappings[i] = compressatoriumMappingDTO{Local: m.Local, Remote: m.Remote}
	}
	capabilities := s.Capabilities
	if capabilities == nil {
		capabilities = []string{}
	}
	return compressatoriumDTO{
		Configured:    s.Compressatorium.BaseURL != "",
		Enabled:       s.Compressatorium.Enabled,
		HasToken:      s.HasToken,
		BaseURL:       s.Compressatorium.BaseURL,
		Capabilities:  capabilities,
		LastTestOK:    s.LastTestOK,
		LastTestError: s.LastTestError,
		PathMappings:  mappings,
	}
}

type conversionSourceDTO struct {
	PackageID int64    `json:"packageId"`
	TitleID   string   `json:"titleId"`
	MediaID   string   `json:"mediaId"`
	Name      string   `json:"name"`
	Kind      string   `json:"kind"`
	Format    string   `json:"format"`
	Disc      int      `json:"disc"`
	Discs     int      `json:"discs"`
	Edition   string   `json:"edition"`
	Size      int64    `json:"size"`
	Routes    []string `json:"routes"`
}

func projectConversionSource(s library.ConversionSourceInfo) conversionSourceDTO {
	routes := s.Routes
	if routes == nil {
		routes = []string{}
	}
	return conversionSourceDTO{
		PackageID: s.PackageID, TitleID: s.TitleID, MediaID: s.MediaID,
		Name: displayText(s.Name), Kind: s.Kind, Format: s.Format,
		Disc: s.Disc, Discs: s.Discs, Edition: displayText(s.Edition),
		Size: s.Size, Routes: routes,
	}
}

type conversionPlanItemDTO struct {
	PackageID      int64  `json:"packageId"`
	Name           string `json:"name"`
	TitleID        string `json:"titleId"`
	MediaID        string `json:"mediaId"`
	Disc           int    `json:"disc"`
	Discs          int    `json:"discs"`
	Route          string `json:"route"`
	EstimatedBytes int64  `json:"estimatedBytes"`
	OutputName     string `json:"outputName"`
	Conflict       string `json:"conflict"`
}

type conversionPlanDTO struct {
	Items               []conversionPlanItemDTO `json:"items"`
	TotalEstimatedBytes int64                   `json:"totalEstimatedBytes"`
	Destination         string                  `json:"destination"`
	Warnings            []string                `json:"warnings"`
}

type conversionJobDTO struct {
	ID          int64  `json:"id"`
	Kind        string `json:"kind"`
	Status      string `json:"status"`
	Route       string `json:"route"`
	Total       int    `json:"total"`
	Queued      int    `json:"queued"`
	Running     int    `json:"running"`
	Completed   int    `json:"completed"`
	Failed      int    `json:"failed"`
	Skipped     int    `json:"skipped"`
	BytesDone   int64  `json:"bytesDone"`
	BytesTotal  int64  `json:"bytesTotal"`
	Percent     int    `json:"percent"`
	EtaSeconds  int64  `json:"etaSeconds"`
	CurrentName string `json:"currentName"`
	CreatedMS   int64  `json:"createdMs"`
	StartedMS   int64  `json:"startedMs"`
	FinishedMS  int64  `json:"finishedMs"`
	Error       string `json:"error"`
}

func projectConversionJob(j library.ConversionJob) conversionJobDTO {
	return conversionJobDTO{
		ID: j.ID, Kind: j.Kind, Status: j.Status, Route: j.Route,
		Total: j.Total, Queued: j.Queued, Running: j.Running,
		Completed: j.Completed, Failed: j.Failed, Skipped: j.Skipped,
		BytesDone: j.BytesDone, BytesTotal: j.BytesTotal,
		Percent: j.Percent, EtaSeconds: j.EtaSeconds,
		CurrentName: displayText(j.CurrentName),
		CreatedMS:   j.CreatedMS, StartedMS: j.StartedMS,
		FinishedMS: j.FinishedMS, Error: j.Error,
	}
}

type conversionJobItemDTO struct {
	ID           int64  `json:"id"`
	PackageID    int64  `json:"packageId"`
	Name         string `json:"name"`
	TitleID      string `json:"titleId"`
	Disc         int    `json:"disc"`
	Route        string `json:"route"`
	Status       string `json:"status"`
	BytesDone    int64  `json:"bytesDone"`
	BytesTotal   int64  `json:"bytesTotal"`
	SpeedBPS     int64  `json:"speedBps"`
	OutputName   string `json:"outputName"`
	OutputSize   int64  `json:"outputSize"`
	SHA256       string `json:"sha256"`
	ErrorKind    string `json:"errorKind"`
	ErrorMessage string `json:"errorMessage"`
	Attempts     int    `json:"attempts"`
}

type conversionOutputDTO struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	TitleID    string `json:"titleId"`
	MediaID    string `json:"mediaId"`
	Disc       int    `json:"disc"`
	Discs      int    `json:"discs"`
	Format     string `json:"format"`
	Route      string `json:"route"`
	Size       int64  `json:"size"`
	SHA256     string `json:"sha256"`
	CreatedMS  int64  `json:"createdMs"`
	SourceName string `json:"sourceName"`
}

func projectConversionOutput(o library.ConversionOutput) conversionOutputDTO {
	return conversionOutputDTO{
		ID: o.ID, Name: o.Name, TitleID: o.TitleID, MediaID: o.MediaID,
		Disc: o.Disc, Discs: o.Discs, Format: o.Format, Route: o.Route,
		Size: o.Size, SHA256: o.SHA256, CreatedMS: o.CreatedMS,
		SourceName: displayText(o.SourceName),
	}
}

type conversionImportDTO struct {
	Name           string `json:"name"`
	Size           int64  `json:"size"`
	DetectedFormat string `json:"detectedFormat"`
	TitleID        string `json:"titleId"`
	MediaID        string `json:"mediaId"`
	Disc           int    `json:"disc"`
	Matched        bool   `json:"matched"`
}

// compressatoriumAdapter adapts the metadata client to the library
// engine, classifying errors into sanitized kinds.
type compressatoriumAdapter struct{ client *metadata.Compressatorium }

func compressatoriumAdapterError(err error) error {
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

func (a compressatoriumAdapter) Test(ctx context.Context) (library.CompressatoriumStatus, error) {
	status, err := a.client.Test(ctx)
	if err != nil {
		return library.CompressatoriumStatus{}, compressatoriumAdapterError(err)
	}
	return library.CompressatoriumStatus{Version: status.Version, Capabilities: status.Capabilities}, nil
}

func (a compressatoriumAdapter) Submit(ctx context.Context, remotePath, mode string) (string, error) {
	id, err := a.client.Submit(ctx, remotePath, mode)
	if err != nil {
		return "", compressatoriumAdapterError(err)
	}
	return id, nil
}

func (a compressatoriumAdapter) Poll(ctx context.Context, jobID string) (library.CompressatoriumJobState, error) {
	job, err := a.client.Poll(ctx, jobID)
	if err != nil {
		return library.CompressatoriumJobState{}, compressatoriumAdapterError(err)
	}
	return library.CompressatoriumJobState{
		Status: job.Status, Progress: job.Progress, OutputPath: job.OutputPath,
	}, nil
}

func (a compressatoriumAdapter) Cancel(ctx context.Context, jobID string) error {
	return compressatoriumAdapterError(a.client.Cancel(ctx, jobID))
}

// resolveCompressatorium builds the client from persisted settings.
// It returns nil when no base URL is configured; enablement is
// enforced by the engine for conversion routes, while connection
// tests are allowed before enabling.
func resolveCompressatorium(idx *library.Index) func(ctx context.Context) (library.CompressatoriumClient, error) {
	return func(ctx context.Context) (library.CompressatoriumClient, error) {
		settings, err := idx.ConversionSettings(ctx)
		if err != nil {
			return nil, err
		}
		if settings.Compressatorium.BaseURL == "" {
			return nil, nil
		}
		cfg, _, err := idx.ProviderConfig(ctx, "compressatorium")
		if err != nil {
			return nil, err
		}
		return compressatoriumAdapter{&metadata.Compressatorium{
			BaseURL: settings.Compressatorium.BaseURL, Token: cfg.Secret,
		}}, nil
	}
}

func conversionError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, sql.ErrNoRows):
		fail(w, 404, "not_found")
	case errors.Is(err, library.ErrConversionBusy):
		fail(w, 409, "busy")
	case errors.Is(err, library.ErrConversionTransition):
		fail(w, 409, "invalid_transition")
	case errors.Is(err, library.ErrConversionInvalidRoute):
		fail(w, 400, "invalid_route")
	case errors.Is(err, library.ErrConversionRouteUnavailable):
		fail(w, 409, "route_unavailable")
	case errors.Is(err, library.ErrConversionSourceUnavailable):
		fail(w, 409, "source_unavailable")
	case errors.Is(err, library.ErrConversionWorkspaceUnavailable):
		fail(w, 409, "workspace_unavailable")
	case errors.Is(err, library.ErrConversionOutputUnavailable):
		fail(w, 409, "output_unavailable")
	case errors.Is(err, library.ErrConversionDownloadsUnavailable):
		fail(w, 409, "downloads_unavailable")
	case errors.Is(err, library.ErrConversionInsufficientSpace):
		fail(w, 409, "insufficient_space")
	case errors.Is(err, library.ErrConversionOutputConflict):
		fail(w, 409, "output_conflict")
	case errors.Is(err, library.ErrConversionCompressatorium):
		fail(w, 409, "compressatorium_unavailable")
	case errors.Is(err, library.ErrConversionInvalidSettings):
		fail(w, 400, "invalid_settings")
	case errors.Is(err, library.ErrConversionInvalidImport):
		fail(w, 400, "invalid_import")
	case errors.Is(err, library.ErrConversionInvalid):
		fail(w, 400, "invalid_request")
	default:
		fail(w, 500, "catalog_unavailable")
	}
}

func registerConversion(mux *http.ServeMux, idx *library.Index, engine *library.ConversionEngine) {
	const base = "/api/v1/conversion"

	mux.HandleFunc("GET "+base+"/summary", func(w http.ResponseWriter, r *http.Request) {
		summary, err := engine.Summary(r.Context())
		if err != nil {
			conversionError(w, err)
			return
		}
		routes := make([]conversionRouteDTO, len(summary.Routes))
		for i, route := range summary.Routes {
			routes[i] = conversionRouteDTO{
				ID: string(route.Route), Label: route.Label,
				SourceFormat: string(route.SourceFormat),
				TargetFormat: string(route.TargetFormat),
				Available:    route.Available, Reason: route.UnavailableReason,
			}
		}
		respond(w, 200, conversionSummaryDTO{
			WorkspaceAvailable: summary.WorkspaceAvailable,
			OutputAvailable:    summary.OutputAvailable,
			DownloadsAvailable: summary.DownloadsAvailable,
			WorkspaceFreeBytes: summary.WorkspaceFreeBytes,
			OutputFreeBytes:    summary.OutputFreeBytes,
			Routes:             routes,
			Settings:           projectConversionSettings(summary.Settings),
			Compressatorium:    projectCompressatorium(summary.Settings),
			Stats: conversionStatsDTO{
				Queued: summary.Stats.Queued, Running: summary.Stats.Running,
				Completed: summary.Stats.Completed, Failed: summary.Stats.Failed,
				Outputs: summary.Stats.Outputs, OutputBytes: summary.Stats.OutputBytes,
			},
		})
	})

	mux.HandleFunc("GET "+base+"/sources", func(w http.ResponseWriter, r *http.Request) {
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			fail(w, 400, "invalid_request")
			return
		}
		search, format := "", ""
		for key, values := range q {
			if len(values) != 1 || len(values[0]) > 512 {
				fail(w, 400, "invalid_request")
				return
			}
			switch key {
			case "search":
				search = strings.TrimSpace(values[0])
			case "format":
				format = values[0]
			default:
				fail(w, 400, "invalid_request")
				return
			}
		}
		sources, err := engine.Sources(r.Context(), search, format)
		if err != nil {
			conversionError(w, err)
			return
		}
		out := make([]conversionSourceDTO, len(sources))
		for i, source := range sources {
			out[i] = projectConversionSource(source)
		}
		respond(w, 200, map[string]any{"sources": out})
	})

	mux.HandleFunc("POST "+base+"/plan", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			PackageIDs []int64 `json:"packageIds"`
			Route      string  `json:"route"`
		}
		if !decodeLarge(w, r, &body, 1<<20) {
			return
		}
		plan, err := engine.Plan(r.Context(), body.PackageIDs, library.ConversionRoute(body.Route))
		if err != nil {
			conversionError(w, err)
			return
		}
		out := conversionPlanDTO{
			Items: []conversionPlanItemDTO{}, TotalEstimatedBytes: plan.TotalEstimatedBytes,
			Destination: plan.Destination, Warnings: plan.Warnings,
		}
		if out.Warnings == nil {
			out.Warnings = []string{}
		}
		for _, item := range plan.Items {
			out.Items = append(out.Items, conversionPlanItemDTO{
				PackageID: item.PackageID, Name: displayText(item.Name),
				TitleID: item.TitleID, MediaID: item.MediaID,
				Disc: item.Disc, Discs: item.Discs, Route: item.Route,
				EstimatedBytes: item.EstimatedBytes, OutputName: item.OutputName,
				Conflict: item.Conflict,
			})
		}
		respond(w, 200, out)
	})

	mux.HandleFunc("POST "+base+"/jobs", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			PackageIDs []int64 `json:"packageIds"`
			Route      string  `json:"route"`
			Verify     bool    `json:"verify"`
		}
		if !decodeLarge(w, r, &body, 1<<20) {
			return
		}
		job, err := engine.Start(r.Context(), body.PackageIDs, library.ConversionRoute(body.Route), body.Verify)
		if err != nil {
			conversionError(w, err)
			return
		}
		respond(w, 202, projectConversionJob(job))
	})

	mux.HandleFunc("GET "+base+"/jobs", func(w http.ResponseWriter, r *http.Request) {
		jobs, err := engine.Jobs(r.Context(), 50)
		if err != nil {
			conversionError(w, err)
			return
		}
		out := make([]conversionJobDTO, len(jobs))
		for i, job := range jobs {
			out[i] = projectConversionJob(job)
		}
		respond(w, 200, map[string]any{"jobs": out})
	})

	jobIDParam := func(w http.ResponseWriter, r *http.Request) (int64, bool) {
		id, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("id")), 10, 64)
		if err != nil || id < 1 {
			fail(w, 400, "invalid_request")
			return 0, false
		}
		return id, true
	}

	mux.HandleFunc("GET "+base+"/jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := jobIDParam(w, r)
		if !ok {
			return
		}
		job, err := engine.Job(r.Context(), id)
		if err != nil {
			conversionError(w, err)
			return
		}
		respond(w, 200, projectConversionJob(job))
	})

	mux.HandleFunc("GET "+base+"/jobs/{id}/items", func(w http.ResponseWriter, r *http.Request) {
		id, ok := jobIDParam(w, r)
		if !ok {
			return
		}
		items, err := engine.JobItems(r.Context(), id)
		if err != nil {
			conversionError(w, err)
			return
		}
		out := make([]conversionJobItemDTO, len(items))
		for i, item := range items {
			out[i] = conversionJobItemDTO{
				ID: item.ID, PackageID: item.PackageID, Name: displayText(item.Name),
				TitleID: item.TitleID, Disc: item.Disc, Route: item.Route,
				Status: item.Status, BytesDone: item.BytesDone, BytesTotal: item.BytesTotal,
				SpeedBPS: item.SpeedBPS, OutputName: item.OutputName,
				OutputSize: item.OutputSize, SHA256: item.SHA256,
				ErrorKind: item.ErrorKind, ErrorMessage: item.ErrorMessage,
				Attempts: item.Attempts,
			}
		}
		respond(w, 200, map[string]any{"items": out})
	})

	for action, fn := range map[string]func(context.Context, int64) (library.ConversionJob, error){
		"pause": engine.Pause, "resume": engine.Resume,
		"cancel": engine.Cancel, "retry-failed": engine.RetryFailed,
	} {
		mux.HandleFunc("POST "+base+"/jobs/{id}/"+action, func(w http.ResponseWriter, r *http.Request) {
			id, ok := jobIDParam(w, r)
			if !ok {
				return
			}
			var body struct{}
			if !decode(w, r, &body) {
				return
			}
			job, err := fn(r.Context(), id)
			if err != nil {
				conversionError(w, err)
				return
			}
			respond(w, 202, projectConversionJob(job))
		})
	}

	mux.HandleFunc("GET "+base+"/outputs", func(w http.ResponseWriter, r *http.Request) {
		outputs, err := engine.Outputs(r.Context(), 500)
		if err != nil {
			conversionError(w, err)
			return
		}
		out := make([]conversionOutputDTO, len(outputs))
		for i, output := range outputs {
			out[i] = projectConversionOutput(output)
		}
		respond(w, 200, map[string]any{"outputs": out})
	})

	mux.HandleFunc("GET "+base+"/titles/{titleId}", func(w http.ResponseWriter, r *http.Request) {
		titleID, ok := tuTitleParam(w, r)
		if !ok {
			return
		}
		sources, outputs, err := engine.TitleSources(r.Context(), titleID)
		if err != nil {
			conversionError(w, err)
			return
		}
		sourceDTOs := make([]conversionSourceDTO, len(sources))
		for i, source := range sources {
			sourceDTOs[i] = projectConversionSource(source)
		}
		outputDTOs := make([]conversionOutputDTO, len(outputs))
		for i, output := range outputs {
			outputDTOs[i] = projectConversionOutput(output)
		}
		respond(w, 200, map[string]any{
			"sources": sourceDTOs, "previousResults": outputDTOs,
		})
	})

	mux.HandleFunc("GET "+base+"/imports", func(w http.ResponseWriter, r *http.Request) {
		imports, _, err := engine.Imports(r.Context())
		if err != nil {
			conversionError(w, err)
			return
		}
		out := make([]conversionImportDTO, len(imports))
		for i, imp := range imports {
			out[i] = conversionImportDTO{
				Name: imp.Name, Size: imp.Size, DetectedFormat: imp.DetectedFormat,
				TitleID: imp.TitleID, MediaID: imp.MediaID, Disc: imp.Disc,
				Matched: imp.Matched,
			}
		}
		respond(w, 200, map[string]any{"imports": out})
	})

	mux.HandleFunc("POST "+base+"/import", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Name string `json:"name"`
		}
		if !decode(w, r, &body) {
			return
		}
		output, err := engine.Import(r.Context(), body.Name)
		if err != nil {
			conversionError(w, err)
			return
		}
		respond(w, 201, projectConversionOutput(output))
	})

	// Partial update: omitted fields keep current values; an empty
	// token keeps the saved token (write-only field).
	mux.HandleFunc("POST "+base+"/settings", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Concurrency   *int                         `json:"concurrency"`
			CPULimit      *float64                     `json:"cpuLimit"`
			MemoryLimitMB *int                         `json:"memoryLimitMB"`
			AutoVerify    *bool                        `json:"autoVerify"`
			Enabled       *bool                        `json:"compressatoriumEnabled"`
			BaseURL       *string                      `json:"compressatoriumBaseUrl"`
			Token         *string                      `json:"compressatoriumToken"`
			PathMappings  *[]compressatoriumMappingDTO `json:"compressatoriumPathMappings"`
		}
		if !decode(w, r, &body) {
			return
		}
		settings, err := idx.ConversionSettings(r.Context())
		if err != nil {
			conversionError(w, err)
			return
		}
		if body.Concurrency != nil {
			settings.Concurrency = *body.Concurrency
		}
		if body.CPULimit != nil {
			settings.CPULimit = *body.CPULimit
		}
		if body.MemoryLimitMB != nil {
			settings.MemoryLimitMB = *body.MemoryLimitMB
		}
		if body.AutoVerify != nil {
			settings.AutoVerify = *body.AutoVerify
		}
		if body.Enabled != nil {
			settings.Compressatorium.Enabled = *body.Enabled
		}
		if body.BaseURL != nil {
			settings.Compressatorium.BaseURL = *body.BaseURL
		}
		if body.PathMappings != nil {
			mappings := make([]library.CompressatoriumPathMapping, len(*body.PathMappings))
			for i, m := range *body.PathMappings {
				mappings[i] = library.CompressatoriumPathMapping{Local: m.Local, Remote: m.Remote}
			}
			settings.Compressatorium.PathMappings = mappings
		}
		token := ""
		if body.Token != nil {
			token = *body.Token
		}
		saved, err := engine.SetConversionSettings(r.Context(), settings, token)
		if err != nil {
			conversionError(w, err)
			return
		}
		respond(w, 200, map[string]any{
			"settings":        projectConversionSettings(saved),
			"compressatorium": projectCompressatorium(saved),
		})
	})

	mux.HandleFunc("POST "+base+"/compressatorium/test", func(w http.ResponseWriter, r *http.Request) {
		var body struct{}
		if !decode(w, r, &body) {
			return
		}
		result, err := engine.TestCompressatorium(r.Context())
		if err != nil {
			conversionError(w, err)
			return
		}
		capabilities := result.Capabilities
		if capabilities == nil {
			capabilities = []string{}
		}
		respond(w, 200, map[string]any{
			"ok": result.OK, "version": result.Version,
			"capabilities": capabilities, "error": result.Error,
		})
	})
}

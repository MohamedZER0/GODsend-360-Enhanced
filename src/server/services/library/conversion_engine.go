package library

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// ConversionEngine runs at most one persistent conversion job at a
// time, with configurable item concurrency inside the job. Pausing
// cancels in-flight items (partial workspace output is removed) and
// keeps the queue paused; resuming restarts those items from scratch.
// Construction reconciles jobs a previous process left running and
// removes stale workspace temp directories. The engine requires
// exclusive ownership of the data directory, like the other engines.
type ConversionEngine struct {
	idx     *Index
	resolve func(ctx context.Context) (CompressatoriumClient, error)
	opts    ConversionEngineOptions

	// publishFault is a test seam simulating crashes mid-publish.
	publishFault func(stage string) error

	mu       sync.Mutex
	activeID int64
	cancel   context.CancelFunc
	done     chan struct{}
	closing  bool
	wg       sync.WaitGroup
}

// ConversionEngineOptions configures the writable areas. Roots are
// never created: an absent, unwritable or symlinked root disables the
// features that need it while the rest keep working.
type ConversionEngineOptions struct {
	WorkspaceDir string // default /workspace in the NAS
	OutputDir    string // default /output in the NAS
	DownloadsDir string // default /downloads; imports live under it
	// FreeBytes is a test seam overriding statfs.
	FreeBytes func(dir string) (int64, bool)
	// DeviceID is a test seam overriding filesystem identity lookup,
	// used to detect workspace/output sharing one storage pool.
	DeviceID func(dir string) (string, bool)
	// PollInterval is the Compressatorium status poll cadence.
	PollInterval time.Duration
	// ISOArchiveResolve builds the original-ISO archive client from
	// persisted settings (separate allowlist). Nil disables downloads.
	ISOArchiveResolve func(ctx context.Context) (ISOArchiveClient, error)
}

// SetISOArchiveResolver wires the ISO archive client after
// construction (the NAS layer builds it from persisted settings).
func (e *ConversionEngine) SetISOArchiveResolver(resolve func(ctx context.Context) (ISOArchiveClient, error)) {
	e.opts.ISOArchiveResolve = resolve
}

const conversionSpaceMargin = 64 << 20

func NewConversionEngine(idx *Index, resolve func(ctx context.Context) (CompressatoriumClient, error), opts ConversionEngineOptions) (*ConversionEngine, error) {
	if opts.PollInterval <= 0 {
		opts.PollInterval = 2 * time.Second
	}
	e := &ConversionEngine{idx: idx, resolve: resolve, opts: opts}
	ctx := context.Background()
	for _, stmt := range []string{
		"UPDATE conversion_jobs SET status='interrupted',error='interrupted' WHERE status='running'",
		"UPDATE conversion_job_items SET status='pending',speed_bps=0 WHERE status='running'",
	} {
		if _, err := idx.db.ExecContext(ctx, stmt); err != nil {
			return nil, err
		}
	}
	e.removeStalePublish()
	e.reconcilePublished(ctx)
	e.removeStaleTemps()
	return e, nil
}

// Close stops the active job and leaves it interrupted (resumable
// after restart), exactly like a crash would. A paused job stays
// paused.
func (e *ConversionEngine) Close() {
	e.mu.Lock()
	e.closing = true
	if e.cancel != nil {
		e.cancel()
	}
	e.mu.Unlock()
	e.wg.Wait()
	ctx := context.Background()
	_, _ = e.idx.db.ExecContext(ctx,
		"UPDATE conversion_jobs SET status='interrupted',error='interrupted' WHERE status='running'")
	_, _ = e.idx.db.ExecContext(ctx,
		"UPDATE conversion_job_items SET status='pending',speed_bps=0 WHERE status='running'")
	e.removeStaleTemps()
}

// dirStatus reports whether a writable root is usable and its free
// bytes (known=false when statfs is unavailable).
func (e *ConversionEngine) dirStatus(dir string) (available bool, free int64, known bool) {
	if dir == "" || !filepath.IsAbs(dir) {
		return false, 0, false
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return false, 0, false
	}
	if e.opts.FreeBytes != nil {
		free, known := e.opts.FreeBytes(dir)
		return true, max(free, 0), known
	}
	free, writable, known := downloadsFree(dir)
	if !writable {
		return false, 0, known
	}
	return true, max(free, 0), known
}

// StorageStatus exposes workspace/output/downloads availability.
func (e *ConversionEngine) StorageStatus() (workspace, output, downloads bool) {
	workspace, _, _ = e.dirStatus(e.opts.WorkspaceDir)
	output, _, _ = e.dirStatus(e.opts.OutputDir)
	downloads, _, _ = e.dirStatus(e.opts.DownloadsDir)
	return workspace, output, downloads
}

func (e *ConversionEngine) checkSpace(dir string, needed int64, unavailable error) error {
	available, free, known := e.dirStatus(dir)
	if !available {
		return unavailable
	}
	if needed > 0 && known && free < needed+conversionSpaceMargin {
		return ErrConversionInsufficientSpace
	}
	return nil
}

// sameStoragePool reports whether workspace and output live on one
// filesystem. Unknown identity is treated as shared: combined
// accounting is the conservative assumption.
func (e *ConversionEngine) sameStoragePool() bool {
	id := func(dir string) (string, bool) {
		if e.opts.DeviceID != nil {
			return e.opts.DeviceID(dir)
		}
		info, err := os.Lstat(dir)
		if err != nil {
			return "", false
		}
		dev := deviceID(info)
		return dev, dev != ""
	}
	workspace, workspaceOK := id(e.opts.WorkspaceDir)
	output, outputOK := id(e.opts.OutputDir)
	if !workspaceOK || !outputOK {
		return true
	}
	return workspace == output
}

// conversionPeak estimates peak bytes held in workspace and output
// for one item. Intermediate images coexist with the result in the
// workspace (extracted-to-GOD builds an XISO first; ZAR stages a
// full ISO copy next to the archive), and publication copies across
// mounts while the workspace original still exists, so the output
// staging copy is additional to the workspace bytes.
func conversionPeak(route ConversionRoute, estimated, sourceSize int64) (workspace, output int64) {
	workspace, output = estimated, estimated
	switch route {
	case RouteXEXToGOD:
		workspace = 2 * estimated
	case RouteISOToZAR, RouteISOToXISO:
		workspace = sourceSize + estimated
	}
	return workspace, output
}

// checkConversionSpace validates workspace and output requirements.
// On one shared pool the requirements are summed against the pool's
// free space once: checking each side separately would let a job
// start that exhausts the pool midway, because completed outputs
// accumulate while later items still need workspace and a staging
// copy. On separate pools each side is checked against its own.
func (e *ConversionEngine) checkConversionSpace(workspaceNeed, outputNeed int64) error {
	workspaceOK, workspaceFree, workspaceKnown := e.dirStatus(e.opts.WorkspaceDir)
	if !workspaceOK {
		return ErrConversionWorkspaceUnavailable
	}
	outputOK, outputFree, outputKnown := e.dirStatus(e.opts.OutputDir)
	if !outputOK {
		return ErrConversionOutputUnavailable
	}
	if e.sameStoragePool() {
		known := workspaceKnown || outputKnown
		free := workspaceFree
		if outputKnown && (!workspaceKnown || outputFree < free) {
			free = outputFree
		}
		if known && free < workspaceNeed+outputNeed+conversionSpaceMargin {
			return ErrConversionInsufficientSpace
		}
		return nil
	}
	if workspaceKnown && workspaceFree < workspaceNeed+conversionSpaceMargin {
		return ErrConversionInsufficientSpace
	}
	if outputKnown && outputFree < outputNeed+conversionSpaceMargin {
		return ErrConversionInsufficientSpace
	}
	return nil
}

// ensureSafeSubdir creates nested directories below an already
// validated root, rejecting symlink or non-directory components.
func ensureSafeSubdir(root string, parts ...string) (string, error) {
	dir := root
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || strings.ContainsAny(part, "/\\\x00") {
			return "", ErrConversionInvalid
		}
		dir = filepath.Join(dir, part)
		if err := ensureSafeDir(dir); err != nil {
			return "", err
		}
	}
	return dir, nil
}

// removeStaleTemps deletes leftover per-item temp directories under
// <workspace>/conversion. Only plain directories with our naming
// scheme are removed; symlinks are never followed.
func (e *ConversionEngine) removeStaleTemps() {
	if ok, _, _ := e.dirStatus(e.opts.WorkspaceDir); !ok {
		return
	}
	root := filepath.Join(e.opts.WorkspaceDir, "conversion")
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() && entry.Type()&os.ModeSymlink == 0 &&
			strings.HasPrefix(entry.Name(), "job-") {
			_ = os.RemoveAll(filepath.Join(root, entry.Name()))
		}
	}
}

// ---- Source resolution -----------------------------------------------------

// libraryRoot opens the library root after verifying the catalog
// mount identity still matches, like CheckSource.
func (e *ConversionEngine) libraryRoot(ctx context.Context) (*os.Root, error) {
	var mount string
	if err := e.idx.db.QueryRowContext(ctx, "SELECT mount FROM catalog").Scan(&mount); err != nil {
		return nil, err
	}
	r, err := os.OpenRoot(e.idx.root)
	if err != nil {
		return nil, ErrUnavailable
	}
	st, err := r.Stat(".")
	if err != nil || mount == "" || fileIdentity(st) != mount {
		r.Close()
		return nil, ErrMountChanged
	}
	return r, nil
}

// libraryAbs resolves a slash-relative catalog path to an absolute
// path, verifying every component through the rooted API is a plain
// directory/file (never a symlink) inside the library.
func libraryAbs(root *os.Root, rootAbs, relSlash string) (string, error) {
	if relSlash == "" || relSlash == "." || !fs.ValidPath(relSlash) {
		return "", ErrConversionSourceUnavailable
	}
	parts := strings.Split(relSlash, "/")
	for n := 1; n <= len(parts); n++ {
		prefix := strings.Join(parts[:n], "/")
		info, err := root.Lstat(prefix)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return "", ErrConversionSourceUnavailable
		}
		if n < len(parts) && !info.IsDir() {
			return "", ErrConversionSourceUnavailable
		}
		if n == len(parts) && !info.IsDir() && !info.Mode().IsRegular() {
			return "", ErrConversionSourceUnavailable
		}
	}
	return filepath.Join(rootAbs, filepath.FromSlash(relSlash)), nil
}

// conversionSource builds a core ConversionSource for a catalog item.
// The returned cleanup closes the library root; callbacks are only
// valid until then. The library is only ever read.
func (e *ConversionEngine) conversionSource(ctx context.Context, item Item) (ConversionSource, func(), error) {
	root, err := e.libraryRoot(ctx)
	if err != nil {
		return ConversionSource{}, nil, err
	}
	cleanup := func() { root.Close() }
	src := ConversionSource{
		Kind: item.Kind, TitleID: item.TitleID, MediaID: item.MediaID,
		Disc: int(item.Disc), Discs: int(item.Discs), Name: item.Name, Size: item.Size,
	}
	open := func(rel string) func() (*os.File, error) {
		return func() (*os.File, error) {
			if _, err := libraryAbs(root, e.idx.root, rel); err != nil {
				return nil, err
			}
			return root.Open(rel)
		}
	}
	switch item.Kind {
	case "iso":
		src.Open = open(item.Path)
	case "god":
		src.Open = open(item.Path)
		segments := map[string]string{}
		for _, segment := range item.Segments {
			if !strings.EqualFold(path.Dir(segment), item.Path+".data") {
				cleanup()
				return ConversionSource{}, nil, ErrConversionSourceUnavailable
			}
			segments[path.Base(segment)] = segment
			src.Segments = append(src.Segments, path.Base(segment))
		}
		slices.Sort(src.Segments)
		src.OpenSegment = func(name string) (*os.File, error) {
			rel, ok := segments[name]
			if !ok {
				return nil, fs.ErrNotExist
			}
			return open(rel)()
		}
	case "xex":
		dir := path.Dir(item.Path)
		if dir == "." {
			// An extracted folder at the library root would expose the
			// whole library as one game; refuse it.
			cleanup()
			return ConversionSource{}, nil, ErrConversionSourceUnavailable
		}
		abs, err := libraryAbs(root, e.idx.root, dir)
		if err != nil {
			cleanup()
			return ConversionSource{}, nil, err
		}
		// The executable itself must be a plain file inside the folder.
		if _, err := libraryAbs(root, e.idx.root, item.Path); err != nil {
			cleanup()
			return ConversionSource{}, nil, err
		}
		src.RootDir = abs
	default:
		cleanup()
		return ConversionSource{}, nil, ErrConversionSourceUnavailable
	}
	return src, cleanup, nil
}

func (e *ConversionEngine) probeItem(ctx context.Context, item Item) (ConversionProbe, error) {
	src, cleanup, err := e.conversionSource(ctx, item)
	if err != nil {
		return ConversionProbe{}, err
	}
	defer cleanup()
	return ProbeConversionSource(src)
}

// ---- Job creation ----------------------------------------------------------

// Start validates the selection (via Plan), checks storage and space,
// persists the job and launches it. A plan conflict rejects the job:
// existing outputs are never overwritten.
func (e *ConversionEngine) Start(ctx context.Context, packageIDs []int64, route ConversionRoute, verify bool) (ConversionJob, error) {
	return e.StartWithOptions(ctx, ConversionPlanRequest{PackageIDs: packageIDs, Route: route}, verify)
}

// StartWithOptions is Start with output sources and provider choice.
func (e *ConversionEngine) StartWithOptions(ctx context.Context, req ConversionPlanRequest, verify bool) (ConversionJob, error) {
	route := req.Route
	// Recover orphaned publish staging before planning, but never
	// while a job is publishing.
	e.mu.Lock()
	idle := e.activeID == 0
	e.mu.Unlock()
	if idle {
		e.removeStalePublish()
	}
	plan, err := e.PlanWithOptions(ctx, req)
	if err != nil {
		return ConversionJob{}, err
	}
	for _, item := range plan.Items {
		if item.Conflict != "" {
			if strings.HasPrefix(item.Conflict, "route ") || strings.HasPrefix(item.Conflict, "source output") {
				return ConversionJob{}, ErrConversionInvalid
			}
			return ConversionJob{}, ErrConversionOutputConflict
		}
	}
	settings, err := e.idx.ConversionSettings(ctx)
	if err != nil {
		return ConversionJob{}, err
	}
	if err := e.validateRunnable(ctx, route, plan.Provider, settings); err != nil {
		return ConversionJob{}, err
	}
	// Space: output must hold every result (they accumulate);
	// workspace must hold the largest concurrent working set,
	// including intermediate images. When both share one pool the
	// two requirements are summed (see checkConversionSpace).
	workspacePeaks := make([]int64, len(plan.Items))
	for n, item := range plan.Items {
		workspacePeaks[n], _ = conversionPeak(route, item.EstimatedBytes, item.EstimatedBytes)
	}
	slices.Sort(workspacePeaks)
	var workspaceNeed int64
	for n := 0; n < settings.EffectiveConcurrency() && n < len(workspacePeaks); n++ {
		workspaceNeed += workspacePeaks[len(workspacePeaks)-1-n]
	}
	if err := e.checkConversionSpace(workspaceNeed, plan.TotalEstimatedBytes); err != nil {
		return ConversionJob{}, err
	}

	// Resolve provenance before opening the transaction: the pool has
	// a single connection, so queries inside the tx would deadlock.
	type provenance struct {
		edition, kind string
	}
	provenanceByPackage := map[int64]provenance{}
	provenanceByOutput := map[int64]provenance{}
	for _, item := range plan.Items {
		if item.OutputID > 0 {
			output, err := e.outputByID(ctx, item.OutputID)
			if err != nil {
				return ConversionJob{}, err
			}
			edition := output.Edition
			if edition == "" {
				edition = output.Region
			}
			provenanceByOutput[item.OutputID] = provenance{edition, outputSourceKind(output.Format)}
			continue
		}
		catalog, _, err := e.idx.BrowsePackage(ctx, item.PackageID)
		if err != nil {
			return ConversionJob{}, err
		}
		provenanceByPackage[item.PackageID] = provenance{e.editionFor(ctx, catalog), catalog.Kind}
	}
	now := tuNowMS()
	tx, err := e.idx.db.BeginTx(ctx, nil)
	if err != nil {
		return ConversionJob{}, err
	}
	defer tx.Rollback()
	var jobID int64
	err = tx.QueryRowContext(ctx, `INSERT INTO conversion_jobs
	 (kind,route,status,verify,total,created_ms,started_ms) VALUES('conversion',?,'running',?,?,?,?) RETURNING id`,
		string(route), verify, len(plan.Items), now, now).Scan(&jobID)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint") {
			return ConversionJob{}, ErrConversionBusy
		}
		return ConversionJob{}, err
	}
	for _, item := range plan.Items {
		prov := provenanceByPackage[item.PackageID]
		if item.OutputID > 0 {
			prov = provenanceByOutput[item.OutputID]
		}
		name := item.GameName
		if name == "" {
			name = item.Name
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO conversion_job_items
		 (job_id,package_id,source_output_id,provider,stage,route,name,title_id,media_id,disc,discs,edition,source_name,source_kind,bytes_total,updated_ms)
		 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			jobID, item.PackageID, item.OutputID, plan.Provider, "preparing", string(route), name, item.TitleID, item.MediaID,
			item.Disc, item.Discs, prov.edition, item.Name, prov.kind,
			item.EstimatedBytes, now); err != nil {
			return ConversionJob{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint") {
			return ConversionJob{}, ErrConversionBusy
		}
		return ConversionJob{}, err
	}
	job, err := e.idx.conversionJob(ctx, jobID)
	if err != nil {
		return ConversionJob{}, err
	}
	e.launch(job)
	return job, nil
}

// validateRunnable checks storage and provider prerequisites.
func (e *ConversionEngine) validateRunnable(ctx context.Context, route ConversionRoute, provider string, settings ConversionSettings) error {
	if ok, _, _ := e.dirStatus(e.opts.WorkspaceDir); !ok {
		return ErrConversionWorkspaceUnavailable
	}
	if ok, _, _ := e.dirStatus(e.opts.OutputDir); !ok {
		return ErrConversionOutputUnavailable
	}
	if string(route) == "iso-download" {
		if !settings.ISOArchiveEnabled || len(settings.ISOArchiveItems) == 0 {
			return ErrConversionRouteUnavailable
		}
		if e.opts.ISOArchiveResolve == nil {
			return ErrConversionRouteUnavailable
		}
		client, err := e.opts.ISOArchiveResolve(ctx)
		if err != nil || client == nil {
			return ErrConversionRouteUnavailable
		}
		return nil
	}
	if provider == "" {
		provider, _ = normalizeProvider(route, "")
	}
	if provider == "compressatorium" {
		info, ok := convRouteInfo(route)
		if !ok {
			return ErrConversionInvalidRoute
		}
		if available, _, _ := routeAvailableNow(info, settings, provider); !available {
			return ErrConversionRouteUnavailable
		}
		if e.resolve == nil {
			return ErrConversionCompressatorium
		}
		client, err := e.resolve(ctx)
		if err != nil || client == nil {
			return ErrConversionCompressatorium
		}
		if len(settings.Compressatorium.PathMappings) == 0 {
			return ErrConversionCompressatorium
		}
	}
	return nil
}

// ---- Job control -----------------------------------------------------------

func (e *ConversionEngine) transition(ctx context.Context, id int64, to string, from ...string) error {
	placeholders := strings.Repeat("?,", len(from))
	args := []any{to, id}
	for _, s := range from {
		args = append(args, s)
	}
	res, err := e.idx.db.ExecContext(ctx,
		"UPDATE conversion_jobs SET status=? WHERE id=? AND status IN ("+
			strings.TrimSuffix(placeholders, ",")+")", args...)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint") {
			return ErrConversionBusy
		}
		return err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return nil
	}
	if _, err := e.idx.conversionJob(ctx, id); err != nil {
		return err
	}
	return ErrConversionTransition
}

func (e *ConversionEngine) launch(job ConversionJob) {
	e.mu.Lock()
	if e.closing {
		e.mu.Unlock()
		return
	}
	if e.activeID == job.ID {
		done := e.done
		e.mu.Unlock()
		go func() {
			<-done
			current, err := e.idx.conversionJob(context.Background(), job.ID)
			if err == nil && current.Status == "running" {
				e.launch(current)
			}
		}()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	e.activeID, e.cancel, e.done = job.ID, cancel, done
	e.wg.Add(1)
	e.mu.Unlock()
	go e.run(ctx, job, done)
}

func (e *ConversionEngine) stopActive(ctx context.Context, id int64) {
	e.mu.Lock()
	var done chan struct{}
	if e.activeID == id && e.cancel != nil {
		e.cancel()
		done = e.done
	}
	e.mu.Unlock()
	if done == nil {
		return
	}
	timer := time.NewTimer(60 * time.Second)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	case <-ctx.Done():
	}
}

// Pause stops in-flight items and keeps the queue paused; in-flight
// items return to pending and restart from scratch on resume.
func (e *ConversionEngine) Pause(ctx context.Context, id int64) (ConversionJob, error) {
	if err := e.transition(ctx, id, "paused", "running"); err != nil {
		return ConversionJob{}, err
	}
	e.stopActive(ctx, id)
	return e.idx.conversionJob(ctx, id)
}

// Resume continues a paused or interrupted job.
func (e *ConversionEngine) Resume(ctx context.Context, id int64) (ConversionJob, error) {
	job, err := e.idx.conversionJob(ctx, id)
	if err != nil {
		return ConversionJob{}, err
	}
	if job.Status != "paused" && job.Status != "interrupted" {
		return ConversionJob{}, ErrConversionTransition
	}
	settings, err := e.idx.ConversionSettings(ctx)
	if err != nil {
		return ConversionJob{}, err
	}
	if err := e.validateRunnable(ctx, ConversionRoute(job.Route), e.jobProvider(ctx, id), settings); err != nil {
		return ConversionJob{}, err
	}
	if err := e.transition(ctx, id, "running", "paused", "interrupted"); err != nil {
		return ConversionJob{}, err
	}
	_, _ = e.idx.db.ExecContext(ctx,
		"UPDATE conversion_jobs SET error='',finished_ms=0,started_ms=? WHERE id=?", tuNowMS(), id)
	job, err = e.idx.conversionJob(ctx, id)
	if err != nil {
		return ConversionJob{}, err
	}
	e.launch(job)
	return job, nil
}

// Cancel stops a job; in-flight and unprocessed items are skipped and
// partial workspace output is removed.
func (e *ConversionEngine) Cancel(ctx context.Context, id int64) (ConversionJob, error) {
	if err := e.transition(ctx, id, "cancelled", "running", "paused", "interrupted"); err != nil {
		return ConversionJob{}, err
	}
	e.stopActive(ctx, id)
	e.finalizeCancelled(ctx, id)
	return e.idx.conversionJob(ctx, id)
}

// RetryFailed resets failed items to pending and runs the job again.
func (e *ConversionEngine) RetryFailed(ctx context.Context, id int64) (ConversionJob, error) {
	job, err := e.idx.conversionJob(ctx, id)
	if err != nil {
		return ConversionJob{}, err
	}
	switch job.Status {
	case "completed", "failed", "cancelled", "interrupted", "paused":
	default:
		return ConversionJob{}, ErrConversionTransition
	}
	if job.Failed == 0 {
		return ConversionJob{}, ErrConversionTransition
	}
	settings, err := e.idx.ConversionSettings(ctx)
	if err != nil {
		return ConversionJob{}, err
	}
	if err := e.validateRunnable(ctx, ConversionRoute(job.Route), e.jobProvider(ctx, id), settings); err != nil {
		return ConversionJob{}, err
	}
	tx, err := e.idx.db.BeginTx(ctx, nil)
	if err != nil {
		return ConversionJob{}, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE conversion_job_items
	 SET status='pending',stage='preparing',bytes_done=0,speed_bps=0,error_kind='',error_message='',output_name='',output_size=0,output_format='',sha256='',updated_ms=?
	 WHERE job_id=? AND status='failed'`, tuNowMS(), id); err != nil {
		return ConversionJob{}, err
	}
	res, err := tx.ExecContext(ctx, `UPDATE conversion_jobs SET status='running',error='',
	 finished_ms=0,started_ms=? WHERE id=? AND status IN ('completed','failed','cancelled','interrupted','paused')`,
		tuNowMS(), id)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint") {
			return ConversionJob{}, ErrConversionBusy
		}
		return ConversionJob{}, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ConversionJob{}, ErrConversionTransition
	}
	if err := tx.Commit(); err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint") {
			return ConversionJob{}, ErrConversionBusy
		}
		return ConversionJob{}, err
	}
	job, err = e.idx.conversionJob(ctx, id)
	if err != nil {
		return ConversionJob{}, err
	}
	e.launch(job)
	return job, nil
}

func (e *ConversionEngine) finalizeCancelled(ctx context.Context, id int64) {
	_, _ = e.idx.db.ExecContext(ctx,
		"UPDATE conversion_job_items SET status='skipped',speed_bps=0,updated_ms=? WHERE job_id=? AND status IN ('pending','running')",
		tuNowMS(), id)
	_, _ = e.idx.db.ExecContext(ctx,
		"UPDATE conversion_jobs SET finished_ms=? WHERE id=? AND status='cancelled' AND finished_ms=0",
		tuNowMS(), id)
}

func (e *ConversionEngine) finishJob(ctx context.Context, id int64) {
	job, err := e.idx.conversionJob(ctx, id)
	if err != nil || job.Status != "running" || job.Queued+job.Running > 0 {
		return
	}
	status, jobError := "completed", ""
	if job.Failed > 0 && job.Completed+job.Skipped == 0 {
		status, jobError = "failed", "items_failed"
	}
	_, _ = e.idx.db.ExecContext(ctx,
		"UPDATE conversion_jobs SET status=?,error=?,finished_ms=? WHERE id=? AND status='running'",
		status, jobError, tuNowMS(), id)
}

// ---- Run loop --------------------------------------------------------------

func (e *ConversionEngine) run(ctx context.Context, job ConversionJob, done chan struct{}) {
	defer e.wg.Done()
	defer close(done)
	defer func() {
		e.mu.Lock()
		if e.activeID == job.ID && e.done == done {
			e.activeID, e.cancel, e.done = 0, nil, nil
		}
		e.mu.Unlock()
	}()
	settings, err := e.idx.ConversionSettings(ctx)
	if err != nil {
		settings = DefaultConversionSettings()
	}
	workers := settings.EffectiveConcurrency()
	var wg sync.WaitGroup
	for n := 0; n < workers; n++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				if ctx.Err() != nil {
					return
				}
				var status string
				if err := e.idx.db.QueryRowContext(ctx,
					"SELECT status FROM conversion_jobs WHERE id=?", job.ID).Scan(&status); err != nil || status != "running" {
					return
				}
				item, ok, err := e.claim(ctx, job.ID)
				if err != nil || !ok {
					return
				}
				e.processItem(ctx, job, item, settings)
			}
		}()
	}
	wg.Wait()
	current, err := e.idx.conversionJob(context.Background(), job.ID)
	if err != nil {
		return
	}
	switch current.Status {
	case "cancelled":
		e.finalizeCancelled(context.Background(), job.ID)
	case "running":
		e.finishJob(context.Background(), job.ID)
	}
}

// jobProvider returns the provider recorded on a job's items.
func (e *ConversionEngine) jobProvider(ctx context.Context, jobID int64) string {
	var provider string
	_ = e.idx.db.QueryRowContext(ctx,
		"SELECT provider FROM conversion_job_items WHERE job_id=? AND provider<>'' ORDER BY id LIMIT 1",
		jobID).Scan(&provider)
	return provider
}

// setStage persists an item's stage.
func (e *ConversionEngine) setStage(itemID int64, stage string) {
	_, _ = e.idx.db.ExecContext(context.Background(),
		"UPDATE conversion_job_items SET stage=?,updated_ms=? WHERE id=? AND status='running'",
		stage, tuNowMS(), itemID)
}

func (e *ConversionEngine) claim(ctx context.Context, jobID int64) (ConversionJobItem, bool, error) {
	var item ConversionJobItem
	item.JobID = jobID
	err := e.idx.db.QueryRowContext(ctx, `UPDATE conversion_job_items
	 SET status='running',stage='preparing',attempts=attempts+1,bytes_done=0,speed_bps=0,output_name='',output_size=0,output_format='',sha256='',updated_ms=?
	 WHERE id=(SELECT id FROM conversion_job_items
	  WHERE job_id=? AND status='pending' ORDER BY id LIMIT 1)
	 RETURNING id,package_id,source_output_id,provider,route,name,title_id,media_id,disc,discs,edition,source_name,source_kind,bytes_total,attempts,notes`,
		tuNowMS(), jobID).
		Scan(&item.ID, &item.PackageID, &item.SourceOutputID, &item.Provider, &item.Route, &item.Name, &item.TitleID, &item.MediaID,
			&item.Disc, &item.Discs, &item.Edition, &item.SourceName, &item.SourceKind,
			&item.BytesTotal, &item.Attempts, &item.Notes)
	if errors.Is(err, sql.ErrNoRows) {
		return item, false, nil
	}
	item.Status = "running"
	item.Stage = "preparing"
	return item, err == nil, err
}

// abortedItem records an item interrupted by pause/cancel/close based
// on the job's persisted status.
func (e *ConversionEngine) abortedItem(job ConversionJob, item ConversionJobItem) {
	ctx := context.Background()
	var status string
	_ = e.idx.db.QueryRowContext(ctx,
		"SELECT status FROM conversion_jobs WHERE id=?", job.ID).Scan(&status)
	itemStatus := "pending"
	if status == "cancelled" {
		itemStatus = "skipped"
	}
	_, _ = e.idx.db.ExecContext(ctx,
		"UPDATE conversion_job_items SET status=?,stage='preparing',bytes_done=0,speed_bps=0,updated_ms=? WHERE id=?",
		itemStatus, tuNowMS(), item.ID)
}

func (e *ConversionEngine) failItem(item ConversionJobItem, kind string) {
	_, _ = e.idx.db.ExecContext(context.Background(), `UPDATE conversion_job_items
	 SET status='failed',error_kind=?,error_message=?,speed_bps=0,updated_ms=? WHERE id=?`,
		kind, ConversionErrorMessage(kind), tuNowMS(), item.ID)
}

// progressReporter persists throttled progress/speed for one item.
type progressReporter struct {
	engine *ConversionEngine
	itemID int64
	mu     sync.Mutex
	last   time.Time
	lastAt int64
	speed  int64
}

func (p *progressReporter) report(done, total int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if !p.last.IsZero() && now.Sub(p.last) < 500*time.Millisecond && done < total {
		return
	}
	if !p.last.IsZero() && done > p.lastAt {
		elapsed := now.Sub(p.last).Seconds()
		if elapsed > 0 {
			instant := int64(float64(done-p.lastAt) / elapsed)
			if p.speed == 0 {
				p.speed = instant
			} else {
				p.speed = (p.speed + instant) / 2
			}
		}
	}
	p.last, p.lastAt = now, done
	if total > 0 && done > total*95/100 {
		done = total * 95 / 100
	}
	_, _ = p.engine.idx.db.ExecContext(context.Background(),
		"UPDATE conversion_job_items SET bytes_done=?,bytes_total=?,speed_bps=?,updated_ms=? WHERE id=? AND status='running'",
		done, total, p.speed, tuNowMS(), p.itemID)
}

// processItem converts one claimed item and moves the result into the
// output area, recording the inventory entry. Stages are persisted:
// preparing -> validating -> converting -> verifying -> publishing ->
// completed.
func (e *ConversionEngine) processItem(ctx context.Context, job ConversionJob, item ConversionJobItem, settings ConversionSettings) {
	if job.Kind == "iso-download" || item.Route == "iso-download" {
		e.processISODownloadItem(ctx, job, item, settings)
		return
	}
	route := ConversionRoute(item.Route)
	provider := item.Provider
	if provider == "" {
		provider, _ = normalizeProvider(route, "")
	}
	e.setStage(item.ID, "preparing")
	var catalog Item
	var parentOutput *ConversionOutput
	var sourceSize int64
	if item.SourceOutputID > 0 {
		output, err := e.outputByID(ctx, item.SourceOutputID)
		if err != nil || output.State != "present" {
			if ctx.Err() != nil {
				e.abortedItem(job, item)
				return
			}
			e.failItem(item, "source_unavailable")
			return
		}
		parentOutput = &output
		sourceSize = output.Size
	} else {
		var missing bool
		var err error
		catalog, missing, err = e.idx.BrowsePackage(ctx, item.PackageID)
		if err != nil || missing {
			if ctx.Err() != nil {
				e.abortedItem(job, item)
				return
			}
			e.failItem(item, "source_unavailable")
			return
		}
		sourceSize = catalog.Size
	}
	workspacePeak, outputPeak := conversionPeak(route, item.BytesTotal, sourceSize)
	if err := e.checkConversionSpace(workspacePeak, outputPeak); err != nil {
		e.failItem(item, spaceErrorKind(err, "workspace_unavailable"))
		return
	}
	workRoot, err := ensureSafeSubdir(e.opts.WorkspaceDir, "conversion",
		fmt.Sprintf("job-%d-item-%d", job.ID, item.ID))
	if err != nil {
		e.failItem(item, "workspace_unavailable")
		return
	}
	defer os.RemoveAll(workRoot)
	if entries, err := os.ReadDir(workRoot); err == nil {
		for _, entry := range entries {
			_ = os.RemoveAll(filepath.Join(workRoot, entry.Name()))
		}
	}

	reporter := &progressReporter{engine: e, itemID: item.ID}
	e.setStage(item.ID, "validating")
	var result ConversionResult
	if provider == "compressatorium" {
		var source externalSource
		if parentOutput != nil {
			_, probe, err := e.outputConversionSource(ctx, *parentOutput)
			if err != nil {
				e.failItem(item, conversionErrorKind(err))
				return
			}
			abs, _ := e.outputAbs(parentOutput.Name)
			source = externalSource{probe: probe, stage: func(ctx context.Context, dest string, progress func(done, total int64)) error {
				_, _, err := copyFileExclusive(ctx, abs, dest, parentOutput.Size)
				if progress != nil && parentOutput.Size > 0 {
					progress(parentOutput.Size/2, parentOutput.Size)
				}
				return err
			}}
		} else {
			probe, err := e.probeItem(ctx, catalog)
			if err != nil {
				e.failItem(item, conversionErrorKind(err))
				return
			}
			source = externalSource{probe: probe, stage: func(ctx context.Context, dest string, progress func(done, total int64)) error {
				return e.stageSourceISO(ctx, catalog, dest, progress)
			}}
		}
		e.setStage(item.ID, "converting")
		result, err = e.convertViaCompressatorium(ctx, job, item, route, source, workRoot, settings, reporter.report)
	} else {
		var src ConversionSource
		var cleanup func()
		if parentOutput != nil {
			src, _, err = e.outputConversionSource(ctx, *parentOutput)
			cleanup = func() {}
		} else {
			src, cleanup, err = e.conversionSource(ctx, catalog)
			if err == nil {
				// Validate the intermediate/source identity first.
				if _, probeErr := ProbeConversionSource(src); probeErr != nil {
					err = probeErr
				}
			}
		}
		if err == nil {
			e.setStage(item.ID, "converting")
			result, err = Convert(ctx, src, route, workRoot, reporter.report)
		}
		if cleanup != nil {
			cleanup()
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			e.abortedItem(job, item)
			return
		}
		e.failItem(item, conversionErrorKind(err))
		return
	}
	if ctx.Err() != nil {
		e.abortedItem(job, item)
		return
	}
	// Human-readable naming: rename the top-level workspace result
	// before publish (GOD layout is never renamed). Collision with
	// an existing output fails closed at publish/plan time.
	if settings.HumanReadableNames && result.Format != FormatGOD {
		desired := outputNameFor(settings, route, item.Name, result.TitleID, result.MediaID, result.Disc, result.Discs)
		top := strings.Split(result.OutputPath, "/")[0]
		if desired != "" && desired != top && !strings.Contains(desired, "/") {
			if err := os.Rename(filepath.Join(workRoot, top), filepath.Join(workRoot, desired)); err == nil {
				result.OutputPath = desired
				result.Paths = []string{desired}
			}
		}
	}
	e.setStage(item.ID, "verifying")
	verified := false
	if job.Verify || settings.AutoVerify {
		if result.Format != FormatZAR {
			v, verr := VerifyConversionOutput(
				filepath.Join(workRoot, filepath.FromSlash(result.OutputPath)), result.Format)
			if verr != nil || !v.Valid || v.TitleID != result.TitleID || v.MediaID != result.MediaID {
				e.failItem(item, string(ConvErrOutputInvalid))
				return
			}
		}
		verified = result.Format != FormatZAR
	}
	e.setStage(item.ID, "publishing")
	intentName := publishIntentName(result)
	_, _ = e.idx.db.ExecContext(context.Background(), `UPDATE conversion_job_items
	 SET title_id=?,media_id=?,disc=?,discs=?,output_name=?,output_size=?,
	 output_format=?,sha256=?,updated_ms=? WHERE id=?`,
		result.TitleID, result.MediaID, result.Disc, result.Discs, intentName,
		result.SizeBytes, string(result.Format), result.SHA256, tuNowMS(), item.ID)
	outputName, err := e.publishOutput(workRoot, result)
	if err != nil {
		_, _ = e.idx.db.ExecContext(context.Background(), `UPDATE conversion_job_items
		 SET output_name='',output_size=0,output_format='',sha256='',updated_ms=? WHERE id=?`,
			tuNowMS(), item.ID)
		if ctx.Err() != nil {
			e.abortedItem(job, item)
			return
		}
		e.failItem(item, conversionErrorKind(err))
		return
	}
	gameName := e.gameNameFor(ctx, result.TitleID, item.Name)
	edition, region, srcFormat := item.Edition, e.regionFor(ctx, result.TitleID, item.SourceName), ""
	var parentID int64
	if parentOutput != nil {
		parentID = parentOutput.ID
		srcFormat = parentOutput.Format
		if parentOutput.Edition != "" {
			edition = parentOutput.Edition
		}
		if parentOutput.Region != "" {
			region = parentOutput.Region
		}
		if parentOutput.GameName != "" {
			gameName = parentOutput.GameName
		}
	} else if catalog.Kind != "" {
		srcFormat = sourceFormat(catalog.Kind)
	}
	output, err := e.recordOutput(ctx, ConversionOutput{
		Name: outputName, Format: string(result.Format), Route: string(route),
		TitleID: result.TitleID, MediaID: result.MediaID,
		Disc: result.Disc, Discs: result.Discs, Size: result.SizeBytes,
		SHA256: result.SHA256, SourcePackageID: item.PackageID,
		SourceName: item.SourceName, Verified: verified,
		GameName: gameName, Edition: edition, Region: region,
		ParentOutputID: parentID, SourceFormat: srcFormat,
	})
	if err != nil {
		e.failItem(item, string(ConvErrIO))
		return
	}
	_ = output
	history := e.routeHistory(ctx, parentID, string(route))
	notes := sanitizeConversionText(strings.Join(result.Notes, " ")+
		fmt.Sprintf(" Provider: %s. Route history: %s.", provider, history), 512)
	_, _ = e.idx.db.ExecContext(context.Background(), `UPDATE conversion_job_items
	 SET status='completed',stage='completed',title_id=?,media_id=?,disc=?,discs=?,bytes_done=bytes_total,
	 speed_bps=0,output_name=?,output_size=?,output_format=?,sha256=?,error_kind='',
	 error_message='',notes=?,updated_ms=? WHERE id=?`,
		result.TitleID, result.MediaID, result.Disc, result.Discs, outputName,
		result.SizeBytes, string(result.Format), result.SHA256, notes, tuNowMS(), item.ID)
}

func spaceErrorKind(err error, unavailableKind string) string {
	if errors.Is(err, ErrConversionInsufficientSpace) {
		return "insufficient_space"
	}
	return unavailableKind
}

// conversionErrorKind maps an error to a stable stored kind without
// leaking paths or provider detail.
func conversionErrorKind(err error) string {
	var ce *ConversionError
	if errors.As(err, &ce) {
		return string(ce.Kind)
	}
	var be *BatchError
	if errors.As(err, &be) && be.Kind != "" {
		return be.Kind
	}
	switch {
	case errors.Is(err, ErrConversionInsufficientSpace):
		return "insufficient_space"
	case errors.Is(err, ErrConversionWorkspaceUnavailable):
		return "workspace_unavailable"
	case errors.Is(err, ErrConversionOutputUnavailable):
		return "output_unavailable"
	case errors.Is(err, ErrConversionSourceUnavailable), errors.Is(err, ErrUnavailable):
		return "source_unavailable"
	case errors.Is(err, ErrMountChanged), errors.Is(err, ErrSourceChanged):
		return "source_changed"
	case errors.Is(err, ErrConversionOutputConflict):
		return "output_conflict"
	case errors.Is(err, ErrConversionCompressatorium):
		return "compressatorium_unavailable"
	case errors.Is(err, context.Canceled):
		return string(ConvErrCancelled)
	default:
		return string(ConvErrIO)
	}
}

// ErrConversionOutputConflict is returned when a plan or publish step
// would overwrite an existing output.
var ErrConversionOutputConflict = errors.New("library: output already exists")

// ---- Publishing outputs ----------------------------------------------------

// publishStagingPrefix marks destination-side staging directories.
// They live in the destination parent (same filesystem as the final
// output) and are removed by recovery when orphaned; a staging
// directory is never a completed conversion.
const publishStagingPrefix = ".godsend-publish-"

// publishIntentName is the deterministic final output path relative
// to the output root for a result, recorded before publication.
func publishIntentName(result ConversionResult) string {
	if result.Format == FormatGOD {
		return result.OutputPath
	}
	return strings.Split(result.OutputPath, "/")[0]
}

// publishOutput publishes a conversion result into the output area
// atomically and fail-closed:
//
//   - The result is first moved/copied into a staging directory in
//     the destination parent, on the destination filesystem, and
//     fsynced there. An interruption leaves only that staging
//     directory, which recovery removes; a partial tree never
//     appears under the final name.
//   - The staged payload is then renamed into place with
//     renameNoReplace. An existing file or directory with the final
//     name is a typed conflict: outputs are never merged into,
//     suffixed around, or replaced over an existing output.
//   - GOD packages publish the .data directory first and the header
//     last; the header is the commit marker. A marker file claimed
//     with O_EXCL lets recovery distinguish our orphaned .data from
//     a user's and roll it back.
//
// Returns the primary output path relative to the output root.
func (e *ConversionEngine) publishOutput(workRoot string, result ConversionResult) (string, error) {
	if ok, _, _ := e.dirStatus(e.opts.OutputDir); !ok {
		return "", ErrConversionOutputUnavailable
	}
	primary := result.OutputPath
	if primary == "" || !fs.ValidPath(primary) {
		return "", convErr(ConvErrOutputInvalid, "conversion produced no output path")
	}
	if result.Format == FormatGOD {
		return e.publishGOD(workRoot, primary)
	}
	top := strings.Split(primary, "/")[0]
	src := filepath.Join(workRoot, top)
	info, err := os.Lstat(src)
	if err != nil || info.Mode()&os.ModeSymlink != 0 {
		return "", convErr(ConvErrOutputInvalid, "conversion output is missing")
	}
	dest := filepath.Join(e.opts.OutputDir, top)
	if _, err := os.Lstat(dest); err == nil {
		return "", ErrConversionOutputConflict
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", convWrap(ConvErrIO, err, "stat output destination")
	}
	staging, err := os.MkdirTemp(e.opts.OutputDir, publishStagingPrefix)
	if err != nil {
		return "", convWrap(ConvErrIO, err, "create publish staging")
	}
	defer os.RemoveAll(staging)
	if err := moveTree(src, filepath.Join(staging, top)); err != nil {
		return "", err
	}
	if err := syncTree(filepath.Join(staging, top)); err != nil {
		return "", err
	}
	syncDir(staging)
	if e.publishFault != nil {
		if err := e.publishFault("staged"); err != nil {
			return "", err
		}
	}
	if err := renameNoReplace(filepath.Join(staging, top), dest); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return "", ErrConversionOutputConflict
		}
		return "", convWrap(ConvErrIO, err, "publish conversion output")
	}
	syncDir(e.opts.OutputDir)
	return top, nil
}

func (e *ConversionEngine) publishGOD(workRoot, headerRel string) (string, error) {
	parts := strings.Split(headerRel, "/")
	if len(parts) != 3 {
		return "", convErr(ConvErrOutputInvalid, "unexpected GOD output layout")
	}
	srcHeader := filepath.Join(workRoot, filepath.FromSlash(headerRel))
	srcData := srcHeader + ".data"
	for _, p := range []string{srcHeader, srcData} {
		info, err := os.Lstat(p)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return "", convErr(ConvErrOutputInvalid, "GOD output is incomplete")
		}
	}
	destDir, err := ensureSafeSubdir(e.opts.OutputDir, parts[0], parts[1])
	if err != nil {
		return "", ErrConversionOutputUnavailable
	}
	name := parts[2]
	destHeader := filepath.Join(destDir, name)
	destData := destHeader + ".data"
	for _, dest := range []string{destHeader, destData} {
		if _, err := os.Lstat(dest); err == nil {
			return "", ErrConversionOutputConflict
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", convWrap(ConvErrIO, err, "stat output destination")
		}
	}
	// Claim the publish with an exclusive marker so recovery can
	// tell our partial pair from a user's files, and a concurrent
	// publish of the same name fails closed.
	markerPath := filepath.Join(destDir, publishStagingPrefix+name+".marker")
	marker, err := os.OpenFile(markerPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return "", ErrConversionOutputConflict
		}
		return "", convWrap(ConvErrIO, err, "claim GOD publish")
	}
	_ = marker.Sync()
	_ = marker.Close()
	syncDir(destDir)
	committed := false
	defer func() {
		if committed {
			_ = os.Remove(markerPath)
			syncDir(destDir)
		}
	}()
	staging, err := os.MkdirTemp(destDir, publishStagingPrefix)
	if err != nil {
		_ = os.Remove(markerPath)
		return "", convWrap(ConvErrIO, err, "create publish staging")
	}
	defer os.RemoveAll(staging)
	if err := moveTree(srcData, filepath.Join(staging, name+".data")); err != nil {
		_ = os.Remove(markerPath)
		return "", err
	}
	if err := moveTree(srcHeader, filepath.Join(staging, name)); err != nil {
		_ = os.Remove(markerPath)
		return "", err
	}
	if err := syncTree(staging); err != nil {
		_ = os.Remove(markerPath)
		return "", err
	}
	syncDir(staging)
	if e.publishFault != nil {
		if err := e.publishFault("staged"); err != nil {
			_ = os.Remove(markerPath)
			return "", err
		}
	}
	// Data first, header last: the header rename is the commit
	// point. Before it, only an orphan .data can exist, and the
	// marker identifies it as ours for rollback/recovery.
	if err := renameNoReplace(filepath.Join(staging, name+".data"), destData); err != nil {
		_ = os.Remove(markerPath)
		if errors.Is(err, fs.ErrExist) {
			return "", ErrConversionOutputConflict
		}
		return "", convWrap(ConvErrIO, err, "publish GOD data")
	}
	syncDir(destDir)
	if e.publishFault != nil {
		if err := e.publishFault("god-data-renamed"); err != nil {
			e.rollbackGODData(destData, markerPath)
			return "", err
		}
	}
	if err := renameNoReplace(filepath.Join(staging, name), destHeader); err != nil {
		e.rollbackGODData(destData, markerPath)
		if errors.Is(err, fs.ErrExist) {
			return "", ErrConversionOutputConflict
		}
		return "", convWrap(ConvErrIO, err, "publish GOD header")
	}
	committed = true
	syncDir(destDir)
	return headerRel, nil
}

// rollbackGODData removes a .data directory we just published when
// the header commit failed. If removal fails the marker stays, so
// startup recovery can finish the rollback.
func (e *ConversionEngine) rollbackGODData(destData, markerPath string) {
	if err := os.RemoveAll(destData); err == nil {
		_ = os.Remove(markerPath)
		syncDir(filepath.Dir(destData))
	}
}

// syncTree fsyncs every regular file and directory in a staged tree
// so the rename that publishes it is durable.
func syncTree(root string) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			return convErr(ConvErrOutputInvalid, "refusing to publish a symlink")
		}
		if d.IsDir() {
			syncDir(p)
			return nil
		}
		if !d.Type().IsRegular() {
			return convErr(ConvErrOutputInvalid, "refusing to publish a special file")
		}
		f, err := os.Open(p)
		if err != nil {
			return convWrap(ConvErrIO, err, "open staged output")
		}
		syncErr := f.Sync()
		_ = f.Close()
		if syncErr != nil {
			return convWrap(ConvErrIO, syncErr, "sync staged output")
		}
		return nil
	})
}

// removeStalePublish recovers destination-side publish staging left
// by an interrupted process: staging directories are deleted, and a
// GOD marker whose header never landed rolls back its orphan .data.
// A marker beside a landed header is simply cleared. Only plain
// entries with our naming scheme are touched; symlinks are never
// followed and user files without our marker are never removed.
func (e *ConversionEngine) removeStalePublish() {
	if ok, _, _ := e.dirStatus(e.opts.OutputDir); !ok {
		return
	}
	cleanDir := func(dir string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, entry := range entries {
			name := entry.Name()
			if !strings.HasPrefix(name, publishStagingPrefix) ||
				entry.Type()&os.ModeSymlink != 0 {
				continue
			}
			full := filepath.Join(dir, name)
			if entry.IsDir() {
				_ = os.RemoveAll(full)
				continue
			}
			if !strings.HasSuffix(name, ".marker") {
				continue
			}
			godName := strings.TrimSuffix(strings.TrimPrefix(name, publishStagingPrefix), ".marker")
			if godName == "" || strings.ContainsAny(godName, "/\\\x00") {
				continue
			}
			header := filepath.Join(dir, godName)
			if _, err := os.Lstat(header); errors.Is(err, fs.ErrNotExist) {
				// Header never committed: roll back our .data.
				_ = os.RemoveAll(header + ".data")
			}
			_ = os.Remove(full)
		}
		syncDir(dir)
	}
	cleanDir(e.opts.OutputDir)
	// GOD outputs live two levels down: <title>/<type>/.
	titles, err := os.ReadDir(e.opts.OutputDir)
	if err != nil {
		return
	}
	for _, title := range titles {
		if !title.IsDir() || title.Type()&os.ModeSymlink != 0 ||
			strings.HasPrefix(title.Name(), publishStagingPrefix) {
			continue
		}
		types, err := os.ReadDir(filepath.Join(e.opts.OutputDir, title.Name()))
		if err != nil {
			continue
		}
		for _, typ := range types {
			if typ.IsDir() && typ.Type()&os.ModeSymlink == 0 {
				cleanDir(filepath.Join(e.opts.OutputDir, title.Name(), typ.Name()))
			}
		}
	}
}

// reconcilePublished resolves publish intents a previous process
// recorded but may not have finished recording in the inventory: a
// complete output on disk gets its inventory entry and completes
// the item; a missing output clears the intent so a retry starts
// clean. Partial GOD pairs were already rolled back by
// removeStalePublish, so existence here means the commit rename
// landed.
func (e *ConversionEngine) reconcilePublished(ctx context.Context) {
	rows, err := e.idx.db.QueryContext(ctx, `SELECT i.id,i.job_id,i.package_id,i.source_output_id,i.route,
	 i.name,i.title_id,i.media_id,i.disc,i.discs,i.source_name,i.output_name,
	 i.output_size,i.output_format,i.sha256,j.verify
	 FROM conversion_job_items i JOIN conversion_jobs j ON j.id=i.job_id
	 WHERE i.output_name<>'' AND i.status IN ('pending','failed')`)
	if err != nil {
		return
	}
	type intent struct {
		itemID, jobID, packageID, sourceOutputID int64
		route, name, titleID                     string
		mediaID, sourceName                      string
		disc, discs                              int
		outputName, outputFormat                 string
		outputSize                               int64
		sha256                                   string
		verify                                   bool
	}
	var intents []intent
	for rows.Next() {
		var in intent
		if err := rows.Scan(&in.itemID, &in.jobID, &in.packageID, &in.sourceOutputID, &in.route, &in.name,
			&in.titleID, &in.mediaID, &in.disc, &in.discs, &in.sourceName,
			&in.outputName, &in.outputSize, &in.outputFormat, &in.sha256, &in.verify); err == nil {
			intents = append(intents, in)
		}
	}
	rows.Close()
	for _, in := range intents {
		complete := false
		if ok, _, _ := e.dirStatus(e.opts.OutputDir); ok && fs.ValidPath(in.outputName) {
			full := filepath.Join(e.opts.OutputDir, filepath.FromSlash(in.outputName))
			if info, err := os.Lstat(full); err == nil && info.Mode()&os.ModeSymlink == 0 {
				complete = true
				if in.outputFormat == string(FormatGOD) {
					dataInfo, err := os.Lstat(full + ".data")
					complete = err == nil && dataInfo.IsDir() &&
						dataInfo.Mode()&os.ModeSymlink == 0
				}
			}
		}
		if !complete {
			_, _ = e.idx.db.ExecContext(ctx, `UPDATE conversion_job_items
			 SET output_name='',output_size=0,output_format='',sha256='',updated_ms=?
			 WHERE id=?`, tuNowMS(), in.itemID)
			continue
		}
		var existing int
		_ = e.idx.db.QueryRowContext(ctx,
			"SELECT count(*) FROM conversion_outputs WHERE name=?", in.outputName).Scan(&existing)
		if existing == 0 {
			_, _ = e.recordOutput(ctx, ConversionOutput{
				Name: in.outputName, Format: in.outputFormat, Route: in.route,
				TitleID: in.titleID, MediaID: in.mediaID, Disc: in.disc,
				Discs: in.discs, Size: in.outputSize, SHA256: in.sha256,
				SourcePackageID: in.packageID, SourceName: in.sourceName,
				Verified: in.verify && in.outputFormat != string(FormatZAR),
				GameName: in.name, ParentOutputID: in.sourceOutputID,
			})
		}
		_, _ = e.idx.db.ExecContext(ctx, `UPDATE conversion_job_items
		 SET status='completed',stage='completed',bytes_done=bytes_total,speed_bps=0,error_kind='',
		 error_message='',updated_ms=? WHERE id=?`, tuNowMS(), in.itemID)
	}
}

// uniqueOutputName picks a collision-free name for original-ISO
// imports only, where suffixing is the documented behavior.
// Conversion outputs never use it: they fail closed on collision.
func uniqueOutputName(dir, name string, isDir bool) string {
	if _, err := os.Lstat(filepath.Join(dir, name)); errors.Is(err, fs.ErrNotExist) {
		return name
	}
	stem, ext := name, ""
	if !isDir {
		if idx := strings.Index(name, "."); idx > 0 {
			stem, ext = name[:idx], name[idx:]
		}
	}
	for n := 2; n <= 100; n++ {
		candidate := fmt.Sprintf("%s-%d%s", stem, n, ext)
		if _, err := os.Lstat(filepath.Join(dir, candidate)); errors.Is(err, fs.ErrNotExist) {
			return candidate
		}
	}
	return name
}

// moveTree moves a file or directory tree without overwriting:
// same-filesystem entries are hard-linked into place (link fails if
// the destination exists) and cross-device files are copied to a temp
// file in the destination directory, fsynced, then linked into place.
func moveTree(src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return convWrap(ConvErrIO, err, "stat conversion output")
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return convErr(ConvErrOutputInvalid, "refusing to publish a symlink")
	}
	if info.IsDir() {
		// Exclusive creation: merging into an existing directory
		// would mix two outputs and hide partial publication.
		if err := os.Mkdir(dst, 0755); err != nil {
			if errors.Is(err, fs.ErrExist) {
				return ErrConversionOutputConflict
			}
			return convWrap(ConvErrIO, err, "create staged output directory")
		}
		entries, err := os.ReadDir(src)
		if err != nil {
			return convWrap(ConvErrIO, err, "read conversion output")
		}
		for _, entry := range entries {
			if err := moveTree(filepath.Join(src, entry.Name()), filepath.Join(dst, entry.Name())); err != nil {
				return err
			}
		}
		syncDir(dst)
		return os.Remove(src)
	}
	if !info.Mode().IsRegular() {
		return convErr(ConvErrOutputInvalid, "refusing to publish a special file")
	}
	if err := os.Link(src, dst); err == nil {
		return os.Remove(src)
	} else if errors.Is(err, fs.ErrExist) {
		return ErrConversionOutputConflict
	}
	// Cross-device (or link unsupported): copy via a temp file in the
	// destination directory so publication stays atomic and exclusive.
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".publish-*")
	if err != nil {
		return convWrap(ConvErrIO, err, "create publish temp file")
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	in, err := os.Open(src)
	if err != nil {
		tmp.Close()
		return convWrap(ConvErrIO, err, "open conversion output")
	}
	_, copyErr := io.Copy(tmp, in)
	in.Close()
	if copyErr == nil {
		copyErr = tmp.Sync()
	}
	if err := tmp.Close(); copyErr == nil {
		copyErr = err
	}
	if copyErr != nil {
		return convWrap(ConvErrIO, copyErr, "copy conversion output")
	}
	if err := os.Link(tmpPath, dst); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return ErrConversionOutputConflict
		}
		// Filesystem without hard links: rename only after confirming
		// the destination is still absent.
		if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
			return ErrConversionOutputConflict
		}
		if err := os.Rename(tmpPath, dst); err != nil {
			return convWrap(ConvErrIO, err, "publish conversion output")
		}
	}
	syncDir(filepath.Dir(dst))
	return os.Remove(src)
}

// hashFileSHA256 streams a file's SHA-256 and size.
func hashFileSHA256(filePath string) (string, int64, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	size, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), size, nil
}

// ---- Original ISO import ---------------------------------------------------

func (e *ConversionEngine) importsDir() (string, bool) {
	if ok, _, _ := e.dirStatus(e.opts.DownloadsDir); !ok {
		return "", false
	}
	dir := filepath.Join(e.opts.DownloadsDir, "imports")
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return dir, true
	}
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", false
	}
	return dir, true
}

// Imports lists operator-placed ISOs in /downloads/imports with probed
// identity and catalog match. Probing is bounded and error-tolerant.
func (e *ConversionEngine) Imports(ctx context.Context) ([]ConversionImport, bool, error) {
	dir, available := e.importsDir()
	if !available {
		return []ConversionImport{}, false, nil
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return []ConversionImport{}, true, nil
	}
	if err != nil {
		return []ConversionImport{}, false, nil
	}
	titles := map[string]bool{}
	if sources, err := e.Sources(ctx, "", ""); err == nil {
		for _, source := range sources {
			if source.TitleID != "" {
				titles[source.TitleID] = true
			}
		}
	}
	out := []ConversionImport{}
	for _, entry := range entries {
		if len(out) >= 100 {
			break
		}
		if entry.Type()&os.ModeSymlink != 0 || !entry.Type().IsRegular() ||
			!strings.EqualFold(filepath.Ext(entry.Name()), ".iso") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		imp := ConversionImport{Name: entry.Name(), Size: info.Size(), DetectedFormat: "unknown"}
		if probe, err := probeISOFile(filepath.Join(dir, entry.Name())); err == nil {
			imp.DetectedFormat = string(FormatISOOriginal)
			imp.TitleID, imp.MediaID, imp.Disc = probe.TitleID, probe.MediaID, probe.Disc
			imp.Matched = titles[probe.TitleID]
		}
		out = append(out, imp)
	}
	slices.SortFunc(out, func(a, b ConversionImport) int {
		return strings.Compare(a.Name, b.Name)
	})
	return out, true, nil
}

func probeISOFile(filePath string) (ConversionProbe, error) {
	return ProbeConversionSource(ConversionSource{
		Kind: "iso",
		Open: func() (*os.File, error) { return os.Open(filePath) },
	})
}

// Import copies one imports-folder ISO into /output/originals with a
// hash and inventory record (format iso-original, kept distinct from
// reconstructed images). The source file is left in place and existing
// outputs are never overwritten.
func (e *ConversionEngine) Import(ctx context.Context, name string) (ConversionOutput, error) {
	if name == "" || len(name) > 255 || name != filepath.Base(name) ||
		strings.ContainsAny(name, "/\\\x00") || name == "." || name == ".." ||
		!strings.EqualFold(filepath.Ext(name), ".iso") {
		return ConversionOutput{}, ErrConversionInvalidImport
	}
	dir, available := e.importsDir()
	if !available {
		return ConversionOutput{}, ErrConversionDownloadsUnavailable
	}
	source := filepath.Join(dir, name)
	info, err := os.Lstat(source)
	if errors.Is(err, fs.ErrNotExist) {
		return ConversionOutput{}, sql.ErrNoRows
	}
	if err != nil || !info.Mode().IsRegular() {
		return ConversionOutput{}, ErrConversionInvalidImport
	}
	probe, err := probeISOFile(source)
	if err != nil {
		return ConversionOutput{}, ErrConversionInvalidImport
	}
	if err := e.checkSpace(e.opts.OutputDir, info.Size(), ErrConversionOutputUnavailable); err != nil {
		return ConversionOutput{}, err
	}
	originals, err := ensureSafeSubdir(e.opts.OutputDir, "originals")
	if err != nil {
		return ConversionOutput{}, ErrConversionOutputUnavailable
	}
	finalName := uniqueOutputName(originals, sanitizeImportName(name), false)
	dest := filepath.Join(originals, finalName)
	sha, size, err := copyFileExclusive(ctx, source, dest, info.Size())
	if err != nil {
		return ConversionOutput{}, err
	}
	return e.recordOutput(ctx, ConversionOutput{
		Name: "originals/" + finalName, Format: string(FormatISOOriginal),
		Route: "import", TitleID: probe.TitleID, MediaID: probe.MediaID,
		Disc: probe.Disc, Discs: probe.Discs, Size: size, SHA256: sha,
		SourceName: name, Verified: true,
		GameName: e.gameNameFor(ctx, probe.TitleID, name),
		Region:   e.regionFor(ctx, probe.TitleID, name),
	})
}

func sanitizeImportName(name string) string {
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			r == '.' || r == '_' || r == '-' || r == ' ':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	out := strings.Trim(b.String(), ". ")
	if out == "" {
		out = "original.iso"
	}
	return out
}

// copyFileExclusive copies source to dest (which must not exist) via a
// temp file in the destination directory, hashing as it goes.
func copyFileExclusive(ctx context.Context, source, dest string, size int64) (string, int64, error) {
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".import-*")
	if err != nil {
		return "", 0, ErrConversionOutputUnavailable
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	in, err := os.Open(source)
	if err != nil {
		tmp.Close()
		return "", 0, ErrConversionInvalidImport
	}
	h := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(tmp, h), &ctxReader{ctx: ctx, r: in})
	in.Close()
	if copyErr == nil && written != size {
		copyErr = ErrConversionInvalidImport
	}
	if copyErr == nil {
		copyErr = tmp.Sync()
	}
	if err := tmp.Close(); copyErr == nil {
		copyErr = err
	}
	if copyErr != nil {
		return "", 0, copyErr
	}
	if err := os.Link(tmpPath, dest); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return "", 0, ErrConversionOutputConflict
		}
		if _, err := os.Lstat(dest); !errors.Is(err, fs.ErrNotExist) {
			return "", 0, ErrConversionOutputConflict
		}
		if err := os.Rename(tmpPath, dest); err != nil {
			return "", 0, ErrConversionOutputUnavailable
		}
	}
	syncDir(filepath.Dir(dest))
	return fmt.Sprintf("%x", h.Sum(nil)), written, nil
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

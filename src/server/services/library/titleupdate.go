package library

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// Phase 5B Title Update Manager (schema 6).
//
// The manager discovers title updates through opt-in providers, stages
// explicitly requested downloads under a separate /downloads area and
// validates package headers. It never installs or activates an update,
// never writes to the read-only library or a console, and never modifies
// packages, signatures or licensing. Compatibility is computed on read
// against catalog base packages; it is advisory evidence for the
// operator's download decision, never approval to install.
//
// The library does not import the metadata providers: the server adapts
// them to TitleUpdateProvider and classifies errors into BatchError
// kinds, exactly like the batch engine. Provider refs are opaque IDs;
// URLs and credentials are never persisted or returned.

var (
	ErrTUBusy                 = errors.New("library: a title update job is already active")
	ErrTUInvalid              = errors.New("library: invalid title update request")
	ErrTUTransition           = errors.New("library: title update job cannot do that now")
	ErrTUTitle                = errors.New("library: title is not in the visible catalog")
	ErrTUProviderDisabled     = errors.New("library: no title update provider is enabled")
	ErrTUDownloadsUnavailable = errors.New("library: downloads area unavailable")
	ErrTUInsufficientSpace    = errors.New("library: insufficient space in downloads area")
	ErrTUIncompatible         = errors.New("library: title update is incompatible")
	ErrTUConfirmation         = errors.New("library: batch download requires confirmation")
	ErrTUPlanChanged          = errors.New("library: title update download plan changed")
	ErrTUNothingToDownload    = errors.New("library: no title updates to download")
)

// TitleUpdateCandidate is one provider discovery. Zero/empty fields are
// unknown before download (Internet Archive candidates in particular).
type TitleUpdateCandidate struct {
	Provider    string
	Ref         string // opaque provider identifier, never a URL
	TitleID     string
	MediaID     string
	BaseVersion uint32
	TUNumber    uint32
	RawVersion  uint32
	Name        string
	Size        int64
	ContentID   string
	Filename    string
	SourceHost  string
}

// TitleUpdateFetchResult describes a streamed package download.
type TitleUpdateFetchResult struct {
	Filename    string // Content-Disposition filename, unsanitized
	ContentType string
	SourceHost  string
	Bytes       int64
	SHA256      string
}

// TitleUpdateProvider is the narrow provider surface the engine needs.
type TitleUpdateProvider interface {
	Name() string
	ListTitleUpdates(ctx context.Context, titleID string) ([]TitleUpdateCandidate, error)
	FetchTitleUpdate(ctx context.Context, cand TitleUpdateCandidate, maxBytes int64, w io.Writer, progress func(done, total int64)) (TitleUpdateFetchResult, error)
}

// ---- Settings (app_settings) ----------------------------------------------

const (
	settingTUXboxUnity = "title_updates_xboxunity_enabled"
	settingTUArchive   = "title_updates_internet_archive_enabled"
	settingTUItems     = "title_updates_archive_items"
	settingTUAuto      = "title_updates_auto_download_compatible"
)

// ArchiveItemIDPattern is the allowlist identifier shape shared with the
// Internet Archive provider.
var ArchiveItemIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// TitleUpdateSettings are the persisted opt-ins. Both providers default
// off; XboxUnity additionally requires the xboxunity metadata provider
// to be enabled, and Internet Archive requires a non-empty allowlist.
type TitleUpdateSettings struct {
	XboxUnityEnabled       bool
	InternetArchiveEnabled bool
	ArchiveItems           []string
	// AutoDownloadCompatible is opt-in (default off): after a check job
	// finishes with at least one successful title, the latest missing
	// compatible update per base edition is staged automatically.
	// Unknown/incompatible updates are never auto-downloaded and
	// nothing is installed or activated.
	AutoDownloadCompatible bool
}

func (i *Index) TitleUpdateSettings(ctx context.Context) (TitleUpdateSettings, error) {
	s := TitleUpdateSettings{ArchiveItems: []string{}}
	for _, f := range []struct {
		key string
		dst *bool
	}{{settingTUXboxUnity, &s.XboxUnityEnabled}, {settingTUArchive, &s.InternetArchiveEnabled},
		{settingTUAuto, &s.AutoDownloadCompatible}} {
		v, ok, err := i.getSetting(ctx, f.key)
		if err != nil {
			return s, err
		}
		if ok {
			*f.dst = v == "1"
		}
	}
	if v, ok, err := i.getSetting(ctx, settingTUItems); err != nil {
		return s, err
	} else if ok {
		var items []string
		if json.Unmarshal([]byte(v), &items) == nil && items != nil {
			s.ArchiveItems = items
		}
	}
	return s, nil
}

// ValidateTitleUpdateSettings normalizes and bounds the settings.
func ValidateTitleUpdateSettings(s TitleUpdateSettings) (TitleUpdateSettings, error) {
	if len(s.ArchiveItems) > 32 {
		return s, ErrTUInvalid
	}
	seen := map[string]bool{}
	items := []string{}
	for _, item := range s.ArchiveItems {
		item = strings.TrimSpace(item)
		if !ArchiveItemIDPattern.MatchString(item) {
			return s, ErrTUInvalid
		}
		if !seen[item] {
			seen[item] = true
			items = append(items, item)
		}
	}
	s.ArchiveItems = items
	return s, nil
}

func (i *Index) SetTitleUpdateSettings(ctx context.Context, s TitleUpdateSettings) (TitleUpdateSettings, error) {
	s, err := ValidateTitleUpdateSettings(s)
	if err != nil {
		return s, err
	}
	items, err := json.Marshal(s.ArchiveItems)
	if err != nil {
		return s, err
	}
	boolValue := func(on bool) string {
		if on {
			return "1"
		}
		return "0"
	}
	tx, err := i.db.BeginTx(ctx, nil)
	if err != nil {
		return s, err
	}
	defer tx.Rollback()
	for key, value := range map[string]string{
		settingTUXboxUnity: boolValue(s.XboxUnityEnabled),
		settingTUArchive:   boolValue(s.InternetArchiveEnabled),
		settingTUItems:     string(items),
		settingTUAuto:      boolValue(s.AutoDownloadCompatible),
	} {
		if _, err := tx.ExecContext(ctx, `INSERT INTO app_settings(key,value) VALUES(?,?)
		 ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value); err != nil {
			return s, err
		}
	}
	return s, tx.Commit()
}

// ---- Records ---------------------------------------------------------------

// TitleUpdate is one discovered or staged update. Compatibility fields
// are computed on read against the title's catalog bases.
type TitleUpdate struct {
	ID                  int64
	TitleID             string
	MediaID             string
	BaseVersion         uint32
	TUNumber            uint32
	RawVersion          uint32
	Provider            string
	ProviderRef         string // internal provenance; never serialized by the API
	Name                string
	Size                int64
	ContentID           string
	Filename            string
	SHA256              string
	Status              string // available, downloading, downloaded, failed, duplicate
	Verification        string // unverified, verified, failed
	ErrorKind           string
	SourceHost          string
	DiscoveredMS        int64
	DownloadedMS        int64
	VerifiedMS          int64
	Compatibility       string
	CompatibilityReason string
}

const titleUpdateColumns = `id,title_id,media_id,base_version,tu_number,raw_version,provider,provider_ref,
 name,size,content_id,filename,sha256,status,verification,error_kind,source_host,
 discovered_ms,downloaded_ms,verified_ms`

func scanTitleUpdate(row interface{ Scan(...any) error }) (TitleUpdate, error) {
	var u TitleUpdate
	err := row.Scan(&u.ID, &u.TitleID, &u.MediaID, &u.BaseVersion, &u.TUNumber, &u.RawVersion,
		&u.Provider, &u.ProviderRef, &u.Name, &u.Size, &u.ContentID, &u.Filename, &u.SHA256,
		&u.Status, &u.Verification, &u.ErrorKind, &u.SourceHost,
		&u.DiscoveredMS, &u.DownloadedMS, &u.VerifiedMS)
	return u, err
}

func (i *Index) titleUpdateByID(ctx context.Context, id int64) (TitleUpdate, error) {
	return scanTitleUpdate(i.db.QueryRowContext(ctx,
		"SELECT "+titleUpdateColumns+" FROM title_updates WHERE id=?", id))
}

func (i *Index) titleUpdatesForTitle(ctx context.Context, titleID string) ([]TitleUpdate, error) {
	rows, err := i.db.QueryContext(ctx,
		"SELECT "+titleUpdateColumns+" FROM title_updates WHERE title_id=? ORDER BY provider,tu_number,id", titleID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TitleUpdate{}
	for rows.Next() {
		u, err := scanTitleUpdate(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (i *Index) allTitleUpdates(ctx context.Context) ([]TitleUpdate, error) {
	rows, err := i.db.QueryContext(ctx,
		"SELECT "+titleUpdateColumns+" FROM title_updates ORDER BY title_id,id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TitleUpdate{}
	for rows.Next() {
		u, err := scanTitleUpdate(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

type titleUpdateCheck struct {
	TitleID     string
	Provider    string
	CheckedMS   int64
	Status      string // ok, partial, failed
	ErrorKind   string
	RemoteCount int
}

func (i *Index) titleUpdateChecks(ctx context.Context) (map[string]titleUpdateCheck, error) {
	rows, err := i.db.QueryContext(ctx,
		"SELECT title_id,provider,checked_ms,status,error_kind,remote_count FROM title_update_checks")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]titleUpdateCheck{}
	for rows.Next() {
		var c titleUpdateCheck
		if err := rows.Scan(&c.TitleID, &c.Provider, &c.CheckedMS, &c.Status, &c.ErrorKind, &c.RemoteCount); err != nil {
			return nil, err
		}
		out[c.TitleID] = c
	}
	return out, rows.Err()
}

var sourceHostPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,127}$`)

// upsertCandidate stores one discovery, preserving any staged-download
// state. Invalid candidates are dropped, never stored.
func (i *Index) upsertCandidate(ctx context.Context, cand TitleUpdateCandidate, now int64) bool {
	cand.TitleID = strings.ToUpper(strings.TrimSpace(cand.TitleID))
	cand.MediaID = strings.ToUpper(strings.TrimSpace(cand.MediaID))
	cand.ContentID = strings.ToUpper(strings.TrimSpace(cand.ContentID))
	if !providerName.MatchString(cand.Provider) || !validTitleID(cand.TitleID) ||
		cand.Ref == "" || len(cand.Ref) > 512 || strings.ContainsAny(cand.Ref, "\x00\r\n") ||
		cand.Size < 0 || cand.Size > 2<<30 {
		return false
	}
	if cand.MediaID != "" && !knownID(cand.MediaID) {
		cand.MediaID = ""
	}
	if cand.ContentID != "" && !regexp.MustCompile(`^[0-9A-F]{40}$`).MatchString(cand.ContentID) {
		cand.ContentID = ""
	}
	if !sourceHostPattern.MatchString(cand.SourceHost) {
		cand.SourceHost = ""
	}
	cand.Name = cleanField(cand.Name, 256)
	cand.Filename = sanitizeTUFileName(cand.Filename)
	_, err := i.db.ExecContext(ctx, `INSERT INTO title_updates
	 (title_id,media_id,base_version,tu_number,raw_version,provider,provider_ref,name,size,
	  content_id,filename,status,verification,source_host,discovered_ms)
	 VALUES(?,?,?,?,?,?,?,?,?,?,?,'available','unverified',?,?)
	 ON CONFLICT(provider,provider_ref) DO UPDATE SET
	  title_id=CASE WHEN title_updates.status IN ('downloaded','duplicate') THEN title_updates.title_id ELSE excluded.title_id END,
	  media_id=CASE WHEN excluded.media_id<>'' THEN excluded.media_id ELSE title_updates.media_id END,
	  base_version=CASE WHEN excluded.base_version<>0 THEN excluded.base_version ELSE title_updates.base_version END,
	  tu_number=CASE WHEN excluded.tu_number<>0 THEN excluded.tu_number ELSE title_updates.tu_number END,
	  raw_version=CASE WHEN excluded.raw_version<>0 THEN excluded.raw_version ELSE title_updates.raw_version END,
	  name=CASE WHEN excluded.name<>'' THEN excluded.name ELSE title_updates.name END,
	  size=CASE WHEN excluded.size<>0 THEN excluded.size ELSE title_updates.size END,
	  content_id=CASE WHEN excluded.content_id<>'' THEN excluded.content_id ELSE title_updates.content_id END,
	  filename=CASE WHEN title_updates.status IN ('downloaded','duplicate','downloading') THEN title_updates.filename
	   WHEN excluded.filename<>'' THEN excluded.filename ELSE title_updates.filename END,
	  status=CASE WHEN title_updates.status IN ('downloaded','duplicate','downloading') THEN title_updates.status ELSE 'available' END,
	  error_kind=CASE WHEN title_updates.status IN ('downloaded','duplicate','downloading') THEN title_updates.error_kind ELSE '' END,
	  source_host=CASE WHEN excluded.source_host<>'' THEN excluded.source_host ELSE title_updates.source_host END`,
		cand.TitleID, cand.MediaID, cand.BaseVersion, cand.TUNumber, cand.RawVersion,
		cand.Provider, cand.Ref, cand.Name, cand.Size, cand.ContentID, cand.Filename,
		cand.SourceHost, now)
	return err == nil
}

func (i *Index) recordCheck(ctx context.Context, c titleUpdateCheck) error {
	_, err := i.db.ExecContext(ctx, `INSERT INTO title_update_checks
	 (title_id,provider,checked_ms,status,error_kind,remote_count) VALUES(?,?,?,?,?,?)
	 ON CONFLICT(title_id) DO UPDATE SET provider=excluded.provider,checked_ms=excluded.checked_ms,
	  status=excluded.status,error_kind=excluded.error_kind,remote_count=excluded.remote_count`,
		c.TitleID, c.Provider, c.CheckedMS, c.Status, c.ErrorKind, c.RemoteCount)
	return err
}

// ---- Compatibility (computed on read) --------------------------------------

// candidateCompatibility evaluates one update record against every base
// edition of its title. Any compatible edition wins; otherwise unknown
// evidence wins over incompatible, because another edition may match
// once missing evidence is known.
func candidateCompatibility(bases []Item, u TitleUpdate) (string, string) {
	if len(bases) == 0 {
		return "unknown", "no base package in catalog"
	}
	unknownReason, incompatibleReason := "", ""
	for _, base := range bases {
		status, reason := candidateVsBase(base, u)
		switch status {
		case "compatible":
			return status, reason
		case "unknown":
			if unknownReason == "" {
				unknownReason = reason
			}
		default:
			if incompatibleReason == "" {
				incompatibleReason = reason
			}
		}
	}
	if unknownReason != "" {
		return "unknown", unknownReason
	}
	return "incompatible", incompatibleReason
}

func candidateVsBase(base Item, u TitleUpdate) (string, string) {
	switch {
	case !trustedMetadata(base):
		return "unknown", "unvalidated base metadata"
	case knownID(base.MediaID) && knownID(u.MediaID) && base.MediaID != u.MediaID:
		return "incompatible", "media ID mismatch"
	case base.Version != 0 && u.BaseVersion != 0 && base.Version != u.BaseVersion:
		return "incompatible", "base version mismatch"
	case !knownID(base.MediaID) || !knownID(u.MediaID):
		return "unknown", "missing media ID"
	case base.Version == 0 || u.BaseVersion == 0:
		return "unknown", "missing base version"
	case u.TUNumber == 0:
		return "unknown", "missing TU number"
	default:
		return "compatible", "title, media and base version match"
	}
}

func localCompatibility(bases []Item, update Item) (string, string) {
	if len(bases) == 0 {
		return "unknown", "no base package in catalog"
	}
	unknownReason, incompatibleReason := "", ""
	for _, base := range bases {
		status, reason := compatibility(base, update)
		switch status {
		case "compatible":
			return status, reason
		case "unknown":
			if unknownReason == "" {
				unknownReason = reason
			}
		default:
			if incompatibleReason == "" {
				incompatibleReason = reason
			}
		}
	}
	if unknownReason != "" {
		return "unknown", unknownReason
	}
	return "incompatible", incompatibleReason
}

// ---- Catalog aggregation ---------------------------------------------------

type tuTitleData struct {
	titleID string
	name    string
	bases   []Item
	locals  []Item
	meta    TitleMetadata
}

func (i *Index) tuCatalog(ctx context.Context) (map[string]*tuTitleData, []string, error) {
	items, err := i.visibleItems(ctx)
	if err != nil {
		return nil, nil, err
	}
	meta, err := i.allTitleMetadata(ctx)
	if err != nil {
		return nil, nil, err
	}
	titles := map[string]*tuTitleData{}
	var order []string
	for _, it := range items {
		if !knownID(it.TitleID) {
			continue
		}
		d := titles[it.TitleID]
		if d == nil {
			d = &tuTitleData{titleID: it.TitleID, meta: meta[it.TitleID]}
			titles[it.TitleID] = d
			order = append(order, it.TitleID)
		}
		if baseKind(it.Kind) {
			d.bases = append(d.bases, it)
		}
		if it.Kind == "update" {
			d.locals = append(d.locals, it)
		}
		if d.name == "" && it.Name != "" {
			d.name = it.Name
		}
	}
	for _, d := range titles {
		sort.SliceStable(d.bases, func(a, b int) bool {
			if d.bases[a].Disc != d.bases[b].Disc {
				return d.bases[a].Disc < d.bases[b].Disc
			}
			return d.bases[a].ID < d.bases[b].ID
		})
		// Prefer a base package name over related-content names.
		for _, base := range d.bases {
			if base.Name != "" {
				d.name = base.Name
				break
			}
		}
		d.name = d.meta.EffectiveTitle(d.name)
		if d.name == "" {
			d.name = "Title " + d.titleID
		}
	}
	return titles, order, nil
}

// TitleUpdateEdition is one base package in the games list.
type TitleUpdateEdition struct {
	Name    string
	MediaID string
	Disc    int
	Discs   int
	Version uint32
}

// TitleUpdateGame is one row of the manager games list.
type TitleUpdateGame struct {
	TitleID           string
	Name              string
	MediaIDs          []string
	Editions          []TitleUpdateEdition
	LocalUpdateCount  int
	RemoteUpdateCount int
	CompatibleCount   int
	UnknownCount      int
	IncompatibleCount int
	DownloadedCount   int
	CheckedMS         int64
	CheckStatus       string
}

// TitleUpdateBase is one base package on the title page.
type TitleUpdateBase struct {
	MediaID     string
	Edition     string
	Disc        int
	Discs       int
	Version     uint32
	BaseVersion uint32
}

// LocalTitleUpdate is a catalog update package (read-only evidence).
type LocalTitleUpdate struct {
	PackageID     int64
	Name          string
	MediaID       string
	TUNumber      uint32
	RawVersion    uint32
	BaseVersion   uint32
	Compatibility string
	Confirmed     bool
	LegacyCache   bool
}

// TitleUpdateTitle is the per-title manager view.
type TitleUpdateTitle struct {
	TitleID      string
	Name         string
	Bases        []TitleUpdateBase
	LocalUpdates []LocalTitleUpdate
	Updates      []TitleUpdate
	CheckedMS    int64
	CheckStatus  string
	CheckError   string
}

// TitleUpdateSummary aggregates the manager dashboard counts.
type TitleUpdateSummary struct {
	DownloadsAvailable            bool
	DownloadsFreeBytes            int64
	GamesChecked                  int
	GamesWithLocalUpdates         int
	GamesWithCompatibleUpdates    int
	GamesWithUnknownCompatibility int
	PendingDownloads              int
	FailedDownloads               int
	ActiveJobID                   int64
}

func (e *TitleUpdateEngine) Games(ctx context.Context, search, filter string) ([]TitleUpdateGame, error) {
	switch filter {
	case "", "all", "compatible", "unknown", "local", "unchecked":
	default:
		return nil, ErrTUInvalid
	}
	titles, _, err := e.idx.tuCatalog(ctx)
	if err != nil {
		return nil, err
	}
	updates, err := e.idx.allTitleUpdates(ctx)
	if err != nil {
		return nil, err
	}
	checks, err := e.idx.titleUpdateChecks(ctx)
	if err != nil {
		return nil, err
	}
	byTitle := map[string][]TitleUpdate{}
	for _, u := range updates {
		byTitle[u.TitleID] = append(byTitle[u.TitleID], u)
	}
	needle := strings.ToLower(strings.TrimSpace(search))
	games := []TitleUpdateGame{}
	for titleID, d := range titles {
		if needle != "" && !strings.Contains(strings.ToLower(d.name), needle) &&
			!strings.Contains(strings.ToLower(titleID), needle) {
			continue
		}
		game := TitleUpdateGame{
			TitleID: titleID, Name: d.name, MediaIDs: []string{},
			Editions: []TitleUpdateEdition{}, LocalUpdateCount: len(d.locals),
		}
		for _, base := range d.bases {
			if knownID(base.MediaID) && !slices.Contains(game.MediaIDs, base.MediaID) {
				game.MediaIDs = append(game.MediaIDs, base.MediaID)
			}
			name := CleanDisplayName(base.Name)
			if name == "" {
				name = d.name
			}
			game.Editions = append(game.Editions, TitleUpdateEdition{
				Name: name, MediaID: base.MediaID, Disc: int(base.Disc),
				Discs: int(base.Discs), Version: base.Version,
			})
		}
		for _, u := range byTitle[titleID] {
			game.RemoteUpdateCount++
			status, _ := candidateCompatibility(d.bases, u)
			switch status {
			case "compatible":
				game.CompatibleCount++
			case "unknown":
				game.UnknownCount++
			default:
				game.IncompatibleCount++
			}
			if u.Status == "downloaded" || u.Status == "duplicate" {
				game.DownloadedCount++
			}
		}
		if check, ok := checks[titleID]; ok {
			game.CheckedMS = check.CheckedMS
			game.CheckStatus = check.Status
		}
		switch filter {
		case "compatible":
			if game.CompatibleCount == 0 {
				continue
			}
		case "unknown":
			if game.UnknownCount == 0 {
				continue
			}
		case "local":
			if game.LocalUpdateCount == 0 {
				continue
			}
		case "unchecked":
			if game.CheckedMS != 0 {
				continue
			}
		}
		games = append(games, game)
	}
	sort.Slice(games, func(a, b int) bool {
		an, bn := strings.ToLower(games[a].Name), strings.ToLower(games[b].Name)
		if an != bn {
			return an < bn
		}
		return games[a].TitleID < games[b].TitleID
	})
	return games, nil
}

func (e *TitleUpdateEngine) Title(ctx context.Context, titleID string) (TitleUpdateTitle, error) {
	titleID = strings.ToUpper(strings.TrimSpace(titleID))
	if !validTitleID(titleID) {
		return TitleUpdateTitle{}, ErrTUInvalid
	}
	titles, _, err := e.idx.tuCatalog(ctx)
	if err != nil {
		return TitleUpdateTitle{}, err
	}
	d, ok := titles[titleID]
	if !ok {
		return TitleUpdateTitle{}, ErrTUTitle
	}
	out := TitleUpdateTitle{
		TitleID: titleID, Name: d.name, Bases: []TitleUpdateBase{},
		LocalUpdates: []LocalTitleUpdate{}, Updates: []TitleUpdate{},
	}
	for _, base := range d.bases {
		edition := d.meta.Edition
		if edition == "" {
			edition = ExtractRegion(base.Name)
		}
		out.Bases = append(out.Bases, TitleUpdateBase{
			MediaID: base.MediaID, Edition: edition, Disc: int(base.Disc),
			Discs: int(base.Discs), Version: base.Version, BaseVersion: base.BaseVersion,
		})
	}
	for _, local := range d.locals {
		status, _ := localCompatibility(d.bases, local)
		name := CleanDisplayName(local.Name)
		if name == "" {
			name = d.name
		}
		out.LocalUpdates = append(out.LocalUpdates, LocalTitleUpdate{
			PackageID: local.ID, Name: name, MediaID: local.MediaID,
			TUNumber: tuNumberOf(local), RawVersion: tuNumberOf(local),
			BaseVersion: local.BaseVersion, Compatibility: status,
			Confirmed: local.UpdateConfirmed, LegacyCache: local.LegacyCache,
		})
	}
	updates, err := e.idx.titleUpdatesForTitle(ctx, titleID)
	if err != nil {
		return TitleUpdateTitle{}, err
	}
	for _, u := range updates {
		u.Compatibility, u.CompatibilityReason = candidateCompatibility(d.bases, u)
		out.Updates = append(out.Updates, u)
	}
	checks, err := e.idx.titleUpdateChecks(ctx)
	if err != nil {
		return TitleUpdateTitle{}, err
	}
	if check, ok := checks[titleID]; ok {
		out.CheckedMS = check.CheckedMS
		out.CheckStatus = check.Status
		out.CheckError = check.ErrorKind
	}
	return out, nil
}

func (e *TitleUpdateEngine) Summary(ctx context.Context) (TitleUpdateSummary, error) {
	games, err := e.Games(ctx, "", "all")
	if err != nil {
		return TitleUpdateSummary{}, err
	}
	summary := TitleUpdateSummary{}
	summary.DownloadsAvailable, summary.DownloadsFreeBytes = e.DownloadsStatus()
	for _, game := range games {
		if game.CheckedMS != 0 {
			summary.GamesChecked++
		}
		if game.LocalUpdateCount > 0 {
			summary.GamesWithLocalUpdates++
		}
		if game.CompatibleCount > 0 {
			summary.GamesWithCompatibleUpdates++
		}
		if game.UnknownCount > 0 {
			summary.GamesWithUnknownCompatibility++
		}
	}
	if err := e.idx.db.QueryRowContext(ctx, `SELECT
	 (SELECT count(*) FROM title_update_job_items i JOIN title_update_jobs j ON j.id=i.job_id
	  WHERE j.kind='download' AND j.status IN ('running','paused','interrupted')
	  AND i.status IN ('pending','running')),
	 (SELECT count(*) FROM title_updates WHERE status='failed'),
	 coalesce((SELECT id FROM title_update_jobs WHERE status IN ('running','paused') ORDER BY id LIMIT 1),0)`).
		Scan(&summary.PendingDownloads, &summary.FailedDownloads, &summary.ActiveJobID); err != nil {
		return TitleUpdateSummary{}, err
	}
	return summary, nil
}

// ---- Job records -----------------------------------------------------------

// TitleUpdateJob is one persistent check/download job with progress.
type TitleUpdateJob struct {
	ID         int64
	Kind       string // check, download
	Status     string // running, paused, interrupted, completed, failed, cancelled
	Total      int
	Pending    int
	Running    int
	Success    int
	Failed     int
	Skipped    int
	BytesDone  int64
	BytesTotal int64
	SpeedBPS   int64
	// Percent is 0-100, or -1 when indeterminate (a download job with
	// pending/running items of unknown size). Check jobs report item
	// progress. EtaSeconds is -1 when unknown. UnknownSizeItems counts
	// pending/running download items with no known size.
	Percent          int
	EtaSeconds       int64
	UnknownSizeItems int
	CreatedMS        int64
	StartedMS        int64
	FinishedMS       int64
	Error            string
}

// TitleUpdateJobItem is one title (check) or update (download) in a job.
type TitleUpdateJobItem struct {
	JobID      int64
	ItemKey    string
	TitleID    string
	UpdateID   int64
	Status     string // pending, running, success, failed, skipped
	BytesDone  int64
	BytesTotal int64
	SpeedBPS   int64
	Attempts   int
	ErrorKind  string
	UpdatedMS  int64
	// Enriched on read by JobItems: catalog game name (fallback the
	// update name), plus update evidence and a human error message.
	Name         string
	TUNumber     uint32
	Provider     string
	Filename     string
	ErrorMessage string
}

const tuJobColumns = `j.id,j.kind,j.status,j.total,j.created_ms,j.started_ms,j.finished_ms,j.error,
 coalesce(sum(i.status='pending'),0),coalesce(sum(i.status='running'),0),
 coalesce(sum(i.status='success'),0),coalesce(sum(i.status='failed'),0),
 coalesce(sum(i.status='skipped'),0),coalesce(sum(i.bytes_done),0),
 coalesce(sum(i.bytes_total),0),coalesce(sum(CASE WHEN i.status='running' THEN i.speed_bps ELSE 0 END),0),
 coalesce(sum(CASE WHEN j.kind='download' AND i.bytes_total=0 AND i.status IN ('pending','running') THEN 1 ELSE 0 END),0)`

const tuJobFrom = ` FROM title_update_jobs j LEFT JOIN title_update_job_items i ON i.job_id=j.id `

func scanTUJob(row interface{ Scan(...any) error }) (TitleUpdateJob, error) {
	var j TitleUpdateJob
	err := row.Scan(&j.ID, &j.Kind, &j.Status, &j.Total, &j.CreatedMS, &j.StartedMS,
		&j.FinishedMS, &j.Error, &j.Pending, &j.Running, &j.Success, &j.Failed,
		&j.Skipped, &j.BytesDone, &j.BytesTotal, &j.SpeedBPS, &j.UnknownSizeItems)
	if err == nil {
		j.Percent, j.EtaSeconds = tuJobProgress(j)
	}
	return j, err
}

func (i *Index) tuJob(ctx context.Context, id int64) (TitleUpdateJob, error) {
	return scanTUJob(i.db.QueryRowContext(ctx,
		"SELECT "+tuJobColumns+tuJobFrom+"WHERE j.id=? GROUP BY j.id", id))
}

func (e *TitleUpdateEngine) Job(ctx context.Context, id int64) (TitleUpdateJob, error) {
	return e.idx.tuJob(ctx, id)
}

func (e *TitleUpdateEngine) Jobs(ctx context.Context, limit int) ([]TitleUpdateJob, error) {
	if limit < 1 || limit > 100 {
		limit = 50
	}
	rows, err := e.idx.db.QueryContext(ctx,
		"SELECT "+tuJobColumns+tuJobFrom+"GROUP BY j.id ORDER BY j.id DESC LIMIT ?", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TitleUpdateJob{}
	for rows.Next() {
		job, err := scanTUJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, job)
	}
	return out, rows.Err()
}

func (e *TitleUpdateEngine) JobItems(ctx context.Context, jobID int64) ([]TitleUpdateJobItem, error) {
	if _, err := e.idx.tuJob(ctx, jobID); err != nil {
		return nil, err
	}
	rows, err := e.idx.db.QueryContext(ctx, `SELECT i.job_id,i.item_key,i.title_id,i.update_id,i.status,
	 i.bytes_done,i.bytes_total,i.speed_bps,i.attempts,i.error_kind,i.updated_ms,
	 coalesce(u.name,''),coalesce(u.tu_number,0),coalesce(u.provider,''),coalesce(u.filename,'')
	 FROM title_update_job_items i LEFT JOIN title_updates u ON u.id=i.update_id
	 WHERE i.job_id=? ORDER BY i.rowid`, jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TitleUpdateJobItem{}
	updateNames := []string{}
	for rows.Next() {
		var item TitleUpdateJobItem
		var updateName string
		if err := rows.Scan(&item.JobID, &item.ItemKey, &item.TitleID, &item.UpdateID, &item.Status,
			&item.BytesDone, &item.BytesTotal, &item.SpeedBPS, &item.Attempts,
			&item.ErrorKind, &item.UpdatedMS, &updateName, &item.TUNumber,
			&item.Provider, &item.Filename); err != nil {
			return nil, err
		}
		item.ErrorMessage = TUErrorMessage(item.ErrorKind)
		out = append(out, item)
		updateNames = append(updateNames, updateName)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Catalog game name wins; the update name is the fallback for
	// titles no longer (or not yet) in the catalog.
	titles, _, err := e.idx.tuCatalog(ctx)
	if err != nil {
		return nil, err
	}
	for i := range out {
		if d := titles[out[i].TitleID]; d != nil && d.name != "" {
			out[i].Name = d.name
		} else if updateNames[i] != "" {
			out[i].Name = updateNames[i]
		} else if out[i].TitleID != "" {
			out[i].Name = "Title " + out[i].TitleID
		}
	}
	return out, nil
}

// tuJobProgress derives percent/ETA aggregates for a scanned job.
func tuJobProgress(j TitleUpdateJob) (int, int64) {
	remainingItems := j.Pending + j.Running
	if j.Kind != "download" {
		if j.Total <= 0 {
			return 100, 0
		}
		done := j.Success + j.Failed + j.Skipped
		percent := done * 100 / j.Total
		if percent > 100 {
			percent = 100
		}
		eta := int64(-1)
		if remainingItems == 0 {
			eta = 0
		}
		return percent, eta
	}
	eta := int64(-1)
	if remainingItems == 0 {
		eta = 0
	} else if j.UnknownSizeItems == 0 && j.SpeedBPS > 0 && j.BytesTotal > j.BytesDone {
		eta = (j.BytesTotal - j.BytesDone + j.SpeedBPS - 1) / j.SpeedBPS
	}
	switch {
	case j.Status == "completed" && remainingItems == 0:
		return 100, eta
	case j.UnknownSizeItems > 0:
		return -1, eta
	case j.BytesTotal == 0 && remainingItems > 0:
		return -1, eta
	case j.BytesTotal == 0:
		return 100, eta
	default:
		percent := int(j.BytesDone * 100 / j.BytesTotal)
		if percent > 100 {
			percent = 100
		}
		if percent < 0 {
			percent = 0
		}
		return percent, eta
	}
}

// TUErrorMessage maps a stored error kind to a human-readable string
// for the download manager. Empty kind means no error.
func TUErrorMessage(kind string) string {
	switch kind {
	case "":
		return ""
	case "provider_unavailable":
		return "The provider is unavailable. Try again later."
	case "timeout":
		return "The provider timed out. Try again later."
	case "not_found":
		return "The title update was not found at the provider."
	case "size_mismatch":
		return "The downloaded file size did not match the expected size."
	case "invalid_package":
		return "The downloaded file is not a valid title update package."
	case "content_id_mismatch":
		return "The downloaded package content ID did not match the expected update."
	case "incompatible_update":
		return "This update is incompatible with your game edition."
	case "provider_disabled":
		return "The provider for this update is disabled."
	case "downloads_unavailable":
		return "The downloads area is unavailable."
	case "insufficient_space":
		return "There is not enough free space in the downloads area."
	case "unsafe_path":
		return "The staging path was rejected as unsafe."
	case "file_missing":
		return "The staged file is missing from the downloads area."
	case "hash_mismatch":
		return "The staged file hash does not match the recorded download."
	case "malformed_response":
		return "The provider returned a malformed response."
	case "auth_failed":
		return "Provider authentication failed."
	case "unsupported_media":
		return "The provider returned unsupported media."
	case "interrupted":
		return "The job was interrupted and can be resumed."
	case "items_failed":
		return "All items in this job failed."
	default:
		return "The operation failed. Try again later."
	}
}

// ---- Download plan (Phase 5B.1) --------------------------------------------

// TitleUpdatePlanSkipped counts candidates excluded from a plan.
// AlreadyDownloaded, AlreadyLocal, Unknown, Incompatible and Duplicate
// are per-candidate counts; NoCompatible counts scoped games with no
// compatible missing update to download.
type TitleUpdatePlanSkipped struct {
	AlreadyDownloaded int
	AlreadyLocal      int
	Unknown           int
	Incompatible      int
	Duplicate         int
	NoCompatible      int
}

// TitleUpdatePlanGame is one game with updates chosen by a plan.
type TitleUpdatePlanGame struct {
	TitleID string
	Name    string
	Updates []TitleUpdate
}

// TitleUpdatePlan is a dry-run bulk download selection. Hash binds the
// mode, scope, scoped titles and chosen updates so ConfirmPlan can
// detect any change between preview and confirmation. Planning never
// downloads, installs or activates anything, and never selects
// unknown or incompatible updates.
type TitleUpdatePlan struct {
	Hash             string
	Mode             string // latest-compatible, all-compatible
	Scope            string // selected, all
	Games            []TitleUpdatePlanGame
	UpdateCount      int
	GameCount        int
	TotalBytes       int64
	UnknownSizeCount int
	Destination      string
	Skipped          TitleUpdatePlanSkipped
}

func tuNowMS() int64 { return time.Now().UTC().Truncate(time.Millisecond).UnixMilli() }

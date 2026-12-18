package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	_ "github.com/ncruces/go-sqlite3/driver"
	_ "github.com/ncruces/go-sqlite3/embed"
)

var (
	ErrUnavailable   = errors.New("library unavailable or mount changed")
	ErrMountChanged  = fmt.Errorf("%w: identity changed", ErrUnavailable)
	ErrSourceChanged = errors.New("source changed during scan")
	ErrEmpty         = errors.New("empty inventory requires explicit confirmation")
	ErrBusy          = errors.New("another scan is running or committed first")
)

type Options struct {
	MountConfirmation             string // Required by Jobs for a mount override.
	Full, AllowEmpty, AcceptMount bool
	Progress                      func(Report)
}

type Report struct {
	Generation                                                          int64
	Started                                                             time.Time
	Duration                                                            time.Duration
	Seen, Reused, Added, Modified, Moved, Missing, Restored, WithIssues int
}

type Index struct {
	db   *sql.DB
	root string
	dir  string // private library-index directory under /data
	scan sync.Mutex
}

// Open binds one private catalog to one absolute library location. Queries
// remain available if a previously indexed mount disappears.
func Open(dataDir, root string) (*Index, error) {
	if dataDir == "" || root == "" {
		return nil, errors.New("data directory and root required")
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	data, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, err
	}
	if data == root || strings.HasPrefix(data, root+string(filepath.Separator)) || filepath.Dir(root) == root {
		return nil, errors.New("data directory must be outside library")
	}
	// Check existing ancestors before creating anything. Require canonical
	// paths even when the final directory does not exist yet.
	for _, p := range []string{root, data} {
		for ; ; p = filepath.Dir(p) {
			info, e := os.Lstat(p)
			if e != nil && !errors.Is(e, fs.ErrNotExist) {
				return nil, e
			}
			if e == nil && !info.IsDir() {
				return nil, errors.New("expected real directory without links")
			}
			if filepath.Dir(p) == p {
				break
			}
		}
	}
	dir := filepath.Join(data, "library-index")
	if dir == root || strings.HasPrefix(root, dir+string(filepath.Separator)) {
		return nil, errors.New("overlapping storage")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("library-index must be a private directory")
	}
	file := filepath.Join(dir, "catalog.sqlite")
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		st, e := os.Lstat(file + suffix)
		if errors.Is(e, fs.ErrNotExist) {
			continue
		}
		if e != nil || !st.Mode().IsRegular() || !singleLink(st) {
			return nil, errors.New("unsafe catalog file")
		}
		if st.Mode().Perm() != 0600 {
			if err := os.Chmod(file+suffix, 0600); err != nil {
				return nil, err
			}
		}
	}
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(file), RawQuery: "vfs=library-private&_txlock=immediate&_pragma=busy_timeout(5000)"}
	db, err := sql.Open("sqlite3", uri.String())
	if err != nil {
		return nil, err
	}
	// Transactions are short. The filesystem walk never holds the connection.
	db.SetMaxOpenConns(1)
	idx := &Index{db: db, root: root, dir: dir}
	if err := idx.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return idx, nil
}
func (x *Index) Close() error { return x.db.Close() }

var migrations = []string{
	`CREATE TABLE catalog(singleton INTEGER PRIMARY KEY CHECK(singleton=1),root TEXT NOT NULL,mount TEXT NOT NULL DEFAULT '',generation INTEGER NOT NULL DEFAULT 0);
 CREATE TABLE packages(id INTEGER PRIMARY KEY,path TEXT NOT NULL UNIQUE,kind TEXT NOT NULL,title_id TEXT NOT NULL,format TEXT NOT NULL,validation TEXT NOT NULL,name TEXT NOT NULL,size INTEGER NOT NULL,duplicate INTEGER NOT NULL,missing INTEGER NOT NULL,body TEXT NOT NULL);
 CREATE INDEX by_title ON packages(missing,title_id);
 CREATE INDEX by_kind ON packages(missing,kind);`,
	`CREATE TABLE scans(generation INTEGER PRIMARY KEY,report TEXT NOT NULL);
 CREATE INDEX by_validation ON packages(missing,validation);`,
	`CREATE TABLE scan_jobs(id INTEGER PRIMARY KEY,full INTEGER NOT NULL,status TEXT NOT NULL,started_ms INTEGER NOT NULL,duration_ms INTEGER NOT NULL DEFAULT 0,seen INTEGER NOT NULL DEFAULT 0,error TEXT NOT NULL DEFAULT '');
 CREATE UNIQUE INDEX one_running_scan ON scan_jobs(status) WHERE status='running';
 CREATE INDEX scan_history ON scan_jobs(status,id);`,
	// Phase 5A: metadata/artwork overlays. Scanned package rows are never
	// rewritten by corrections; these tables sit above the catalog and
	// survive rescans, moves and missing/restore cycles.
	`CREATE TABLE title_metadata(title_id TEXT PRIMARY KEY,canonical_title TEXT NOT NULL DEFAULT '',user_title TEXT NOT NULL DEFAULT '',description TEXT NOT NULL DEFAULT '',publisher TEXT NOT NULL DEFAULT '',developer TEXT NOT NULL DEFAULT '',release_date TEXT NOT NULL DEFAULT '',region TEXT NOT NULL DEFAULT '',edition TEXT NOT NULL DEFAULT '',provider TEXT NOT NULL DEFAULT '',provider_ref TEXT NOT NULL DEFAULT '',updated_ms INTEGER NOT NULL DEFAULT 0);
 CREATE TABLE package_metadata(package_id INTEGER PRIMARY KEY,user_title TEXT NOT NULL DEFAULT '',updated_ms INTEGER NOT NULL DEFAULT 0);
 CREATE TABLE provider_config(name TEXT PRIMARY KEY,enabled INTEGER NOT NULL DEFAULT 0,base_url TEXT NOT NULL DEFAULT '',username TEXT NOT NULL DEFAULT '',secret TEXT NOT NULL DEFAULT '',updated_ms INTEGER NOT NULL DEFAULT 0);
 CREATE TABLE app_settings(key TEXT PRIMARY KEY,value TEXT NOT NULL);
 CREATE TABLE artwork(id INTEGER PRIMARY KEY,title_id TEXT NOT NULL,kind TEXT NOT NULL,provider TEXT NOT NULL DEFAULT '',provider_ref TEXT NOT NULL DEFAULT '',content_type TEXT NOT NULL,size INTEGER NOT NULL,sha256 TEXT NOT NULL,width INTEGER NOT NULL,height INTEGER NOT NULL,file_name TEXT NOT NULL,selected INTEGER NOT NULL DEFAULT 0,created_ms INTEGER NOT NULL,fetched_ms INTEGER NOT NULL,UNIQUE(title_id,kind,sha256));
 CREATE INDEX artwork_title ON artwork(title_id,kind,selected);
 CREATE INDEX artwork_age ON artwork(created_ms);`,
	// Phase 5A.1: persistent metadata/artwork batch jobs. One row per job
	// plus one row per unique title (never per disc/package). Only
	// sanitized error kinds are stored, never raw provider errors, URLs or
	// credentials. Batch settings live in app_settings (schema 4).
	`CREATE TABLE metadata_jobs(id INTEGER PRIMARY KEY,mode TEXT NOT NULL,status TEXT NOT NULL,force INTEGER NOT NULL DEFAULT 0,trigger_source TEXT NOT NULL DEFAULT 'manual',concurrency INTEGER NOT NULL DEFAULT 2,total INTEGER NOT NULL DEFAULT 0,created_ms INTEGER NOT NULL,started_ms INTEGER NOT NULL DEFAULT 0,finished_ms INTEGER NOT NULL DEFAULT 0,error TEXT NOT NULL DEFAULT '');
 CREATE UNIQUE INDEX one_active_metadata_job ON metadata_jobs((1)) WHERE status IN ('running','paused');
 CREATE INDEX metadata_job_history ON metadata_jobs(status,id);
 CREATE TABLE metadata_job_items(job_id INTEGER NOT NULL,title_id TEXT NOT NULL,name TEXT NOT NULL DEFAULT '',status TEXT NOT NULL DEFAULT 'pending',metadata_ok INTEGER NOT NULL DEFAULT 0,artwork_ok INTEGER NOT NULL DEFAULT 0,artwork_stored INTEGER NOT NULL DEFAULT 0,attempts INTEGER NOT NULL DEFAULT 0,error_kind TEXT NOT NULL DEFAULT '',provider TEXT NOT NULL DEFAULT '',updated_ms INTEGER NOT NULL DEFAULT 0,PRIMARY KEY(job_id,title_id));
 CREATE INDEX metadata_job_items_status ON metadata_job_items(job_id,status,title_id);`,
	// Phase 5B: Title Update Manager. Checks cache the last provider
	// answer per title; title_updates holds discovered candidates and
	// staged downloads (provenance only: provider refs are opaque IDs,
	// never URLs or credentials); jobs/items mirror the batch engine
	// with one active job. Compatibility is computed on read against
	// catalog bases, never stored. Nothing here installs or activates
	// an update; downloads stage under /downloads only.
	`CREATE TABLE title_update_checks(title_id TEXT PRIMARY KEY,provider TEXT NOT NULL DEFAULT '',checked_ms INTEGER NOT NULL DEFAULT 0,status TEXT NOT NULL DEFAULT '',error_kind TEXT NOT NULL DEFAULT '',remote_count INTEGER NOT NULL DEFAULT 0);
 CREATE TABLE title_updates(id INTEGER PRIMARY KEY,title_id TEXT NOT NULL,media_id TEXT NOT NULL DEFAULT '',base_version INTEGER NOT NULL DEFAULT 0,tu_number INTEGER NOT NULL DEFAULT 0,raw_version INTEGER NOT NULL DEFAULT 0,provider TEXT NOT NULL,provider_ref TEXT NOT NULL,name TEXT NOT NULL DEFAULT '',size INTEGER NOT NULL DEFAULT 0,content_id TEXT NOT NULL DEFAULT '',filename TEXT NOT NULL DEFAULT '',sha256 TEXT NOT NULL DEFAULT '',status TEXT NOT NULL DEFAULT 'available',verification TEXT NOT NULL DEFAULT 'unverified',error_kind TEXT NOT NULL DEFAULT '',source_host TEXT NOT NULL DEFAULT '',discovered_ms INTEGER NOT NULL DEFAULT 0,downloaded_ms INTEGER NOT NULL DEFAULT 0,verified_ms INTEGER NOT NULL DEFAULT 0,UNIQUE(provider,provider_ref));
 CREATE INDEX title_updates_title ON title_updates(title_id,status);
 CREATE INDEX title_updates_content ON title_updates(content_id);
 CREATE INDEX title_updates_sha ON title_updates(sha256);
 CREATE TABLE title_update_jobs(id INTEGER PRIMARY KEY,kind TEXT NOT NULL,status TEXT NOT NULL,total INTEGER NOT NULL DEFAULT 0,created_ms INTEGER NOT NULL,started_ms INTEGER NOT NULL DEFAULT 0,finished_ms INTEGER NOT NULL DEFAULT 0,error TEXT NOT NULL DEFAULT '');
 CREATE UNIQUE INDEX one_active_title_update_job ON title_update_jobs((1)) WHERE status IN ('running','paused');
 CREATE INDEX title_update_job_history ON title_update_jobs(status,id);
 CREATE TABLE title_update_job_items(job_id INTEGER NOT NULL,item_key TEXT NOT NULL,title_id TEXT NOT NULL DEFAULT '',update_id INTEGER NOT NULL DEFAULT 0,status TEXT NOT NULL DEFAULT 'pending',bytes_done INTEGER NOT NULL DEFAULT 0,bytes_total INTEGER NOT NULL DEFAULT 0,speed_bps INTEGER NOT NULL DEFAULT 0,attempts INTEGER NOT NULL DEFAULT 0,error_kind TEXT NOT NULL DEFAULT '',updated_ms INTEGER NOT NULL DEFAULT 0,PRIMARY KEY(job_id,item_key));
 CREATE INDEX title_update_job_items_status ON title_update_job_items(job_id,status);`,
	// Phase 5C: Conversion Workshop. Jobs/items mirror the title-update
	// engine with one active job; items carry provenance (title/media/
	// disc/edition/source) so history survives catalog changes, and
	// conversion_outputs inventories everything written to the output
	// area (converted or imported originals) with its format taxonomy.
	// Settings and the Compressatorium provider config live in
	// app_settings/provider_config (schema 4); only sanitized error
	// kinds/messages are stored, never paths, URLs or credentials.
	`CREATE TABLE conversion_jobs(id INTEGER PRIMARY KEY,kind TEXT NOT NULL DEFAULT 'conversion',route TEXT NOT NULL,status TEXT NOT NULL,verify INTEGER NOT NULL DEFAULT 0,total INTEGER NOT NULL DEFAULT 0,created_ms INTEGER NOT NULL,started_ms INTEGER NOT NULL DEFAULT 0,finished_ms INTEGER NOT NULL DEFAULT 0,error TEXT NOT NULL DEFAULT '');
 CREATE UNIQUE INDEX one_active_conversion_job ON conversion_jobs((1)) WHERE status IN ('running','paused');
 CREATE INDEX conversion_job_history ON conversion_jobs(status,id);
 CREATE TABLE conversion_job_items(id INTEGER PRIMARY KEY,job_id INTEGER NOT NULL,package_id INTEGER NOT NULL DEFAULT 0,route TEXT NOT NULL,status TEXT NOT NULL DEFAULT 'pending',name TEXT NOT NULL DEFAULT '',title_id TEXT NOT NULL DEFAULT '',media_id TEXT NOT NULL DEFAULT '',disc INTEGER NOT NULL DEFAULT 0,discs INTEGER NOT NULL DEFAULT 0,edition TEXT NOT NULL DEFAULT '',source_name TEXT NOT NULL DEFAULT '',source_kind TEXT NOT NULL DEFAULT '',bytes_done INTEGER NOT NULL DEFAULT 0,bytes_total INTEGER NOT NULL DEFAULT 0,speed_bps INTEGER NOT NULL DEFAULT 0,output_name TEXT NOT NULL DEFAULT '',output_size INTEGER NOT NULL DEFAULT 0,output_format TEXT NOT NULL DEFAULT '',sha256 TEXT NOT NULL DEFAULT '',error_kind TEXT NOT NULL DEFAULT '',error_message TEXT NOT NULL DEFAULT '',notes TEXT NOT NULL DEFAULT '',attempts INTEGER NOT NULL DEFAULT 0,updated_ms INTEGER NOT NULL DEFAULT 0);
 CREATE INDEX conversion_job_items_status ON conversion_job_items(job_id,status,id);
 CREATE TABLE conversion_outputs(id INTEGER PRIMARY KEY,name TEXT NOT NULL UNIQUE,format TEXT NOT NULL,route TEXT NOT NULL DEFAULT '',title_id TEXT NOT NULL DEFAULT '',media_id TEXT NOT NULL DEFAULT '',disc INTEGER NOT NULL DEFAULT 0,discs INTEGER NOT NULL DEFAULT 0,size INTEGER NOT NULL DEFAULT 0,sha256 TEXT NOT NULL DEFAULT '',source_package_id INTEGER NOT NULL DEFAULT 0,source_name TEXT NOT NULL DEFAULT '',verified INTEGER NOT NULL DEFAULT 0,created_ms INTEGER NOT NULL);
 CREATE INDEX conversion_outputs_title ON conversion_outputs(title_id,created_ms);`,
	// Schema 8 (v1.0.0): conversion stages/provider/output-sourced
	// items, richer output provenance/state, and original-ISO
	// candidates discovered from the separate ISO archive allowlist.
	// Append-only ALTERs preserve all schema-7 data and settings.
	`ALTER TABLE conversion_job_items ADD COLUMN stage TEXT NOT NULL DEFAULT '';
 ALTER TABLE conversion_job_items ADD COLUMN source_output_id INTEGER NOT NULL DEFAULT 0;
 ALTER TABLE conversion_job_items ADD COLUMN provider TEXT NOT NULL DEFAULT '';
 ALTER TABLE conversion_outputs ADD COLUMN game_name TEXT NOT NULL DEFAULT '';
 ALTER TABLE conversion_outputs ADD COLUMN edition TEXT NOT NULL DEFAULT '';
 ALTER TABLE conversion_outputs ADD COLUMN region TEXT NOT NULL DEFAULT '';
 ALTER TABLE conversion_outputs ADD COLUMN parent_output_id INTEGER NOT NULL DEFAULT 0;
 ALTER TABLE conversion_outputs ADD COLUMN source_format TEXT NOT NULL DEFAULT '';
 ALTER TABLE conversion_outputs ADD COLUMN state TEXT NOT NULL DEFAULT 'present';
 ALTER TABLE conversion_outputs ADD COLUMN verified_ms INTEGER NOT NULL DEFAULT 0;
 CREATE TABLE iso_candidates(id INTEGER PRIMARY KEY,title_id TEXT NOT NULL DEFAULT '',media_id TEXT NOT NULL DEFAULT '',edition TEXT NOT NULL DEFAULT '',region TEXT NOT NULL DEFAULT '',disc INTEGER NOT NULL DEFAULT 0,discs INTEGER NOT NULL DEFAULT 0,provider TEXT NOT NULL,provider_ref TEXT NOT NULL,name TEXT NOT NULL DEFAULT '',size INTEGER NOT NULL DEFAULT 0,sha256 TEXT NOT NULL DEFAULT '',trusted_hash INTEGER NOT NULL DEFAULT 0,match_status TEXT NOT NULL DEFAULT 'unmatched',discovered_ms INTEGER NOT NULL DEFAULT 0,UNIQUE(provider,provider_ref));
 CREATE INDEX iso_candidates_title ON iso_candidates(title_id,media_id);`,
}

func (x *Index) migrate() error {
	tx, err := x.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var v int
	if err = tx.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		return err
	}
	if v < 0 || v > len(migrations) {
		return fmt.Errorf("unsupported catalog version %d", v)
	}
	for ; v < len(migrations); v++ {
		if _, err = tx.Exec(migrations[v]); err != nil {
			return err
		}
		if _, err = tx.Exec(fmt.Sprintf("PRAGMA user_version=%d", v+1)); err != nil {
			return err
		}
	}
	if _, err = tx.Exec("INSERT OR IGNORE INTO catalog(singleton,root) VALUES(1,?)", x.root); err != nil {
		return err
	}
	var bound string
	if err = tx.QueryRow("SELECT root FROM catalog").Scan(&bound); err != nil {
		return err
	}
	if bound != x.root {
		return errors.New("catalog belongs to a different library")
	}
	return tx.Commit()
}

func (x *Index) LastScan(ctx context.Context) (Report, error) {
	var r Report
	var body string
	if err := x.db.QueryRowContext(ctx, "SELECT report FROM scans ORDER BY generation DESC LIMIT 1").Scan(&body); err != nil {
		return r, err
	}
	err := json.Unmarshal([]byte(body), &r)
	return r, err
}

type snapshot struct {
	generation, maxID int64
	mount             string
	items             map[string]Item
	missing           map[string]bool
}

func (x *Index) load(ctx context.Context) (snapshot, error) {
	s := snapshot{items: map[string]Item{}, missing: map[string]bool{}}
	tx, err := x.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return s, err
	}
	defer tx.Rollback()
	if err = tx.QueryRowContext(ctx, "SELECT generation,mount FROM catalog").Scan(&s.generation, &s.mount); err != nil {
		return s, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT body,missing FROM packages")
	if err != nil {
		return s, err
	}
	defer rows.Close()
	for rows.Next() {
		var b []byte
		var missing bool
		var i Item
		if err = rows.Scan(&b, &missing); err != nil {
			return s, err
		}
		if err = json.Unmarshal(b, &i); err != nil {
			return s, err
		}
		s.items[i.Path] = i
		s.missing[i.Path] = missing
		s.maxID = max(s.maxID, i.ID)
	}
	return s, rows.Err()
}

func (x *Index) Scan(ctx context.Context, o Options) (rep Report, err error) {
	if !x.scan.TryLock() {
		return rep, ErrBusy
	}
	defer x.scan.Unlock()
	return x.scanLocked(ctx, o, nil)
}

func (x *Index) scanLocked(ctx context.Context, o Options, job *ScanJob) (rep Report, err error) {
	rep.Started = time.Now()
	defer func() { rep.Duration = time.Since(rep.Started) }()
	before, err := os.Lstat(x.root)
	if err != nil {
		return rep, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	if !before.IsDir() {
		return rep, ErrUnavailable
	}
	r, err := os.OpenRoot(x.root)
	if err != nil {
		return rep, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	defer r.Close()
	st, err := r.Stat(".")
	if err != nil || !os.SameFile(before, st) {
		return rep, ErrUnavailable
	}
	s, err := x.load(ctx)
	if err != nil {
		return rep, err
	}
	mount := fileIdentity(st)
	changed := s.mount != "" && s.mount != mount
	if changed && (!o.AcceptMount || (job != nil && job.mount != mount)) {
		return rep, ErrMountChanged
	}
	var cache map[string]Item
	if !changed && !o.Full {
		cache = make(map[string]Item, len(s.items))
		for p, i := range s.items {
			if !s.missing[p] {
				cache[p] = i
			}
		}
	}
	items, err := scanRoot(ctx, r, cache, func(hit, visible bool) {
		if job != nil && visible {
			job.Seen++
		}
		rep.Seen++
		if hit {
			rep.Reused++
		}
		if o.Progress != nil {
			rep.Duration = time.Since(rep.Started)
			o.Progress(rep)
		}
	})
	if err != nil {
		return rep, err
	}
	if err = ctx.Err(); err != nil {
		return rep, err
	}
	after, err := os.Lstat(x.root)
	if err != nil || !os.SameFile(before, after) {
		return rep, ErrUnavailable
	}
	if len(items) == 0 && !o.AllowEmpty {
		return rep, ErrEmpty
	}
	rep.Generation = s.generation + 1
	err = x.publish(ctx, s, mount, items, &rep, job)
	if err != nil {
		rep.Generation = 0
	}
	return rep, err
}

func (x *Index) publish(ctx context.Context, s snapshot, mount string, items []Item, rep *Report, job *ScanJob) error {
	tx, err := x.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if job == nil {
		var running bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM scan_jobs WHERE status='running')").Scan(&running); err != nil {
			return err
		}
		if running {
			return ErrBusy
		}
	}
	res, err := tx.ExecContext(ctx, "UPDATE catalog SET generation=?,mount=? WHERE generation=?", rep.Generation, mount, s.generation)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return ErrBusy
	}

	// Only infer moves for an unambiguous identity whose old path disappeared.
	present := map[string]bool{}
	counts := map[string]int{}
	old := map[string]string{}
	for _, i := range items {
		present[i.Path] = true
		counts[i.Identity]++
	}
	for p, i := range s.items {
		if s.missing[p] || i.Identity == "" {
			continue
		}
		counts[i.Identity]++
		old[i.Identity] = p
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO packages(id,path,kind,title_id,format,validation,name,size,duplicate,missing,body)
 VALUES(?,?,?,?,?,?,?,?,?,0,?) ON CONFLICT(id) DO UPDATE SET path=excluded.path,kind=excluded.kind,title_id=excluded.title_id,
 format=excluded.format,validation=excluded.validation,name=excluded.name,size=excluded.size,duplicate=excluded.duplicate,missing=0,body=excluded.body`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, i := range items {
		if len(i.Issues) > 0 {
			rep.WithIssues++
		}
		prev, exists := s.items[i.Path]
		switch {
		case exists:
			i.ID = prev.ID
			if s.missing[i.Path] {
				rep.Restored++
			} else if i.Fingerprint != prev.Fingerprint || i.Identity != prev.Identity || i.HeaderDigest != prev.HeaderDigest || !slices.Equal(i.Segments, prev.Segments) {
				rep.Modified++
			}
		case s.mount == mount && counts[i.Identity] == 2 && old[i.Identity] != "" && !present[old[i.Identity]] && s.items[old[i.Identity]].Fingerprint == i.Fingerprint && s.items[old[i.Identity]].HeaderDigest == i.HeaderDigest:
			p := old[i.Identity]
			i.ID = s.items[p].ID
			present[p] = true
			rep.Moved++
		default:
			s.maxID++
			i.ID = s.maxID
			rep.Added++
		}
		b, err := json.Marshal(i)
		if err != nil {
			return err
		}
		if exists && !s.missing[i.Path] {
			last, err := json.Marshal(prev)
			if err != nil {
				return err
			}
			if string(b) == string(last) {
				continue
			}
		}
		if _, err = stmt.ExecContext(ctx, i.ID, i.Path, i.Kind, i.TitleID, i.Format, i.Validation, i.Name, i.Size, slices.Contains(i.Issues, "duplicate-candidate"), string(b)); err != nil {
			return err
		}
	}
	for p, i := range s.items {
		if present[p] || s.missing[p] {
			continue
		}
		if _, err = tx.ExecContext(ctx, "UPDATE packages SET missing=1 WHERE id=?", i.ID); err != nil {
			return err
		}
		rep.Missing++
	}
	rep.Duration = time.Since(rep.Started)
	b, err := json.Marshal(rep)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO scans VALUES(?,?)", rep.Generation, string(b)); err != nil {
		return err
	}
	if job != nil {
		if err := job.save(ctx, tx, "completed", ""); err != nil {
			return err
		}
	}
	current, err := os.Lstat(x.root)
	if err != nil || !current.IsDir() || fileIdentity(current) != mount {
		return ErrUnavailable
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return tx.Commit()
}

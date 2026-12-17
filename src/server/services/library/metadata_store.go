package library

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/image/webp"
)

// TitleMetadata is the Phase 5A overlay for one authoritative Title ID.
// Canonical/provider fields and the user-defined display name are kept apart
// from scanned package names, which are never rewritten.
type TitleMetadata struct {
	TitleID        string
	CanonicalTitle string
	UserTitle      string
	Description    string
	Publisher      string
	Developer      string
	ReleaseDate    string
	Region         string
	Edition        string
	Provider       string // provenance: which provider supplied canonical fields
	ProviderRef    string // opaque provider-side identifier, never a credential or URL with secrets
	UpdatedMS      int64
}

// EffectiveTitle resolves display precedence: user correction, then provider
// canonical title, then the cleaned scanned name supplied by the caller.
func (m TitleMetadata) EffectiveTitle(scanned string) string {
	if m.UserTitle != "" {
		return m.UserTitle
	}
	if m.CanonicalTitle != "" {
		return m.CanonicalTitle
	}
	return CleanDisplayName(scanned)
}

func validTitleID(titleID string) bool {
	titleID = strings.ToUpper(titleID)
	return id.MatchString(titleID) && titleID != "00000000" && titleID != "FFFFFFFF"
}

// ValidDisplayName bounds operator/provider supplied display text.
func ValidDisplayName(s string) bool {
	if len(s) > 256 || !utf8.ValidString(s) {
		return false
	}
	return strings.IndexFunc(s, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
	}) < 0
}

func cleanField(s string, max int) string {
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s))
	if len(s) > max {
		s = strings.TrimSpace(s[:max])
		for !utf8.ValidString(s) && len(s) > 0 {
			s = s[:len(s)-1]
		}
	}
	return s
}

const titleMetadataColumns = `title_id,canonical_title,user_title,description,publisher,developer,release_date,region,edition,provider,provider_ref,updated_ms`

func scanTitleMetadata(row interface{ Scan(...any) error }) (TitleMetadata, error) {
	var m TitleMetadata
	err := row.Scan(&m.TitleID, &m.CanonicalTitle, &m.UserTitle, &m.Description, &m.Publisher,
		&m.Developer, &m.ReleaseDate, &m.Region, &m.Edition, &m.Provider, &m.ProviderRef, &m.UpdatedMS)
	return m, err
}

func (i *Index) TitleMetadata(ctx context.Context, titleID string) (TitleMetadata, bool, error) {
	titleID = strings.ToUpper(titleID)
	if !validTitleID(titleID) {
		return TitleMetadata{}, false, errors.New("library: invalid title ID")
	}
	m, err := scanTitleMetadata(i.db.QueryRowContext(ctx,
		"SELECT "+titleMetadataColumns+" FROM title_metadata WHERE title_id=?", titleID))
	if errors.Is(err, sql.ErrNoRows) {
		return TitleMetadata{TitleID: titleID}, false, nil
	}
	return m, err == nil, err
}

// AllTitleMetadata returns every title overlay keyed by Title ID.
func (i *Index) AllTitleMetadata(ctx context.Context) (map[string]TitleMetadata, error) {
	return i.allTitleMetadata(ctx)
}

func (i *Index) allTitleMetadata(ctx context.Context) (map[string]TitleMetadata, error) {
	rows, err := i.db.QueryContext(ctx, "SELECT "+titleMetadataColumns+" FROM title_metadata")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]TitleMetadata{}
	for rows.Next() {
		m, err := scanTitleMetadata(rows)
		if err != nil {
			return nil, err
		}
		out[m.TitleID] = m
	}
	return out, rows.Err()
}

// SetUserTitle records (or clears, with "") the operator display-name
// correction for a title. Source package metadata and filenames are untouched.
func (i *Index) SetUserTitle(ctx context.Context, titleID, title string) (TitleMetadata, error) {
	titleID = strings.ToUpper(titleID)
	title = strings.TrimSpace(title)
	if !validTitleID(titleID) || !ValidDisplayName(title) {
		return TitleMetadata{}, errors.New("library: invalid title correction")
	}
	_, err := i.db.ExecContext(ctx, `INSERT INTO title_metadata(title_id,user_title,updated_ms) VALUES(?,?,?)
	 ON CONFLICT(title_id) DO UPDATE SET user_title=excluded.user_title,updated_ms=excluded.updated_ms`,
		titleID, title, time.Now().UnixMilli())
	if err != nil {
		return TitleMetadata{}, err
	}
	m, _, err := i.TitleMetadata(ctx, titleID)
	return m, err
}

// SetProviderMetadata stores canonical fields from a provider, preserving any
// user correction. Empty provider fields never erase previously stored values.
func (i *Index) SetProviderMetadata(ctx context.Context, m TitleMetadata) (TitleMetadata, error) {
	m.TitleID = strings.ToUpper(m.TitleID)
	if !validTitleID(m.TitleID) {
		return TitleMetadata{}, errors.New("library: invalid title ID")
	}
	m.CanonicalTitle = cleanField(m.CanonicalTitle, 256)
	m.Description = cleanField(m.Description, 4096)
	m.Publisher = cleanField(m.Publisher, 256)
	m.Developer = cleanField(m.Developer, 256)
	m.ReleaseDate = cleanField(m.ReleaseDate, 32)
	m.Region = cleanField(m.Region, 64)
	m.Edition = cleanField(m.Edition, 128)
	m.Provider = cleanField(m.Provider, 64)
	m.ProviderRef = cleanField(m.ProviderRef, 256)
	_, err := i.db.ExecContext(ctx, `INSERT INTO title_metadata(`+titleMetadataColumns+`)
	 VALUES(?,?, '',?,?,?,?,?,?,?,?,?)
	 ON CONFLICT(title_id) DO UPDATE SET
	  canonical_title=CASE WHEN excluded.canonical_title<>'' THEN excluded.canonical_title ELSE title_metadata.canonical_title END,
	  description=CASE WHEN excluded.description<>'' THEN excluded.description ELSE title_metadata.description END,
	  publisher=CASE WHEN excluded.publisher<>'' THEN excluded.publisher ELSE title_metadata.publisher END,
	  developer=CASE WHEN excluded.developer<>'' THEN excluded.developer ELSE title_metadata.developer END,
	  release_date=CASE WHEN excluded.release_date<>'' THEN excluded.release_date ELSE title_metadata.release_date END,
	  region=CASE WHEN excluded.region<>'' THEN excluded.region ELSE title_metadata.region END,
	  edition=CASE WHEN excluded.edition<>'' THEN excluded.edition ELSE title_metadata.edition END,
	  provider=excluded.provider,provider_ref=excluded.provider_ref,updated_ms=excluded.updated_ms`,
		m.TitleID, m.CanonicalTitle, m.Description, m.Publisher, m.Developer, m.ReleaseDate,
		m.Region, m.Edition, m.Provider, m.ProviderRef, time.Now().UnixMilli())
	if err != nil {
		return TitleMetadata{}, err
	}
	out, _, err := i.TitleMetadata(ctx, m.TitleID)
	return out, err
}

// SetPackageUserTitle is the per-package correction used when a package has no
// authoritative Title ID to attach a title-level correction to.
func (i *Index) SetPackageUserTitle(ctx context.Context, packageID int64, title string) error {
	title = strings.TrimSpace(title)
	if packageID <= 0 || !ValidDisplayName(title) {
		return errors.New("library: invalid package correction")
	}
	var exists bool
	if err := i.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM packages WHERE id=?)", packageID).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return sql.ErrNoRows
	}
	_, err := i.db.ExecContext(ctx, `INSERT INTO package_metadata(package_id,user_title,updated_ms) VALUES(?,?,?)
	 ON CONFLICT(package_id) DO UPDATE SET user_title=excluded.user_title,updated_ms=excluded.updated_ms`,
		packageID, title, time.Now().UnixMilli())
	return err
}

// PackageUserTitles returns per-package display-name corrections.
func (i *Index) PackageUserTitles(ctx context.Context) (map[int64]string, error) {
	return i.packageUserTitles(ctx)
}

func (i *Index) packageUserTitles(ctx context.Context) (map[int64]string, error) {
	rows, err := i.db.QueryContext(ctx, "SELECT package_id,user_title FROM package_metadata WHERE user_title<>''")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]string{}
	for rows.Next() {
		var id int64
		var title string
		if err := rows.Scan(&id, &title); err != nil {
			return nil, err
		}
		out[id] = title
	}
	return out, rows.Err()
}

// ProviderConfig is operator configuration for one optional external
// provider. Providers are disabled until explicitly enabled. Secret is only
// ever returned to internal callers that need it to authenticate; HTTP DTOs
// must project it away.
type ProviderConfig struct {
	Name      string
	Enabled   bool
	BaseURL   string
	Username  string
	Secret    string
	UpdatedMS int64
	// AllowExternalArtwork is an explicit opt-in (RomM): when local artwork
	// is missing, the provider may reference third-party artwork URLs.
	// Credentials are never sent to those hosts. Stored in app_settings so
	// no schema change is needed; default off.
	AllowExternalArtwork bool
	// AllowLegacyHTTPArtwork is an explicit opt-in (Xbox CDN): artwork may
	// be fetched over plain HTTP from the exact legacy host
	// download.xbox.com, which serves no TLS. Catalog/metadata queries
	// stay on HTTPS and credentials are never sent over HTTP. Stored in
	// app_settings like AllowExternalArtwork; default off.
	AllowLegacyHTTPArtwork bool
}

func (i *Index) providerBoolSetting(ctx context.Context, prefix, name string) bool {
	var v string
	err := i.db.QueryRowContext(ctx,
		"SELECT value FROM app_settings WHERE key=?", prefix+name).Scan(&v)
	return err == nil && v == "1"
}

func (i *Index) externalArtworkSetting(ctx context.Context, name string) bool {
	return i.providerBoolSetting(ctx, "provider_external_artwork:", name)
}

func (i *Index) legacyHTTPArtworkSetting(ctx context.Context, name string) bool {
	return i.providerBoolSetting(ctx, "provider_legacy_http_artwork:", name)
}

var providerName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

func (i *Index) ProviderConfigs(ctx context.Context) ([]ProviderConfig, error) {
	rows, err := i.db.QueryContext(ctx,
		"SELECT name,enabled,base_url,username,secret,updated_ms FROM provider_config ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ProviderConfig{}
	for rows.Next() {
		var c ProviderConfig
		if err := rows.Scan(&c.Name, &c.Enabled, &c.BaseURL, &c.Username, &c.Secret, &c.UpdatedMS); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for idx := range out {
		out[idx].AllowExternalArtwork = i.externalArtworkSetting(ctx, out[idx].Name)
		out[idx].AllowLegacyHTTPArtwork = i.legacyHTTPArtworkSetting(ctx, out[idx].Name)
	}
	return out, nil
}

func (i *Index) ProviderConfig(ctx context.Context, name string) (ProviderConfig, bool, error) {
	var c ProviderConfig
	err := i.db.QueryRowContext(ctx,
		"SELECT name,enabled,base_url,username,secret,updated_ms FROM provider_config WHERE name=?", name).
		Scan(&c.Name, &c.Enabled, &c.BaseURL, &c.Username, &c.Secret, &c.UpdatedMS)
	if errors.Is(err, sql.ErrNoRows) {
		return ProviderConfig{Name: name}, false, nil
	}
	if err == nil {
		c.AllowExternalArtwork = i.externalArtworkSetting(ctx, name)
		c.AllowLegacyHTTPArtwork = i.legacyHTTPArtworkSetting(ctx, name)
	}
	return c, err == nil, err
}

func (i *Index) SetProviderConfig(ctx context.Context, c ProviderConfig) error {
	if !providerName.MatchString(c.Name) || len(c.BaseURL) > 512 || len(c.Username) > 256 || len(c.Secret) > 1024 {
		return errors.New("library: invalid provider configuration")
	}
	if _, err := i.db.ExecContext(ctx, `INSERT INTO provider_config(name,enabled,base_url,username,secret,updated_ms)
	 VALUES(?,?,?,?,?,?) ON CONFLICT(name) DO UPDATE SET enabled=excluded.enabled,base_url=excluded.base_url,
	 username=excluded.username,secret=excluded.secret,updated_ms=excluded.updated_ms`,
		c.Name, c.Enabled, c.BaseURL, c.Username, c.Secret, time.Now().UnixMilli()); err != nil {
		return err
	}
	for _, setting := range []struct {
		key string
		on  bool
	}{
		{"provider_external_artwork:" + c.Name, c.AllowExternalArtwork},
		{"provider_legacy_http_artwork:" + c.Name, c.AllowLegacyHTTPArtwork},
	} {
		v := "0"
		if setting.on {
			v = "1"
		}
		if _, err := i.db.ExecContext(ctx, `INSERT INTO app_settings(key,value) VALUES(?,?)
		 ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
			setting.key, v); err != nil {
			return err
		}
	}
	return nil
}

const DefaultArtworkCacheBytes = 512 << 20

func (i *Index) ArtworkCacheLimit(ctx context.Context) (int64, error) {
	var v string
	err := i.db.QueryRowContext(ctx, "SELECT value FROM app_settings WHERE key='artwork_cache_bytes'").Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return DefaultArtworkCacheBytes, nil
	}
	if err != nil {
		return 0, err
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 {
		return DefaultArtworkCacheBytes, nil
	}
	return n, nil
}

func (i *Index) SetArtworkCacheLimit(ctx context.Context, limit int64) error {
	if limit < 1<<20 || limit > 64<<30 {
		return errors.New("library: invalid artwork cache limit")
	}
	if _, err := i.db.ExecContext(ctx, `INSERT INTO app_settings(key,value) VALUES('artwork_cache_bytes',?)
	 ON CONFLICT(key) DO UPDATE SET value=excluded.value`, strconv.FormatInt(limit, 10)); err != nil {
		return err
	}
	return i.PruneArtwork(ctx)
}

// Artwork is one cached image for a title. Bytes live as content-addressed
// files under the private data directory, never in the read-only library.
type Artwork struct {
	ID          int64
	TitleID     string
	Kind        string // cover, background, banner, icon
	Provider    string
	ProviderRef string
	ContentType string
	Size        int64
	SHA256      string
	Width       int
	Height      int
	Selected    bool
	CreatedMS   int64
	FetchedMS   int64
	fileName    string
}

var ArtworkKinds = []string{"cover", "background", "banner", "icon"}

func validArtworkKind(kind string) bool {
	for _, k := range ArtworkKinds {
		if k == kind {
			return true
		}
	}
	return false
}

const (
	maxArtworkBytes  = 8 << 20
	maxArtworkPixels = 16 << 20
)

// hasWebPMagic reports whether data starts with a RIFF/WEBP header. The
// chunk type (VP8 lossy, VP8L lossless, VP8X extended) is left to the
// decoder: golang.org/x/image/webp decodes lossy, lossless and
// alpha-bearing stills, and rejects animated WebP (no top-level VP8/VP8L
// frame chunk) as an invalid format.
func hasWebPMagic(data []byte) bool {
	return len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP"
}

// ValidateArtworkImage decodes an untrusted image, rejects anything that is
// not a bounded JPEG/PNG/WebP raster (SVG and other active/executable
// content included), and re-encodes it so embedded metadata and trailing
// payloads are stripped before storage. The cache only ever stores
// JPEG/PNG: WebP input is re-encoded as JPEG, or as PNG when it carries
// non-opaque alpha. Dimensions are checked from the header (DecodeConfig)
// before any full decode, so a small file cannot force an oversized
// allocation; the same byte/pixel bounds apply to every format.
func ValidateArtworkImage(data []byte) (encoded []byte, contentType string, width, height int, err error) {
	if len(data) == 0 || len(data) > maxArtworkBytes {
		return nil, "", 0, 0, errors.New("library: artwork size out of bounds")
	}
	// Decode WebP through x/image/webp directly rather than relying on
	// its image.RegisterFormat side effect, so the accepted formats stay
	// exactly the three handled here.
	isWebP := hasWebPMagic(data)
	var cfg image.Config
	format := ""
	if isWebP {
		cfg, err = webp.DecodeConfig(bytes.NewReader(data))
		format = "webp"
	} else {
		cfg, format, err = image.DecodeConfig(bytes.NewReader(data))
	}
	if err != nil || (format != "jpeg" && format != "png" && format != "webp") {
		return nil, "", 0, 0, errors.New("library: artwork must be JPEG, PNG or WebP")
	}
	if cfg.Width < 8 || cfg.Height < 8 || cfg.Width > 4096 || cfg.Height > 4096 ||
		int64(cfg.Width)*int64(cfg.Height) > maxArtworkPixels {
		return nil, "", 0, 0, errors.New("library: artwork dimensions out of bounds")
	}
	var img image.Image
	if isWebP {
		img, err = webp.Decode(bytes.NewReader(data))
	} else {
		img, _, err = image.Decode(bytes.NewReader(data))
	}
	if err != nil || img.Bounds().Dx() != cfg.Width || img.Bounds().Dy() != cfg.Height {
		return nil, "", 0, 0, errors.New("library: artwork does not decode")
	}
	opaque := true
	if o, ok := img.(interface{ Opaque() bool }); ok {
		opaque = o.Opaque()
	} else if isWebP {
		// Unknown WebP pixel type: preserve any alpha via PNG rather
		// than silently flattening it into JPEG.
		opaque = false
	}
	var buf bytes.Buffer
	if format == "png" || (isWebP && !opaque) {
		if err := png.Encode(&buf, img); err != nil {
			return nil, "", 0, 0, err
		}
		return buf.Bytes(), "image/png", cfg.Width, cfg.Height, nil
	}
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		return nil, "", 0, 0, err
	}
	return buf.Bytes(), "image/jpeg", cfg.Width, cfg.Height, nil
}

func (i *Index) artworkDir() (string, error) {
	dir := filepath.Join(i.dir, "artwork")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return "", errors.New("library: artwork directory must be private")
	}
	return dir, nil
}

// StoreArtwork validates, re-encodes and caches one image under /data. The
// first image for a title/kind becomes the selection automatically.
func (i *Index) StoreArtwork(ctx context.Context, titleID, kind, provider, providerRef string, data []byte) (Artwork, error) {
	titleID = strings.ToUpper(titleID)
	if !validTitleID(titleID) || !validArtworkKind(kind) {
		return Artwork{}, errors.New("library: invalid artwork target")
	}
	encoded, contentType, width, height, err := ValidateArtworkImage(data)
	if err != nil {
		return Artwork{}, err
	}
	sum := fmt.Sprintf("%x", sha256.Sum256(encoded))
	ext := ".jpg"
	if contentType == "image/png" {
		ext = ".png"
	}
	fileName := sum + ext
	dir, err := i.artworkDir()
	if err != nil {
		return Artwork{}, err
	}
	path := filepath.Join(dir, fileName)
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		tmp, err := os.CreateTemp(dir, ".artwork-*")
		if err != nil {
			return Artwork{}, err
		}
		tmpName := tmp.Name()
		defer os.Remove(tmpName)
		if err := tmp.Chmod(0600); err != nil {
			tmp.Close()
			return Artwork{}, err
		}
		if _, err := tmp.Write(encoded); err != nil {
			tmp.Close()
			return Artwork{}, err
		}
		if err := tmp.Close(); err != nil {
			return Artwork{}, err
		}
		if err := os.Rename(tmpName, path); err != nil {
			return Artwork{}, err
		}
	} else if err != nil {
		return Artwork{}, err
	}
	now := time.Now().UnixMilli()
	_, err = i.db.ExecContext(ctx, `INSERT INTO artwork(title_id,kind,provider,provider_ref,content_type,size,sha256,width,height,file_name,selected,created_ms,fetched_ms)
	 VALUES(?,?,?,?,?,?,?,?,?,?,0,?,?)
	 ON CONFLICT(title_id,kind,sha256) DO UPDATE SET provider=CASE WHEN artwork.provider='local' THEN artwork.provider ELSE excluded.provider END,provider_ref=CASE WHEN artwork.provider='local' THEN artwork.provider_ref ELSE excluded.provider_ref END,fetched_ms=excluded.fetched_ms`,
		titleID, kind, cleanField(provider, 64), cleanField(providerRef, 256), contentType,
		len(encoded), sum, width, height, fileName, now, now)
	if err != nil {
		return Artwork{}, err
	}
	// Auto-select when nothing is selected for this title/kind yet.
	if _, err := i.db.ExecContext(ctx, `UPDATE artwork SET selected=1 WHERE title_id=? AND kind=? AND sha256=?
	 AND NOT EXISTS(SELECT 1 FROM artwork WHERE title_id=? AND kind=? AND selected=1)`,
		titleID, kind, sum, titleID, kind); err != nil {
		return Artwork{}, err
	}
	if err := i.PruneArtwork(ctx); err != nil {
		return Artwork{}, err
	}
	arts, err := i.ListArtwork(ctx, titleID)
	if err != nil {
		return Artwork{}, err
	}
	for _, a := range arts {
		if a.Kind == kind && a.SHA256 == sum {
			return a, nil
		}
	}
	return Artwork{}, errors.New("library: artwork was pruned by cache limit")
}

const artworkColumns = `id,title_id,kind,provider,provider_ref,content_type,size,sha256,width,height,file_name,selected,created_ms,fetched_ms`

func scanArtwork(rows *sql.Rows) (Artwork, error) {
	var a Artwork
	err := rows.Scan(&a.ID, &a.TitleID, &a.Kind, &a.Provider, &a.ProviderRef, &a.ContentType,
		&a.Size, &a.SHA256, &a.Width, &a.Height, &a.fileName, &a.Selected, &a.CreatedMS, &a.FetchedMS)
	return a, err
}

func (i *Index) ListArtwork(ctx context.Context, titleID string) ([]Artwork, error) {
	titleID = strings.ToUpper(titleID)
	if !validTitleID(titleID) {
		return nil, errors.New("library: invalid title ID")
	}
	rows, err := i.db.QueryContext(ctx,
		"SELECT "+artworkColumns+" FROM artwork WHERE title_id=? ORDER BY kind,selected DESC,created_ms DESC", titleID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Artwork{}
	for rows.Next() {
		a, err := scanArtwork(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// SelectedArtworkMap maps titleID -> kind -> artwork ID.
func (i *Index) SelectedArtworkMap(ctx context.Context) (map[string]map[string]int64, error) {
	return i.selectedArtwork(ctx)
}

// selectedArtwork maps titleID -> kind -> artwork ID for group cards.
func (i *Index) selectedArtwork(ctx context.Context) (map[string]map[string]int64, error) {
	rows, err := i.db.QueryContext(ctx, "SELECT title_id,kind,id FROM artwork WHERE selected=1")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[string]int64{}
	for rows.Next() {
		var titleID, kind string
		var id int64
		if err := rows.Scan(&titleID, &kind, &id); err != nil {
			return nil, err
		}
		if out[titleID] == nil {
			out[titleID] = map[string]int64{}
		}
		out[titleID][kind] = id
	}
	return out, rows.Err()
}

var artworkFileName = regexp.MustCompile(`^[0-9a-f]{64}\.(jpg|png)$`)

// ArtworkData returns cached bytes for local serving. Callers must have
// already authenticated the request; artwork is never fetched from or
// redirected to an external provider at serve time.
func (i *Index) ArtworkData(ctx context.Context, artworkID int64) (Artwork, []byte, error) {
	rows, err := i.db.QueryContext(ctx, "SELECT "+artworkColumns+" FROM artwork WHERE id=?", artworkID)
	if err != nil {
		return Artwork{}, nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return Artwork{}, nil, sql.ErrNoRows
	}
	a, err := scanArtwork(rows)
	if err != nil {
		return Artwork{}, nil, err
	}
	if err := rows.Close(); err != nil {
		return Artwork{}, nil, err
	}
	if !artworkFileName.MatchString(a.fileName) {
		return Artwork{}, nil, errors.New("library: unsafe artwork file name")
	}
	dir, err := i.artworkDir()
	if err != nil {
		return Artwork{}, nil, err
	}
	data, err := os.ReadFile(filepath.Join(dir, a.fileName))
	if err != nil {
		return Artwork{}, nil, err
	}
	if int64(len(data)) != a.Size || fmt.Sprintf("%x", sha256.Sum256(data)) != a.SHA256 {
		return Artwork{}, nil, errors.New("library: cached artwork failed integrity check")
	}
	return a, data, nil
}

func (i *Index) SelectArtwork(ctx context.Context, titleID string, artworkID int64) error {
	titleID = strings.ToUpper(titleID)
	if !validTitleID(titleID) || artworkID <= 0 {
		return errors.New("library: invalid artwork selection")
	}
	tx, err := i.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var kind string
	if err := tx.QueryRowContext(ctx, "SELECT kind FROM artwork WHERE id=? AND title_id=?", artworkID, titleID).Scan(&kind); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE artwork SET selected=0 WHERE title_id=? AND kind=?", titleID, kind); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE artwork SET selected=1 WHERE id=?", artworkID); err != nil {
		return err
	}
	return tx.Commit()
}

// InvalidateArtwork drops cached artwork for a title (optionally one kind),
// deleting files no longer referenced by any row.
func (i *Index) InvalidateArtwork(ctx context.Context, titleID, kind string) (int, error) {
	titleID = strings.ToUpper(titleID)
	if !validTitleID(titleID) || (kind != "" && !validArtworkKind(kind)) {
		return 0, errors.New("library: invalid artwork invalidation")
	}
	rows, err := i.db.QueryContext(ctx,
		"SELECT DISTINCT file_name FROM artwork WHERE title_id=? AND (?='' OR kind=?)", titleID, kind, kind)
	if err != nil {
		return 0, err
	}
	var files []string
	for rows.Next() {
		var f string
		if err := rows.Scan(&f); err != nil {
			rows.Close()
			return 0, err
		}
		files = append(files, f)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	res, err := i.db.ExecContext(ctx, "DELETE FROM artwork WHERE title_id=? AND (?='' OR kind=?)", titleID, kind, kind)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	i.removeUnreferencedArtwork(ctx, files)
	return int(n), nil
}

func (i *Index) removeUnreferencedArtwork(ctx context.Context, files []string) {
	dir, err := i.artworkDir()
	if err != nil {
		return
	}
	for _, f := range files {
		if !artworkFileName.MatchString(f) {
			continue
		}
		var refs int
		if err := i.db.QueryRowContext(ctx, "SELECT count(*) FROM artwork WHERE file_name=?", f).Scan(&refs); err == nil && refs == 0 {
			_ = os.Remove(filepath.Join(dir, f))
		}
	}
}

// PruneArtwork enforces the cache size limit, evicting oldest unselected
// artwork first and only then oldest selected artwork.
func (i *Index) PruneArtwork(ctx context.Context) error {
	limit, err := i.ArtworkCacheLimit(ctx)
	if err != nil {
		return err
	}
	for {
		var total int64
		if err := i.db.QueryRowContext(ctx,
			"SELECT coalesce(sum(size),0) FROM (SELECT DISTINCT file_name,size FROM artwork)").Scan(&total); err != nil {
			return err
		}
		if total <= limit {
			return nil
		}
		var victimID int64
		var fileName string
		err := i.db.QueryRowContext(ctx,
			"SELECT id,file_name FROM artwork ORDER BY selected ASC,created_ms ASC,id ASC LIMIT 1").Scan(&victimID, &fileName)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := i.db.ExecContext(ctx, "DELETE FROM artwork WHERE id=?", victimID); err != nil {
			return err
		}
		i.removeUnreferencedArtwork(ctx, []string{fileName})
	}
}

// ArtworkCacheStats reports cached bytes (distinct files) and row count.
func (i *Index) ArtworkCacheStats(ctx context.Context) (bytesUsed int64, entries int, err error) {
	err = i.db.QueryRowContext(ctx, `SELECT
	 coalesce((SELECT sum(size) FROM (SELECT DISTINCT file_name,size FROM artwork)),0),
	 (SELECT count(*) FROM artwork)`).Scan(&bytesUsed, &entries)
	return bytesUsed, entries, err
}

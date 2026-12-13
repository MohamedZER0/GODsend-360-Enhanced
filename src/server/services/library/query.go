package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
)

// Catalog is an internal, read-only view. Items include private paths and
// profile-associated records, so callers must enforce access controls.
type Catalog interface {
	Query(context.Context, Filter) (Page, error)
	Game(context.Context, string) (Game, error)
	Stats(context.Context) (Statistics, error)
}

var _ Catalog = (*Index)(nil)

// Filter selects present packages by default. Missing selects only tombstones.
// Search is a literal substring. SQLite folds ASCII case only.
type Filter struct {
	Search, Kind, ContentType, TitleID, Format, Validation string
	Sort                                                   string // path (default), name, size, title_id, kind, validation
	Desc, Missing                                          bool
	Limit, Offset                                          int
}

type Page struct {
	Items []Item
	Total int
}

func (i *Index) Query(ctx context.Context, f Filter) (Page, error) {
	if f.Limit == 0 {
		f.Limit = 50
	}
	if f.Limit < 1 || f.Limit > 500 || f.Offset < 0 {
		return Page{}, errors.New("library: invalid page bounds")
	}
	switch f.Sort {
	case "":
		f.Sort = "path"
	case "name", "path", "size", "title_id", "kind", "validation":
	default:
		return Page{}, errors.New("library: invalid sort key")
	}
	order := f.Sort
	if f.Desc {
		order += " DESC"
	}
	// The count and page must describe the same committed generation, even
	// when the scanner publishes during a page request.
	where := " FROM packages WHERE missing=?"
	args := []any{f.Missing}
	add := func(predicate, value string) {
		if value != "" {
			where += " AND " + predicate
			args = append(args, value)
		}
	}
	add("kind=?", strings.ToLower(f.Kind))
	add("title_id=?", strings.ToUpper(f.TitleID))
	add("json_extract(body,'$.ContentType')=?", strings.ToUpper(f.ContentType))
	add("format=?", strings.ToUpper(f.Format))
	if f.Validation == "duplicate-candidate" {
		where += " AND duplicate=1"
	} else {
		add("validation=?", f.Validation)
	}
	if f.Search != "" {
		where += " AND (instr(lower(name),lower(?)) OR instr(lower(path),lower(?)) OR instr(lower(title_id),lower(?)))"
		args = append(args, f.Search, f.Search, f.Search)
	}
	tx, err := i.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Page{}, err
	}
	defer tx.Rollback()
	var p Page
	if err = tx.QueryRowContext(ctx, "SELECT count(*)"+where, args...).Scan(&p.Total); err != nil {
		return Page{}, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT body"+where+" ORDER BY "+order+",id LIMIT ? OFFSET ?", append(args, f.Limit, f.Offset)...)
	if err != nil {
		return Page{}, err
	}
	p.Items, err = readItems(rows)
	if err != nil {
		return Page{}, err
	}
	return p, tx.Commit()
}

func readItems(rows *sql.Rows) ([]Item, error) {
	defer rows.Close()
	items := []Item{}
	for rows.Next() {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		var item Item
		if err := json.Unmarshal(data, &item); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

type Statistics struct {
	Packages, Titles, Duplicates, Incomplete, Missing int
	Bytes                                             int64
	ByKind                                            map[string]int
}

// Stats excludes missing packages from all metrics except Missing. Titles
// counts distinct known Title IDs, including titles with only related content.
func (i *Index) Stats(ctx context.Context) (Statistics, error) {
	var s Statistics
	var counts []byte
	err := i.db.QueryRowContext(ctx, `
 SELECT count(*) FILTER(WHERE missing=0),
 count(DISTINCT nullif(title_id,'')) FILTER(WHERE missing=0),
 count(*) FILTER(WHERE missing=0 AND duplicate=1),
 count(*) FILTER(WHERE missing=0 AND validation='incomplete'),
 count(*) FILTER(WHERE missing=1),
 coalesce(sum(size) FILTER(WHERE missing=0),0),
 (SELECT json_group_object(kind,n) FROM
   (SELECT kind,count(*) AS n FROM packages WHERE missing=0 GROUP BY kind))
 FROM packages`).Scan(&s.Packages, &s.Titles, &s.Duplicates, &s.Incomplete, &s.Missing, &s.Bytes, &counts)
	if err != nil {
		return Statistics{}, err
	}
	err = json.Unmarshal(counts, &s.ByKind)
	return s, err
}

type Game struct {
	TitleID        string
	Bases, Related []Item
	// Sorted, distinct nonzero versions across this title. Never used to
	// select an update: Media ID and edition may differ.
	UpdateVersions []uint32
	Matches        []UpdateMatch
}

type UpdateMatch struct {
	BaseID, UpdateID int64
	Compatibility    string
	Reason           string
}

func baseKind(kind string) bool {
	switch kind {
	case "god", "iso", "xex", "installed-game", "xbla", "xblig", "xbox-title", "xbox360-title", "demo":
		return true
	}
	return false
}

// Game keeps each physical edition, disc and add-on distinct. A missing
// Title ID must never group unrelated unidentified packages together.
func (i *Index) Game(ctx context.Context, titleID string) (Game, error) {
	titleID = strings.ToUpper(titleID)
	if !id.MatchString(titleID) || titleID == "00000000" {
		return Game{}, errors.New("library: invalid title ID")
	}
	rows, err := i.db.QueryContext(ctx, "SELECT body FROM packages WHERE missing=0 AND title_id=? ORDER BY path", titleID)
	if err != nil {
		return Game{}, err
	}
	items, err := readItems(rows)
	if err != nil {
		return Game{}, err
	}
	if len(items) == 0 {
		return Game{}, sql.ErrNoRows
	}
	g := Game{TitleID: titleID}
	versions := map[uint32]bool{}
	for _, it := range items {
		if baseKind(it.Kind) {
			g.Bases = append(g.Bases, it)
		} else {
			g.Related = append(g.Related, it)
		}
	}
	for _, update := range g.Related {
		if update.Kind != "update" {
			continue
		}
		if update.UpdateConfirmed && update.Version != 0 && trustedMetadata(update) {
			versions[update.Version] = true
		}
		// Reject pathological Cartesian products from untrusted metadata.
		// Callers can still page through the individual records with Query.
		if len(g.Bases) > 100000-len(g.Matches) {
			return Game{}, errors.New("library: too many update pairs for one title")
		}
		for _, base := range g.Bases {
			if err := ctx.Err(); err != nil {
				return Game{}, err
			}
			status, reason := compatibility(base, update)
			g.Matches = append(g.Matches, UpdateMatch{base.ID, update.ID, status, reason})
		}
	}
	for version := range versions {
		g.UpdateVersions = append(g.UpdateVersions, version)
	}
	slices.Sort(g.UpdateVersions)
	return g, nil
}

func trustedMetadata(it Item) bool {
	if slices.Contains(it.Issues, "type-conflict") || slices.Contains(it.Issues, "title-conflict") {
		return false
	}
	switch it.Validation {
	case "metadata-validated", "integrity-verified", "duplicate-candidate":
		return true
	}
	return false
}

func knownID(value string) bool {
	return id.MatchString(value) && value != "00000000" && value != "FFFFFFFF"
}

// A compatible result is a metadata match only, never approval to install.
func compatibility(base, update Item) (string, string) {
	switch {
	case !update.UpdateConfirmed:
		return "unknown", "unconfirmed installer"
	case !trustedMetadata(update) || !trustedMetadata(base):
		return "unknown", "unvalidated metadata"
	case !knownID(base.TitleID) || !knownID(update.TitleID):
		return "unknown", "missing title ID"
	case base.TitleID != update.TitleID:
		return "incompatible", "title ID mismatch"
	case knownID(base.MediaID) && knownID(update.MediaID) && base.MediaID != update.MediaID:
		return "incompatible", "media ID mismatch"
	case base.Version != 0 && update.BaseVersion != 0 && base.Version != update.BaseVersion:
		return "incompatible", "base version mismatch"
	case !knownID(base.MediaID) || !knownID(update.MediaID):
		return "unknown", "missing media ID"
	case base.Version == 0 || update.BaseVersion == 0 || update.Version == 0:
		return "unknown", "missing version"
	case update.Version <= base.Version:
		return "unknown", "no newer version"
	default:
		return "compatible", "title, media and base version match"
	}
}

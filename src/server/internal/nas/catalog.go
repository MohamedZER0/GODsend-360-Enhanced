package nas

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"godsend/services/library"
)

type statsDTO struct {
	Packages          int            `json:"packages"`
	Titles            int            `json:"titles"`
	PlayableTitles    int            `json:"playableTitles"`
	RelatedOnlyTitles int            `json:"relatedOnlyTitles"`
	Editions          int            `json:"editions"`
	UnknownPackages   int            `json:"unknownPackages"`
	Bytes             int64          `json:"bytes"`
	Duplicates        int            `json:"duplicates"`
	Incomplete        int            `json:"incomplete"`
	Invalid           int            `json:"invalid"`
	Missing           int            `json:"missing"`
	ByKind            map[string]int `json:"byKind"`
}

func publicStats(ctx context.Context, idx *library.Index) (statsDTO, error) {
	s, err := idx.BrowseStats(ctx)
	return statsDTO{
		Packages: s.Packages, Titles: s.Titles, PlayableTitles: s.PlayableTitles,
		RelatedOnlyTitles: s.RelatedOnlyTitles, Editions: s.Editions,
		UnknownPackages: s.UnknownPackages, Bytes: s.Bytes, Duplicates: s.Duplicates,
		Incomplete: s.Incomplete, Invalid: s.Invalid, Missing: s.Missing, ByKind: s.ByKind,
	}, err
}

// Explicit projections prevent paths, internal fingerprints and future index
// fields from accidentally becoming part of the browser API.
type packageDTO struct {
	ID               int64    `json:"id"`
	Name             string   `json:"name"` // effective display name
	OriginalName     string   `json:"originalName"`
	CanonicalTitle   string   `json:"canonicalTitle,omitempty"`
	UserTitle        string   `json:"userTitle,omitempty"`
	MetadataProvider string   `json:"metadataProvider,omitempty"`
	CoverArtworkID   int64    `json:"coverArtworkId,omitempty"`
	Kind             string   `json:"kind"`
	ContentType      string   `json:"contentType"`
	TitleID          string   `json:"titleId"`
	MediaID          string   `json:"mediaId"`
	ContentID        string   `json:"contentId"`
	TitleHint        string   `json:"titleHint"`
	TypeHint         string   `json:"typeHint"`
	Publisher        string   `json:"publisher"`
	Format           string   `json:"format"`
	Validation       string   `json:"validation"`
	Disc             uint8    `json:"disc"`
	Discs            uint8    `json:"discs"`
	Version          uint32   `json:"version"`
	BaseVersion      uint32   `json:"baseVersion"`
	TUNumber         uint32   `json:"tuNumber"`
	Size             int64    `json:"size"`
	ModifiedAt       string   `json:"modifiedAt"`
	Issues           []string `json:"issues"`
	LegacyCache      bool     `json:"legacyCache"`
	UpdateConfirmed  bool     `json:"updateConfirmed"`
	Missing          bool     `json:"missing"`
}

type pageDTO struct {
	Items []packageDTO `json:"items"`
	Total int          `json:"total"`
}

type matchDTO struct {
	BaseID        int64  `json:"baseId"`
	UpdateID      int64  `json:"updateId"`
	Compatibility string `json:"compatibility"`
	Reason        string `json:"reason"`
}

type gameDTO struct {
	TitleID          string       `json:"titleId"`
	Name             string       `json:"name"`
	OriginalName     string       `json:"originalName"`
	CanonicalTitle   string       `json:"canonicalTitle,omitempty"`
	UserTitle        string       `json:"userTitle,omitempty"`
	Description      string       `json:"description,omitempty"`
	Publisher        string       `json:"publisher,omitempty"`
	Developer        string       `json:"developer,omitempty"`
	ReleaseDate      string       `json:"releaseDate,omitempty"`
	Region           string       `json:"region,omitempty"`
	Edition          string       `json:"edition,omitempty"`
	MetadataProvider string       `json:"metadataProvider,omitempty"`
	Bases            []packageDTO `json:"bases"`
	Related          []packageDTO `json:"related"`
	Matches          []matchDTO   `json:"matches"`
	UpdateVersions   []uint32     `json:"updateVersions"`
	Editions         []groupDTO   `json:"editions"`
	Artwork          []artworkDTO `json:"artwork"`
}

func displayText(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s))
}

// projector carries Phase 5A overlays so DTO names resolve user correction,
// then provider canonical title, then cleaned scanned name. The scanned
// original is always exposed separately and never rewritten.
type projector struct {
	meta      map[string]library.TitleMetadata
	pkgTitles map[int64]string
	selected  map[string]map[string]int64
}

func loadProjector(ctx context.Context, idx *library.Index) (projector, error) {
	meta, err := idx.AllTitleMetadata(ctx)
	if err != nil {
		return projector{}, err
	}
	pkgTitles, err := idx.PackageUserTitles(ctx)
	if err != nil {
		return projector{}, err
	}
	selected, err := idx.SelectedArtworkMap(ctx)
	if err != nil {
		return projector{}, err
	}
	return projector{meta, pkgTitles, selected}, nil
}

func (pr projector) project(it library.Item, missing bool) packageDTO {
	original := displayText(it.Name)
	m := pr.meta[it.TitleID]
	name := pr.pkgTitles[it.ID]
	if name == "" {
		name = m.EffectiveTitle(original)
	}
	name = displayText(name)
	if name == "" {
		name = fmt.Sprintf("%s #%d", it.Kind, it.ID)
	}
	p := packageDTO{
		ID: it.ID, Name: name, OriginalName: original,
		CanonicalTitle: displayText(m.CanonicalTitle), UserTitle: displayText(m.UserTitle),
		MetadataProvider: m.Provider,
		Kind:             it.Kind, ContentType: it.ContentType,
		TitleID: it.TitleID, MediaID: it.MediaID, ContentID: it.ContentID,
		TitleHint: it.TitleHint, TypeHint: it.TypeHint,
		Publisher: displayText(it.Publisher), Format: it.Format, Validation: it.Validation,
		Disc: it.Disc, Discs: it.Discs, Version: it.Version, BaseVersion: it.BaseVersion, TUNumber: it.TUNumber,
		Size: it.Size, Issues: append([]string{}, it.Issues...), LegacyCache: it.LegacyCache,
		UpdateConfirmed: it.UpdateConfirmed, Missing: missing,
	}
	if it.ModifiedNS != 0 {
		p.ModifiedAt = time.Unix(0, it.ModifiedNS).UTC().Format(time.RFC3339Nano)
	}
	if sel := pr.selected[it.TitleID]; sel != nil {
		p.CoverArtworkID = sel["cover"]
	}
	return p
}

func (pr projector) projectAll(items []library.Item, missing bool) []packageDTO {
	out := make([]packageDTO, len(items))
	for i, it := range items {
		out[i] = pr.project(it, missing)
	}
	return out
}

var hexTitle = regexp.MustCompile("^[0-9a-fA-F]{8}$")

func catalogFilter(raw string) (library.Filter, bool) {
	var f library.Filter
	q, err := url.ParseQuery(raw)
	if err != nil {
		return f, false
	}
	for key, values := range q {
		v := values[0]
		if len(values) != 1 || len(v) > 512 || !utf8.ValidString(v) || strings.IndexFunc(v, unicode.IsControl) >= 0 {
			return f, false
		}
		switch key {
		case "search":
			f.Search = strings.TrimSpace(v)
		case "kind":
			f.Kind = v
		case "contentType", "titleId":
			if v != "" && !hexTitle.MatchString(v) {
				return f, false
			}
			if key == "titleId" {
				f.TitleID = v
			} else {
				f.ContentType = v
			}
		case "format":
			f.Format = v
		case "validation":
			f.Validation = v
		case "sort":
			switch v {
			case "", "name", "size", "kind", "title_id", "validation", "id":
				f.Sort = v
			default:
				return f, false
			}
		case "desc", "missing":
			if v != "true" && v != "false" {
				return f, false
			}
			if key == "desc" {
				f.Desc = v == "true"
			} else {
				f.Missing = v == "true"
			}
		case "limit", "offset":
			n, err := strconv.ParseUint(v, 10, 31)
			if err != nil {
				return f, false
			}
			if key == "limit" {
				if n == 0 || n > 500 {
					return f, false
				}
				f.Limit = int(n)
			} else {
				f.Offset = int(n)
			}
		default:
			return f, false
		}
	}
	return f, true
}

func catalogError(w http.ResponseWriter, err error) {
	if errors.Is(err, sql.ErrNoRows) {
		fail(w, 404, "not_found")
		return
	}
	fail(w, 500, "catalog_unavailable")
}

// The parent mux is protected by the NAS authentication middleware.
func registerCatalog(mux *http.ServeMux, idx *library.Index) {
	const base = "/api/v1/library"
	list := func(issues bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			f, ok := catalogFilter(r.URL.RawQuery)
			if !ok {
				fail(w, 400, "invalid_filter")
				return
			}
			f.IssuesOnly = issues
			p, err := idx.Browse(r.Context(), f)
			if err != nil {
				catalogError(w, err)
				return
			}
			pr, err := loadProjector(r.Context(), idx)
			if err != nil {
				catalogError(w, err)
				return
			}
			respond(w, 200, pageDTO{pr.projectAll(p.Items, f.Missing), p.Total})
		}
	}
	mux.HandleFunc("GET "+base, list(false))
	mux.HandleFunc("GET "+base+"/issues", list(true))
	mux.HandleFunc("GET "+base+"/statistics", func(w http.ResponseWriter, r *http.Request) {
		s, err := publicStats(r.Context(), idx)
		if err != nil {
			catalogError(w, err)
			return
		}
		respond(w, 200, s)
	})
	mux.HandleFunc("GET "+base+"/packages/{id}", func(w http.ResponseWriter, r *http.Request) {
		n, err := strconv.ParseUint(r.PathValue("id"), 10, 63)
		if err != nil || n == 0 {
			fail(w, 400, "invalid_id")
			return
		}
		it, missing, err := idx.BrowsePackage(r.Context(), int64(n))
		if err != nil {
			catalogError(w, err)
			return
		}
		pr, err := loadProjector(r.Context(), idx)
		if err != nil {
			catalogError(w, err)
			return
		}
		respond(w, 200, pr.project(it, missing))
	})
	mux.HandleFunc("GET "+base+"/games/{titleId}", func(w http.ResponseWriter, r *http.Request) {
		title := r.PathValue("titleId")
		if !hexTitle.MatchString(title) || title == "00000000" {
			fail(w, 400, "invalid_title")
			return
		}
		g, err := idx.BrowseGame(r.Context(), title)
		if err != nil {
			catalogError(w, err)
			return
		}
		pr, err := loadProjector(r.Context(), idx)
		if err != nil {
			catalogError(w, err)
			return
		}
		meta, _, err := idx.TitleMetadata(r.Context(), g.TitleID)
		if err != nil {
			catalogError(w, err)
			return
		}
		editions, err := idx.BrowseTitleGroups(r.Context(), g.TitleID)
		if err != nil {
			catalogError(w, err)
			return
		}
		artwork, err := idx.ListArtwork(r.Context(), g.TitleID)
		if err != nil {
			catalogError(w, err)
			return
		}
		out := gameDTO{
			TitleID: g.TitleID, Bases: pr.projectAll(g.Bases, false),
			Related:        pr.projectAll(g.Related, false),
			Matches:        make([]matchDTO, len(g.Matches)),
			UpdateVersions: append([]uint32{}, g.UpdateVersions...),
			CanonicalTitle: displayText(meta.CanonicalTitle), UserTitle: displayText(meta.UserTitle),
			Description: displayText(meta.Description), Publisher: displayText(meta.Publisher),
			Developer: displayText(meta.Developer), ReleaseDate: meta.ReleaseDate,
			Region: meta.Region, Edition: meta.Edition, MetadataProvider: meta.Provider,
			Editions: projectGroups(pr, editions), Artwork: projectArtwork(artwork),
		}
		if len(out.Bases) > 0 {
			out.OriginalName = out.Bases[0].OriginalName
			out.Name = out.Bases[0].Name
		} else if len(out.Related) > 0 {
			out.OriginalName = out.Related[0].OriginalName
			out.Name = out.Related[0].Name
		}
		if out.Publisher == "" && len(g.Bases) > 0 {
			out.Publisher = displayText(g.Bases[0].Publisher)
		}
		for i, m := range g.Matches {
			out.Matches[i] = matchDTO{m.BaseID, m.UpdateID, m.Compatibility, m.Reason}
		}
		respond(w, 200, out)
	})
	registerLibraryTools(mux, idx)
}

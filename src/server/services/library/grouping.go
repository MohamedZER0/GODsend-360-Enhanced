package library

import (
	"context"
	"crypto/sha256"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// Phase 5A logical game grouping. Physical packages keep their identity;
// grouping is a presentation layer derived from authoritative Title ID plus
// edition evidence (cleaned name, region tag, publisher). Editions that
// cannot be told apart reliably stay separate and are flagged ambiguous
// rather than merged on Title ID alone.

var (
	discSuffix   = regexp.MustCompile(`(?i)[\s\-–—_]*[\(\[]?\s*(disc|disk|cd)\s*([0-9]+)(?:\s*(?:of|/)\s*[0-9]+)?\s*[\)\]]?\s*$`)
	tagSuffix    = regexp.MustCompile(`(?i)\s*[\(\[]\s*(usa|eur|europe|pal|ntsc(?:-[a-z]+)?|jpn|japan|asia|kor|korea|aus|uk|us|eu|world|god|xbla|xblig|demo|trial|en|fr|de|es|it|pt|nl|ja|ko|zh(?:-[a-z]+)?|multi[0-9]*|[a-z]{2}(?:,[a-z]{2})+|rev\s*[0-9]+|v[0-9][^\)\]]*|xbox\s*360|xbox)\s*[\)\]]\s*$`)
	regionTag    = regexp.MustCompile(`(?i)[\(\[]\s*(usa|eur|europe|pal|ntsc(?:-[a-z]+)?|jpn|japan|asia|kor|korea|aus|uk|us|eu|world)\s*[\)\]]`)
	spaceRun     = regexp.MustCompile(`\s+`)
	trailingJunk = regexp.MustCompile(`[\s\-–—_·:;,]+$`)
)

// CleanDisplayName strips nonstandard packaging suffixes (disc markers,
// region/language/format tags) for display and grouping. The original
// package name is always preserved separately; this never rewrites source
// metadata or filenames.
func CleanDisplayName(name string) string {
	s := strings.TrimSpace(name)
	for {
		before := s
		s = discSuffix.ReplaceAllString(s, "")
		s = tagSuffix.ReplaceAllString(s, "")
		s = strings.TrimRight(s, "™®©")
		s = trailingJunk.ReplaceAllString(strings.TrimSpace(s), "")
		if s == before {
			break
		}
	}
	return spaceRun.ReplaceAllString(strings.TrimSpace(s), " ")
}

// ExtractRegion returns a normalized region label from packaging tags, or "".
func ExtractRegion(name string) string {
	m := regionTag.FindStringSubmatch(name)
	if m == nil {
		return ""
	}
	switch strings.ToUpper(m[1]) {
	case "USA", "US", "NTSC", "NTSC-U":
		return "NTSC-U"
	case "EUR", "EUROPE", "EU", "PAL", "UK", "AUS":
		return "PAL"
	case "JPN", "JAPAN", "NTSC-J":
		return "NTSC-J"
	case "KOR", "KOREA":
		return "Korea"
	case "ASIA":
		return "Asia"
	case "WORLD":
		return "World"
	}
	return strings.ToUpper(m[1])
}

// Group is one logical edition of a title: one main card in Games mode.
type Group struct {
	Key                 string // stable opaque edition key within the title
	TitleID             string
	Name                string // effective display name
	OriginalName        string // representative scanned package name
	CanonicalTitle      string
	UserTitle           string
	Edition             string // region/edition label when known
	Region              string
	Publisher           string
	Ambiguous           bool
	Ambiguity           []string
	Discs               []Item // physical base packages, disc order
	DiscCount           int    // distinct discs present
	TotalDiscs          int    // declared total, 0 when unknown
	MissingDiscs        []int
	Incomplete          bool
	Size                int64 // combined physical size of discs
	Formats             []string
	Kinds               []string
	DLCCount            int
	TitleUpdateCount    int
	RelatedCount        int
	RelatedShared       bool // related counts are title-level, shared across editions
	CoverArtworkID      int64
	BackgroundArtworkID int64
	BannerArtworkID     int64
	IconArtworkID       int64
	Metadata            TitleMetadata
}

type GroupFilter struct {
	Search string
	Sort   string // name (default), size, discs
	Desc   bool
	Limit  int
	Offset int
	// Collection restricts Games mode to one Packages-mode collection:
	// "" or "all" (every base kind), or a single base kind "god", "iso",
	// "xex" or "xbla" (case-insensitive; "games" is accepted as "all").
	// A group appears only through base packages of that kind, and its
	// discs, size and disc counts describe those packages only, mirroring
	// Packages mode. Related content (DLC, updates) stays title-level.
	Collection string
}

// NormalizeCollection validates a collection filter value and returns its
// canonical form: "all", "god", "iso", "xex" or "xbla".
func NormalizeCollection(value string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "all", "games":
		return "all", true
	case "god", "iso", "xex", "xbla":
		return strings.ToLower(strings.TrimSpace(value)), true
	}
	return "", false
}

type GroupPage struct {
	Groups []Group
	Total  int
}

func editionKey(it Item) string {
	clean := strings.ToLower(CleanDisplayName(it.Name))
	region := ExtractRegion(it.Name)
	if clean == "" {
		if knownID(it.MediaID) {
			return "media:" + it.MediaID
		}
		return "unnamed"
	}
	return clean + "|" + region
}

// groupItems clusters visible present packages into logical editions and
// computes title-level related counts. Related content (DLC, updates, …)
// attaches to the title, never to a guessed edition.
func groupItems(items []Item, meta map[string]TitleMetadata, selected map[string]map[string]int64) []Group {
	type titleBucket struct {
		clusters map[string][]Item
		order    []string
		dlc, tu  int
		related  int
	}
	titles := map[string]*titleBucket{}
	var titleOrder []string
	for _, it := range items {
		if !knownID(it.TitleID) {
			continue // unknown IDs never group
		}
		b := titles[it.TitleID]
		if b == nil {
			b = &titleBucket{clusters: map[string][]Item{}}
			titles[it.TitleID] = b
			titleOrder = append(titleOrder, it.TitleID)
		}
		if baseKind(it.Kind) {
			k := editionKey(it)
			if _, ok := b.clusters[k]; !ok {
				b.order = append(b.order, k)
			}
			b.clusters[k] = append(b.clusters[k], it)
		} else {
			b.related++
			switch it.Kind {
			case "dlc":
				b.dlc++
			case "update":
				b.tu++
			}
		}
	}
	groups := []Group{}
	for _, titleID := range titleOrder {
		b := titles[titleID]
		if len(b.clusters) == 0 {
			continue // related-only title: counted in stats, no game card
		}
		m := meta[titleID]
		m.TitleID = titleID
		for _, key := range b.order {
			discs := b.clusters[key]
			sort.SliceStable(discs, func(a, c int) bool {
				if discs[a].Disc != discs[c].Disc {
					return discs[a].Disc < discs[c].Disc
				}
				return discs[a].ID < discs[c].ID
			})
			g := Group{
				TitleID: titleID, Metadata: m,
				CanonicalTitle: m.CanonicalTitle, UserTitle: m.UserTitle,
				DLCCount: b.dlc, TitleUpdateCount: b.tu, RelatedCount: b.related,
				RelatedShared: len(b.clusters) > 1,
				Discs:         discs,
			}
			sum := sha256.Sum256([]byte(titleID + "\x00" + key))
			g.Key = fmt.Sprintf("%x", sum[:6])
			// Representative original name: most common scanned name.
			counts := map[string]int{}
			for _, d := range discs {
				counts[d.Name]++
				g.Size += d.Size
				if g.Publisher == "" {
					g.Publisher = d.Publisher
				}
				if !slices.Contains(g.Formats, d.Format) && d.Format != "" {
					g.Formats = append(g.Formats, d.Format)
				}
				if !slices.Contains(g.Kinds, d.Kind) {
					g.Kinds = append(g.Kinds, d.Kind)
				}
				if int(d.Discs) > g.TotalDiscs {
					g.TotalDiscs = int(d.Discs)
				}
				if g.Region == "" {
					g.Region = ExtractRegion(d.Name)
				}
			}
			best := -1
			for _, d := range discs {
				if counts[d.Name] > best {
					best = counts[d.Name]
					g.OriginalName = d.Name
				}
			}
			sort.Strings(g.Formats)
			sort.Strings(g.Kinds)
			g.Name = m.EffectiveTitle(g.OriginalName)
			if g.Name == "" {
				g.Name = "Title " + titleID
			}
			if m.Publisher != "" {
				g.Publisher = m.Publisher
			}
			if m.Region != "" && g.Region == "" {
				g.Region = m.Region
			}
			g.Edition = m.Edition
			if g.Edition == "" {
				g.Edition = g.Region
			}
			// Disc completeness and ambiguity evidence.
			present := map[int][]Item{}
			for _, d := range discs {
				if d.Disc > 0 {
					present[int(d.Disc)] = append(present[int(d.Disc)], d)
				}
			}
			if len(present) > 0 {
				g.DiscCount = len(present)
			} else {
				g.DiscCount = len(discs)
			}
			if g.TotalDiscs > 0 {
				for n := 1; n <= g.TotalDiscs; n++ {
					if _, ok := present[n]; !ok && len(present) > 0 {
						g.MissingDiscs = append(g.MissingDiscs, n)
					}
				}
				g.Incomplete = len(g.MissingDiscs) > 0
			}
			for n, same := range present {
				if len(same) > 1 {
					media := map[string]bool{}
					for _, d := range same {
						media[d.MediaID] = true
					}
					if len(media) > 1 {
						g.Ambiguity = append(g.Ambiguity,
							fmt.Sprintf("disc %d has multiple Media IDs", n))
					} else {
						g.Ambiguity = append(g.Ambiguity,
							fmt.Sprintf("disc %d appears more than once (possible duplicate)", n))
					}
				}
			}
			if len(b.clusters) > 1 {
				g.Ambiguity = append(g.Ambiguity,
					"multiple editions share this Title ID; kept separate")
			}
			if strings.HasPrefix(key, "unnamed") || strings.HasPrefix(key, "media:") {
				g.Ambiguity = append(g.Ambiguity, "edition could not be identified from package metadata")
			}
			sort.Strings(g.Ambiguity)
			g.Ambiguous = len(g.Ambiguity) > 0
			if sel := selected[titleID]; sel != nil {
				g.CoverArtworkID = sel["cover"]
				g.BackgroundArtworkID = sel["background"]
				g.BannerArtworkID = sel["banner"]
				g.IconArtworkID = sel["icon"]
			}
			groups = append(groups, g)
		}
	}
	return groups
}

// visibleItems loads present, non-sensitive packages through the same
// privacy filter as Browse, so grouping/counts never see private records.
func (i *Index) visibleItems(ctx context.Context) ([]Item, error) {
	rows, err := i.db.QueryContext(ctx, visible+"SELECT body FROM packages WHERE missing=0 ORDER BY id")
	if err != nil {
		return nil, err
	}
	return readItems(rows)
}

// BrowseGroups returns one page of logical game editions for Games mode.
func (i *Index) BrowseGroups(ctx context.Context, f GroupFilter) (GroupPage, error) {
	if f.Limit == 0 {
		f.Limit = 50
	}
	if f.Limit < 1 || f.Limit > 500 || f.Offset < 0 {
		return GroupPage{}, fmt.Errorf("library: invalid page bounds")
	}
	switch f.Sort {
	case "", "name", "size", "discs":
	default:
		return GroupPage{}, fmt.Errorf("library: invalid sort key")
	}
	collection, ok := NormalizeCollection(f.Collection)
	if !ok {
		return GroupPage{}, fmt.Errorf("library: invalid collection")
	}
	items, err := i.visibleItems(ctx)
	if err == nil && collection != "all" {
		// Filter base packages before grouping so a title whose only base
		// packages belong to another collection (e.g. XBLA in the GOD
		// collection) produces no card, and mixed-kind editions show only
		// this collection's discs. Related packages are kept so DLC/update
		// counts remain title-level, exactly as in the unfiltered view.
		items = slices.DeleteFunc(items, func(it Item) bool {
			return baseKind(it.Kind) && it.Kind != collection
		})
	}
	if err != nil {
		return GroupPage{}, err
	}
	meta, err := i.allTitleMetadata(ctx)
	if err != nil {
		return GroupPage{}, err
	}
	selected, err := i.selectedArtwork(ctx)
	if err != nil {
		return GroupPage{}, err
	}
	groups := groupItems(items, meta, selected)
	if f.Search != "" {
		needle := strings.ToLower(f.Search)
		groups = slices.DeleteFunc(groups, func(g Group) bool {
			hay := strings.ToLower(g.Name + "\x00" + g.OriginalName + "\x00" +
				g.CanonicalTitle + "\x00" + g.TitleID + "\x00" + g.Publisher)
			return !strings.Contains(hay, needle)
		})
	}
	sort.SliceStable(groups, func(a, b int) bool {
		less := false
		switch f.Sort {
		case "size":
			less = groups[a].Size < groups[b].Size
		case "discs":
			less = groups[a].DiscCount < groups[b].DiscCount
		default:
			less = strings.ToLower(groups[a].Name) < strings.ToLower(groups[b].Name)
		}
		if f.Desc {
			return !less && groups[a].Key != groups[b].Key
		}
		return less
	})
	total := len(groups)
	if f.Offset > total {
		return GroupPage{Groups: []Group{}, Total: total}, nil
	}
	end := min(f.Offset+f.Limit, total)
	return GroupPage{Groups: groups[f.Offset:end], Total: total}, nil
}

// BrowseTitleGroups returns every edition group for one title (game details).
func (i *Index) BrowseTitleGroups(ctx context.Context, titleID string) ([]Group, error) {
	titleID = strings.ToUpper(titleID)
	if !validTitleID(titleID) {
		return nil, fmt.Errorf("library: invalid title ID")
	}
	page, err := i.BrowseGroups(ctx, GroupFilter{Search: titleID, Limit: 500})
	if err != nil {
		return nil, err
	}
	out := []Group{}
	for _, g := range page.Groups {
		if g.TitleID == titleID {
			out = append(out, g)
		}
	}
	return out, nil
}

// logicalStats distinguishes playable titles, physical packages and titles
// represented only by related content (DLC/updates with no base game).
func logicalStats(items []Item, groups []Group) (playable, relatedOnly, editions, unknown int) {
	baseTitles := map[string]bool{}
	relatedTitles := map[string]bool{}
	for _, it := range items {
		if !knownID(it.TitleID) {
			unknown++
			continue
		}
		if baseKind(it.Kind) {
			baseTitles[it.TitleID] = true
		} else {
			relatedTitles[it.TitleID] = true
		}
	}
	playable = len(baseTitles)
	for t := range relatedTitles {
		if !baseTitles[t] {
			relatedOnly++
		}
	}
	return playable, relatedOnly, len(groups), unknown
}

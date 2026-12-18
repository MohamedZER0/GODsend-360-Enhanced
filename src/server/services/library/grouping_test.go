package library

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"math/rand"
	"strings"
	"testing"
	"unicode/utf16"
)

func TestCleanDisplayName(t *testing.T) {
	for in, want := range map[string]string{
		"Example Game (USA) (Disc 1)":    "Example Game",
		"Example Game - Disc 2":          "Example Game",
		"Example Game (PAL) [En,Fr]":     "Example Game",
		"Example Game™ (Xbox 360)":       "Example Game",
		"Example Game: Game of the Year": "Example Game: Game of the Year",
		"Discworld":                      "Discworld",
		"Example (v1.2) (GOD)":           "Example",
	} {
		if got := CleanDisplayName(in); got != want {
			t.Errorf("CleanDisplayName(%q) = %q, want %q", in, got, want)
		}
	}
	if got := ExtractRegion("Example (USA)"); got != "NTSC-U" {
		t.Errorf("region = %q", got)
	}
	if got := ExtractRegion("Example"); got != "" {
		t.Errorf("region = %q", got)
	}
}

func TestGroupItemsEditionsAndDiscs(t *testing.T) {
	base := func(id int64, name, media string, disc, discs uint8, size int64) Item {
		return Item{ID: id, Kind: "god", Format: "SVOD", TitleID: "4E4D080B",
			MediaID: media, Name: name, Disc: disc, Discs: discs, Size: size,
			Validation: "metadata-validated"}
	}
	items := []Item{
		base(1, "Example Game (USA) (Disc 1)", "0ABC1234", 1, 2, 100),
		base(2, "Example Game (USA) (Disc 2)", "0ABC1235", 2, 2, 200),
		base(3, "Example Game (PAL) (Disc 1)", "0ABC9999", 1, 2, 100),
		base(4, "Example Game: Game of the Year (USA)", "0ABC7777", 1, 1, 300),
		{ID: 5, Kind: "dlc", TitleID: "4E4D080B", Name: "Example DLC"},
		{ID: 6, Kind: "update", TitleID: "4E4D080B", Name: "Example TU"},
		{ID: 7, Kind: "dlc", TitleID: "ABCDEF01", Name: "Orphan DLC"},
		{ID: 8, Kind: "unknown", Name: "Mystery"},
	}
	groups := groupItems(items, nil, nil)
	if len(groups) != 3 {
		t.Fatalf("groups = %d: %+v", len(groups), groups)
	}
	var usa *Group
	for i := range groups {
		if groups[i].Region == "NTSC-U" && groups[i].DiscCount == 2 {
			usa = &groups[i]
		}
		if !groups[i].Ambiguous {
			t.Errorf("edition %q not flagged ambiguous with sibling editions", groups[i].Name)
		}
		if groups[i].DLCCount != 1 || groups[i].TitleUpdateCount != 1 || !groups[i].RelatedShared {
			t.Errorf("related counts: %+v", groups[i])
		}
	}
	if usa == nil {
		t.Fatal("USA multi-disc edition not grouped")
	}
	if usa.Size != 300 || usa.Incomplete || len(usa.Discs) != 2 ||
		usa.Discs[0].MediaID != "0ABC1234" || usa.Discs[1].MediaID != "0ABC1235" {
		t.Errorf("usa group: %+v", usa)
	}
	// PAL edition declares 2 discs but only disc 1 is present.
	for _, g := range groups {
		if g.Region == "PAL" && (!g.Incomplete || len(g.MissingDiscs) != 1 || g.MissingDiscs[0] != 2) {
			t.Errorf("pal completeness: %+v", g)
		}
	}
	playable, relatedOnly, editions, unknown := logicalStats(items, groups)
	if playable != 1 || relatedOnly != 1 || editions != 3 || unknown != 1 {
		t.Errorf("logical stats = %d %d %d %d", playable, relatedOnly, editions, unknown)
	}
}

func setFixtureName(h []byte, name string) {
	for i := 0x411; i < 0x411+256; i++ {
		h[i] = 0
	}
	for i, u := range utf16.Encode([]rune(name)) {
		binary.BigEndian.PutUint16(h[0x411+i*2:], u)
	}
}

func TestMetadataOverlayAndSearch(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	h := syntheticHeader(0x7000, 1)
	setFixtureName(h, "Example Game (USA) (Disc 1)")
	putFixture(t, root, "game/header", h)
	putFixture(t, root, "game/header.data/Data0000", []byte("segment"))
	idx := openFixture(t, t.TempDir(), root)
	defer idx.Close()
	mustScan(t, idx, Options{})

	if _, err := idx.SetProviderMetadata(ctx, TitleMetadata{
		TitleID: "4E4D080B", CanonicalTitle: "Example Game Canonical",
		Publisher: "Example Publisher", Provider: "xboxunity", ProviderRef: "4E4D080B",
	}); err != nil {
		t.Fatal(err)
	}
	meta, err := idx.SetUserTitle(ctx, "4E4D080B", "My Example")
	if err != nil {
		t.Fatal(err)
	}
	if meta.CanonicalTitle != "Example Game Canonical" || meta.Provider != "xboxunity" {
		t.Fatalf("provenance lost: %+v", meta)
	}
	// Provider refresh must not erase the user correction.
	meta, err = idx.SetProviderMetadata(ctx, TitleMetadata{
		TitleID: "4E4D080B", CanonicalTitle: "Example Game Canonical II", Provider: "romm",
	})
	if err != nil || meta.UserTitle != "My Example" || meta.Publisher != "Example Publisher" {
		t.Fatalf("provider update clobbered overlay: %+v %v", meta, err)
	}
	if got := meta.EffectiveTitle("Example Game (USA) (Disc 1)"); got != "My Example" {
		t.Errorf("effective title = %q", got)
	}
	// Search and grouping see corrected names; scanned name stays intact.
	page, err := idx.Browse(ctx, Filter{Search: "my example"})
	if err != nil || page.Total != 1 || page.Items[0].Name != "Example Game (USA) (Disc 1)" {
		t.Fatalf("search by correction: %+v %v", page, err)
	}
	groups, err := idx.BrowseGroups(ctx, GroupFilter{Search: "canonical ii"})
	if err != nil || groups.Total != 1 || groups.Groups[0].Name != "My Example" {
		t.Fatalf("group search: %+v %v", groups, err)
	}
	stats, err := idx.BrowseStats(ctx)
	if err != nil || stats.PlayableTitles != 1 || stats.Editions != 1 || stats.Packages != 1 {
		t.Fatalf("stats: %+v %v", stats, err)
	}
	if _, err := idx.SetUserTitle(ctx, "4E4D080B", strings.Repeat("x", 300)); err == nil {
		t.Fatal("oversized correction accepted")
	}
}

func testPNG(t *testing.T, w, h int, noise bool) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	rng := rand.New(rand.NewSource(42))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if noise {
				img.Set(x, y, color.RGBA{uint8(rng.Intn(256)), uint8(rng.Intn(256)), uint8(rng.Intn(256)), 255})
			} else {
				img.Set(x, y, color.RGBA{uint8(x % 256), uint8(y % 256), 128, 255})
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestArtworkCacheLifecycle(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	h := syntheticHeader(0x7000, 1)
	putFixture(t, root, "game/header", h)
	putFixture(t, root, "game/header.data/Data0000", []byte("segment"))
	idx := openFixture(t, t.TempDir(), root)
	defer idx.Close()
	mustScan(t, idx, Options{})

	// Active/executable content is rejected.
	for _, bad := range [][]byte{
		[]byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`),
		[]byte("MZ\x90\x00 not an image"),
		testPNG(t, 5000, 10, false),
	} {
		if _, err := idx.StoreArtwork(ctx, "4E4D080B", "cover", "local", "", bad); err == nil {
			t.Fatal("unsafe artwork accepted")
		}
	}
	first, err := idx.StoreArtwork(ctx, "4E4D080B", "cover", "local", "", testPNG(t, 64, 64, false))
	if err != nil || !first.Selected {
		t.Fatalf("first artwork: %+v %v", first, err)
	}
	second, err := idx.StoreArtwork(ctx, "4E4D080B", "cover", "xboxunity", "4E4D080B", testPNG(t, 80, 80, false))
	if err != nil || second.Selected {
		t.Fatalf("second artwork: %+v %v", second, err)
	}
	if err := idx.SelectArtwork(ctx, "4E4D080B", second.ID); err != nil {
		t.Fatal(err)
	}
	art, data, err := idx.ArtworkData(ctx, second.ID)
	if err != nil || art.ContentType != "image/png" || len(data) == 0 {
		t.Fatalf("artwork data: %+v %v", art, err)
	}
	// Cache limit pruning: two noisy images exceed a 1 MiB limit.
	if _, err := idx.StoreArtwork(ctx, "4E4D080B", "background", "local", "", testPNG(t, 640, 640, true)); err != nil {
		t.Fatal(err)
	}
	if _, err := idx.StoreArtwork(ctx, "4E4D080B", "banner", "local", "", testPNG(t, 640, 641, true)); err != nil {
		t.Fatal(err)
	}
	if err := idx.SetArtworkCacheLimit(ctx, 1<<20); err != nil {
		t.Fatal(err)
	}
	used, _, err := idx.ArtworkCacheStats(ctx)
	if err != nil || used > 1<<20 {
		t.Fatalf("cache not pruned: %d %v", used, err)
	}
	if _, err := idx.StoreArtwork(ctx, "4E4D080B", "icon", "local", "", testPNG(t, 32, 32, false)); err != nil {
		t.Fatal(err)
	}
	removed, err := idx.InvalidateArtwork(ctx, "4E4D080B", "")
	if err != nil || removed == 0 {
		t.Fatalf("invalidate: %d %v", removed, err)
	}
	if arts, _ := idx.ListArtwork(ctx, "4E4D080B"); len(arts) != 0 {
		t.Fatalf("artwork remains: %+v", arts)
	}
}

func TestMigrationV3ToV4(t *testing.T) {
	root, data := t.TempDir(), t.TempDir()
	putFixture(t, root, "a", []byte{1})
	idx := openFixture(t, data, root)
	mustScan(t, idx, Options{})
	// Simulate a Phase 4.1 (schema v3) catalog.
	if _, err := idx.db.Exec(`DROP TABLE iso_candidates; DROP TABLE conversion_job_items; DROP TABLE conversion_jobs; DROP TABLE conversion_outputs; DROP TABLE title_update_job_items; DROP TABLE title_update_jobs; DROP TABLE title_updates; DROP TABLE title_update_checks; DROP TABLE metadata_job_items; DROP TABLE metadata_jobs; DROP TABLE artwork; DROP TABLE app_settings;
	 DROP TABLE provider_config; DROP TABLE package_metadata; DROP TABLE title_metadata;
	 PRAGMA user_version=3`); err != nil {
		t.Fatal(err)
	}
	idx.Close()
	idx = openFixture(t, data, root)
	defer idx.Close()
	var version int
	if err := idx.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 8 {
		t.Fatalf("version = %d %v", version, err)
	}
	if p, err := idx.Query(t.Context(), Filter{}); err != nil || p.Total != 1 {
		t.Fatalf("catalog lost in upgrade: %+v %v", p, err)
	}
	if _, err := idx.SetUserTitle(t.Context(), "4E4D080B", "Upgraded"); err != nil {
		t.Fatal(err)
	}
	// Providers start disabled with no stored configuration.
	configs, err := idx.ProviderConfigs(t.Context())
	if err != nil || len(configs) != 0 {
		t.Fatalf("provider defaults: %+v %v", configs, err)
	}
}

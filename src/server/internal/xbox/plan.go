package xbox

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"path"
	"regexp"
	"strings"
	"unicode"

	"godsend/services/library"
)

// Comparison deliberately excludes the local path and all internal stamps.
type Comparison struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	TitleID    string `json:"titleId"`
	MediaID    string `json:"mediaId"`
	Disc       uint8  `json:"disc"`
	Discs      uint8  `json:"discs"`
	Size       int64  `json:"size"`
	Status     string `json:"status"`
	Drive      string `json:"drive"`
	Validation string `json:"validation"`
}
type PlanItem struct {
	Comparison
	Destination   string `json:"destination"`
	DataDirectory string `json:"dataDirectory,omitempty"`
	Compatibility string `json:"compatibility"`
	Reason        string `json:"reason"`
}
type Plan struct {
	Drive      string     `json:"drive"`
	TotalBytes int64      `json:"totalBytes"`
	FreeBytes  *int64     `json:"freeBytes"`
	Warnings   []string   `json:"warnings"`
	Blockers   []string   `json:"blockers"`
	Items      []PlanItem `json:"items"`
}

var invalidPlan = errors.New("invalid selection or stale catalog")
var safeLeaf = regexp.MustCompile("^[A-Za-z0-9_-][A-Za-z0-9_.-]{0,41}$")
var hexField = regexp.MustCompile("^[0-9A-F]{8}$")

func destination(it library.Item) string {
	leaf := path.Base(it.Path)
	if it.Sensitive || it.LegacyCache || it.Kind == "unknown" || it.Kind == "save" || it.Kind == "profile" || strings.HasSuffix(strings.ToLower(leaf), ".data") || it.Size <= 0 || !safeLeaf.MatchString(leaf) || strings.HasSuffix(leaf, ".") ||
		!hexField.MatchString(it.TitleID) || it.TitleID == "00000000" || it.TitleID == "FFFFFFFF" || !hexField.MatchString(it.ContentType) ||
		(it.Validation != "metadata-validated" && it.Validation != "duplicate-candidate") ||
		(it.Format != "STFS" && it.Format != "SVOD") ||
		(it.Kind == "update" && !it.UpdateConfirmed) ||
		(len(it.Segments) > 0 && len(leaf) > 37) {
		return ""
	}
	for _, issue := range it.Issues {
		if issue != "duplicate-candidate" {
			return ""
		}
	}
	return path.Join("Content/0000000000000000", it.TitleID, it.ContentType, leaf)
}

// Directory observations establish occupancy only. Stronger metadata can
// establish an identity match, never equality of bytes or validity of licenses.
type observations struct {
	paths     map[string][]Item
	groups    map[string]bool
	available bool
}

func observe(inv Inventory, drive string) observations {
	o := observations{map[string][]Item{}, map[string]bool{}, len(inv.Drives) > 0}
	for _, entry := range inv.Items {
		if drive != "" && entry.Drive != drive {
			continue
		}
		key := strings.ToUpper(strings.TrimPrefix(entry.Path, "/"))
		o.paths[key] = append(o.paths[key], entry)
		o.groups[strings.ToUpper(path.Dir(key))] = true
	}
	return o
}
func (o observations) compare(it library.Item) Comparison {
	name := strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, it.Name))
	if name == "" {
		name = fmt.Sprintf("%s #%d", it.Kind, it.ID)
	}
	c := Comparison{it.ID, name, it.Kind, it.TitleID, it.MediaID, it.Disc, it.Discs, it.Size, "unknown", "", it.Validation}
	dest := strings.ToUpper(destination(it))
	if dest == "" {
		return c
	}
	if !o.available {
		c.Status = "available"
		return c
	}
	rows := o.paths[dest]
	switch {
	case len(rows) > 1 || len(o.paths[dest+".DATA"]) > 0:
		c.Status = "conflict"
	case len(rows) == 0:
		if !o.groups[path.Dir(dest)] {
			c.Status = "missing"
		}
	default:
		e := rows[0]
		c.Drive = e.Drive
		switch {
		case e.Partial:
			c.Status = "partial"
		case e.TitleID != it.TitleID || e.ContentType != it.ContentType || e.Size != it.Size ||
			e.MediaID != "" && it.MediaID != "" && e.MediaID != it.MediaID ||
			e.ContentID != "" && it.ContentID != "" && e.ContentID != it.ContentID:
			c.Status = "conflict"
		case it.ContentID != "" && e.ContentID == it.ContentID && it.MediaID != "" && it.MediaID == e.MediaID:
			c.Status = "installed"
		}
	}
	return c
}

func Compare(ctx context.Context, idx *library.Index, inv Inventory) ([]Comparison, error) {
	out := []Comparison{}
	before, err := idx.LastScan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	o := observe(inv, "")
	for {
		page, err := idx.Browse(ctx, library.Filter{Limit: 500, Offset: len(out), Sort: "id"})
		if err != nil {
			return nil, err
		}
		if page.Total > 100000 {
			return nil, errors.New("comparison limit exceeded")
		}
		for _, it := range page.Items {
			out = append(out, o.compare(it))
		}
		if len(out) >= page.Total || len(page.Items) == 0 {
			break
		}
	}
	after, err := idx.LastScan(ctx)
	if err != nil || before.Generation != after.Generation {
		return nil, invalidPlan
	}
	return out, nil
}

func Preview(ctx context.Context, idx *library.Index, inv Inventory, drive string, ids []int64) (Plan, error) {
	if drive == "" || len(ids) == 0 || len(ids) > 64 {
		return Plan{}, invalidPlan
	}
	var target *Drive
	for n := range inv.Drives {
		if inv.Drives[n].Name == drive {
			target = &inv.Drives[n]
		}
	}
	if target == nil || !drivePattern.MatchString(drive) {
		return Plan{}, invalidPlan
	}
	before, err := idx.LastScan(ctx)
	if err != nil {
		return Plan{}, invalidPlan
	}
	selected := make([]library.Item, 0, len(ids))
	seen := map[int64]bool{}
	for _, id := range ids {
		if id <= 0 || seen[id] {
			return Plan{}, invalidPlan
		}
		seen[id] = true
		it, missing, err := idx.BrowsePackage(ctx, id)
		if err != nil || missing || destination(it) == "" || idx.CheckSource(ctx, it) != nil {
			return Plan{}, invalidPlan
		}
		selected = append(selected, it)
	}
	after, err := idx.LastScan(ctx)
	if err != nil || before.Generation != after.Generation {
		return Plan{}, invalidPlan
	}
	return plan(*target, observe(inv, drive), selected)
}

func plan(d Drive, o observations, selected []library.Item) (Plan, error) {
	p := Plan{Drive: d.Name, FreeBytes: d.FreeBytes, Warnings: []string{"Directory snapshot only. Package signatures and file contents are unverified."}, Blockers: []string{}}
	reserved := map[string]bool{}
	for _, it := range selected {
		if it.Size > math.MaxInt64-p.TotalBytes {
			return Plan{}, invalidPlan
		}
		p.TotalBytes += it.Size
		dest := destination(it)
		row := PlanItem{Comparison: o.compare(it), Destination: d.Name + "/" + dest}
		targets := []string{dest}
		if len(it.Segments) > 0 {
			row.DataDirectory = row.Destination + ".data"
			targets = append(targets, dest+".data")
		}
		for _, key := range targets {
			key = strings.ToUpper(key)
			if reserved[key] || len(o.paths[key]) > 0 {
				p.Blockers = append(p.Blockers, fmt.Sprintf("#%d destination occupied or selected twice", it.ID))
			}
			reserved[key] = true
		}
		if row.Status == "unknown" {
			p.Warnings = append(p.Warnings, fmt.Sprintf("#%d content identity uncertain", it.ID))
		}
		if it.Validation == "duplicate-candidate" {
			p.Warnings = append(p.Warnings, fmt.Sprintf("#%d possible source duplicate", it.ID))
		}
		if it.Kind == "update" {
			row.Compatibility, row.Reason = updateEvidence(it, selected)
			if row.Compatibility != "compatible" {
				p.Blockers = append(p.Blockers, fmt.Sprintf("#%d update compatibility %s", it.ID, row.Compatibility))
			}
		}
		p.Items = append(p.Items, row)
	}
	if p.FreeBytes == nil {
		p.Warnings = append(p.Warnings, "Available capacity unknown.")
	} else if *p.FreeBytes < p.TotalBytes {
		p.Blockers = append(p.Blockers, "Insufficient destination capacity.")
	}
	return p, nil
}

func updateEvidence(update library.Item, selected []library.Item) (string, string) {
	status, reason := "unknown", "No selected base package for this title"
	found := false
	for _, base := range selected {
		switch base.Kind {
		case "god", "installed-game", "xbla", "xblig", "xbox-title", "xbox360-title", "demo":
		default:
			continue
		}
		if base.TitleID != update.TitleID {
			continue
		}
		s, r := library.UpdateEvidence(base, update)
		if found && s != status {
			return "unknown", "Selected editions have differing evidence"
		}
		status, reason, found = s, r, true
	}
	return status, reason
}

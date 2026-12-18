package library

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func enableCompressatorium(t *testing.T, f *conversionFixture) {
	t.Helper()
	settings, err := f.idx.ConversionSettings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	settings.Compressatorium.Enabled = true
	settings.Compressatorium.BaseURL = "http://compressatorium.local:8080"
	settings.Compressatorium.PathMappings = []CompressatoriumPathMapping{
		{Local: f.workspace, Remote: "/shared/workspace"},
	}
	if _, err := f.engine.SetConversionSettings(t.Context(), settings, "tok"); err != nil {
		t.Fatal(err)
	}
}

func TestConversionChainedOutputsAndProvenance(t *testing.T) {
	f := setupConversion(t, nil, nil)
	// ISO package -> GOD output.
	job, err := f.engine.Start(t.Context(), []int64{f.ids["iso"]}, RouteISOToGOD, true)
	if err != nil {
		t.Fatal(err)
	}
	if job = f.waitJob(t, job.ID); job.Status != "completed" {
		t.Fatalf("iso-to-god: %+v", job)
	}
	outputs, _ := f.engine.Outputs(t.Context(), 10)
	if len(outputs) != 1 || outputs[0].Format != "god" || outputs[0].State != "present" {
		t.Fatalf("god output: %+v", outputs)
	}
	godOutput := outputs[0]
	if len(godOutput.Routes) != 2 {
		t.Fatalf("god output routes: %v", godOutput.Routes)
	}
	// GOD output -> reconstructed ISO (chained).
	plan, err := f.engine.PlanWithOptions(t.Context(), ConversionPlanRequest{
		OutputIDs: []int64{godOutput.ID}, Route: RouteGODToISO,
	})
	if err != nil || len(plan.Items) != 1 || plan.Items[0].Conflict != "" ||
		plan.Items[0].SourceFormat != "god" {
		t.Fatalf("chained plan: %+v %v", plan, err)
	}
	job, err = f.engine.StartWithOptions(t.Context(), ConversionPlanRequest{
		OutputIDs: []int64{godOutput.ID}, Route: RouteGODToISO,
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	if job = f.waitJob(t, job.ID); job.Status != "completed" {
		items, _ := f.engine.JobItems(t.Context(), job.ID)
		t.Fatalf("god-to-iso chained: %+v items %+v", job, items)
	}
	items, _ := f.engine.JobItems(t.Context(), job.ID)
	if items[0].Stage != "completed" || items[0].Percent != 100 ||
		items[0].SourceOutputID != godOutput.ID ||
		!strings.Contains(items[0].Notes, "god-to-iso <- iso-to-god") {
		t.Fatalf("chained item: %+v", items[0])
	}
	outputs, _ = f.engine.Outputs(t.Context(), 10)
	var isoOutput *ConversionOutput
	for n := range outputs {
		if outputs[n].Format == "iso-reconstructed" {
			isoOutput = &outputs[n]
		}
	}
	if isoOutput == nil || isoOutput.ParentOutputID != godOutput.ID ||
		isoOutput.SourceFormat != "god" || isoOutput.GameName == "" {
		t.Fatalf("iso output provenance: %+v", isoOutput)
	}
	// Reconstructed ISO output -> extracted XEX.
	job, err = f.engine.StartWithOptions(t.Context(), ConversionPlanRequest{
		OutputIDs: []int64{isoOutput.ID}, Route: RouteISOToXEX,
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	if job = f.waitJob(t, job.ID); job.Status != "completed" {
		items, _ := f.engine.JobItems(t.Context(), job.ID)
		t.Fatalf("iso-to-xex chained: %+v items %+v", job, items)
	}
	// Extracted XEX output -> XISO.
	outputs, _ = f.engine.Outputs(t.Context(), 10)
	var xexOutput *ConversionOutput
	for n := range outputs {
		if outputs[n].Format == "xex-extracted" {
			xexOutput = &outputs[n]
		}
	}
	if xexOutput == nil {
		t.Fatalf("xex output missing: %+v", outputs)
	}
	job, err = f.engine.StartWithOptions(t.Context(), ConversionPlanRequest{
		OutputIDs: []int64{xexOutput.ID}, Route: RouteXEXToXISO,
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	if job = f.waitJob(t, job.ID); job.Status != "completed" {
		items, _ := f.engine.JobItems(t.Context(), job.ID)
		t.Fatalf("xex-to-xiso chained: %+v items %+v", job, items)
	}
	// Invalid route from GOD output is a plan conflict.
	plan, err = f.engine.PlanWithOptions(t.Context(), ConversionPlanRequest{
		OutputIDs: []int64{godOutput.ID}, Route: RouteISOToGOD,
	})
	if err != nil || plan.Items[0].Conflict == "" {
		t.Fatalf("invalid chained route plan: %+v %v", plan, err)
	}
	// Searchable outputs.
	found, err := f.engine.SearchOutputs(t.Context(), ConversionOutputQuery{Search: "4E4D080B", Format: "god"})
	if err != nil || len(found) != 1 {
		t.Fatalf("search outputs: %+v %v", found, err)
	}
}

func TestConversionOutputVerifyRemoveMissingModified(t *testing.T) {
	f := setupConversion(t, nil, nil)
	job, err := f.engine.Start(t.Context(), []int64{f.ids["iso"]}, RouteISOToXISO, true)
	if err != nil {
		t.Fatal(err)
	}
	f.waitJob(t, job.ID)
	outputs, _ := f.engine.Outputs(t.Context(), 10)
	if len(outputs) != 1 {
		t.Fatalf("outputs: %+v", outputs)
	}
	out := outputs[0]
	verified, err := f.engine.VerifyOutput(t.Context(), out.ID)
	if err != nil || !verified.Verified || verified.State != "present" || verified.VerifiedMS == 0 {
		t.Fatalf("verify: %+v %v", verified, err)
	}
	// Modify size -> modified on list and verify.
	abs := filepath.Join(f.output, filepath.FromSlash(out.Name))
	if err := os.WriteFile(abs, []byte("tampered"), 0644); err != nil {
		t.Fatal(err)
	}
	outputs, _ = f.engine.Outputs(t.Context(), 10)
	if outputs[0].State != "modified" {
		t.Fatalf("modified state: %+v", outputs[0])
	}
	verified, err = f.engine.VerifyOutput(t.Context(), out.ID)
	if err != nil || verified.Verified || verified.State != "modified" {
		t.Fatalf("verify modified: %+v %v", verified, err)
	}
	// Removal requires confirm.
	if err := f.engine.RemoveOutput(t.Context(), out.ID, false); !errors.Is(err, ErrConversionInvalid) {
		t.Fatalf("remove without confirm: %v", err)
	}
	if err := f.engine.RemoveOutput(t.Context(), out.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(abs); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("output file still exists: %v", err)
	}
	// Missing detection + originals are never removable.
	importsDir := filepath.Join(f.downloads, "imports")
	if err := os.MkdirAll(importsDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(importsDir, "original.iso"),
		convTestPartition(convTestISOOptions{}), 0644); err != nil {
		t.Fatal(err)
	}
	original, err := f.engine.Import(t.Context(), "original.iso")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.engine.RemoveOutput(t.Context(), original.ID, true); !errors.Is(err, ErrConversionInvalid) {
		t.Fatalf("remove original accepted: %v", err)
	}
	if err := os.Remove(filepath.Join(f.output, filepath.FromSlash(original.Name))); err != nil {
		t.Fatal(err)
	}
	outputs, _ = f.engine.Outputs(t.Context(), 10)
	found := false
	for _, o := range outputs {
		if o.ID == original.ID && o.State == "missing" {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing state not detected: %+v", outputs)
	}
	missing, err := f.engine.SearchOutputs(t.Context(), ConversionOutputQuery{State: "missing"})
	if err != nil || len(missing) != 1 {
		t.Fatalf("state filter: %+v %v", missing, err)
	}
}

func TestConversionStagesAndPercent(t *testing.T) {
	for stage, want := range map[string]int{
		"preparing": 2, "validating": 5, "verifying": 97, "publishing": 99, "completed": 100,
	} {
		item := ConversionJobItem{Status: "running", Stage: stage, BytesDone: 100, BytesTotal: 100}
		if got := conversionItemPercent(item); got != want {
			t.Fatalf("stage %s percent %d want %d", stage, got, want)
		}
	}
	converting := ConversionJobItem{Status: "running", Stage: "converting", BytesDone: 100, BytesTotal: 100}
	if got := conversionItemPercent(converting); got != 95 {
		t.Fatalf("converting cap: %d", got)
	}
	job := ConversionJob{Status: "running", BytesDone: 100, BytesTotal: 100, Running: 1}
	if percent, _ := conversionJobProgress(job); percent != 99 {
		t.Fatalf("job percent cap: %d", percent)
	}
}

func TestConversionExternalXISOProviderSelection(t *testing.T) {
	fake := &fakeCompressatorium{}
	f := setupConversion(t, func(ctx context.Context) (CompressatoriumClient, error) {
		return fake, nil
	}, nil)
	fake.workspace = f.workspace
	// Native is default and available without Compressatorium.
	plan, err := f.engine.Plan(t.Context(), []int64{f.ids["iso"]}, RouteISOToXISO)
	if err != nil || plan.Provider != "native" {
		t.Fatalf("native plan: %+v %v", plan, err)
	}
	// Explicit compressatorium before configuration is unavailable
	// (no silent native fallback).
	if _, err := f.engine.PlanWithOptions(t.Context(), ConversionPlanRequest{
		PackageIDs: []int64{f.ids["iso"]}, Route: RouteISOToXISO, Provider: "compressatorium",
	}); !errors.Is(err, ErrConversionRouteUnavailable) {
		t.Fatalf("external before config: %v", err)
	}
	enableCompressatorium(t, f)
	summary, err := f.engine.Summary(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if summary.CompressatoriumState != "available" {
		t.Fatalf("state: %q settings %+v", summary.CompressatoriumState, summary.Settings)
	}
	for _, route := range summary.Routes {
		if route.Route == RouteISOToXISO && len(route.Providers) != 2 {
			t.Fatalf("xiso providers: %+v", route)
		}
		if route.Route == RouteISOToZAR && !route.Available {
			t.Fatalf("zar route unavailable: %+v", route)
		}
	}
	job, err := f.engine.StartWithOptions(t.Context(), ConversionPlanRequest{
		PackageIDs: []int64{f.ids["iso"]}, Route: RouteISOToXISO, Provider: "compressatorium",
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	if job = f.waitJob(t, job.ID); job.Status != "completed" {
		items, _ := f.engine.JobItems(t.Context(), job.ID)
		t.Fatalf("external xiso job: %+v items %+v", job, items)
	}
	if fake.modeSeen != "xiso_rewrite" {
		t.Fatalf("mode: %q", fake.modeSeen)
	}
	outputs, _ := f.engine.Outputs(t.Context(), 10)
	if len(outputs) != 1 || outputs[0].Format != "xiso-trimmed" || !outputs[0].Verified {
		t.Fatalf("external xiso output: %+v", outputs)
	}
	items, _ := f.engine.JobItems(t.Context(), job.ID)
	if items[0].Provider != "compressatorium" {
		t.Fatalf("item provider: %+v", items[0])
	}
}

func TestConversionHumanReadableNames(t *testing.T) {
	f := setupConversion(t, nil, nil)
	settings, _ := f.idx.ConversionSettings(t.Context())
	settings.HumanReadableNames = true
	if _, err := f.engine.SetConversionSettings(t.Context(), settings, ""); err != nil {
		t.Fatal(err)
	}
	plan, err := f.engine.Plan(t.Context(), []int64{f.ids["iso"]}, RouteISOToXISO)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan.Items[0].OutputName, "(4E4D080B)") ||
		!strings.HasSuffix(plan.Items[0].OutputName, ".xiso.iso") {
		t.Fatalf("human name plan: %+v", plan.Items[0])
	}
	job, err := f.engine.Start(t.Context(), []int64{f.ids["iso"]}, RouteISOToXISO, true)
	if err != nil {
		t.Fatal(err)
	}
	if job = f.waitJob(t, job.ID); job.Status != "completed" {
		t.Fatalf("human name job: %+v", job)
	}
	outputs, _ := f.engine.Outputs(t.Context(), 10)
	if len(outputs) != 1 || outputs[0].Name != plan.Items[0].OutputName {
		t.Fatalf("human name output: %+v plan %+v", outputs, plan.Items[0])
	}
}

// fakeISOArchive serves one synthetic ISO candidate.
type fakeISOArchive struct {
	iso []byte
}

func (f *fakeISOArchive) Discover(ctx context.Context) ([]ISOCandidate, error) {
	sha := fmt.Sprintf("%x", sha256.Sum256(f.iso))
	return []ISOCandidate{{
		TitleID: "4E4D080B", MediaID: "0ABC1234", Region: "USA", Disc: 1, Discs: 1,
		Provider: "internet-archive", ProviderRef: "allowed-item/Game.iso",
		Name: "Game.iso", Size: int64(len(f.iso)), SHA256: sha, TrustedHash: true,
	}}, nil
}

func (f *fakeISOArchive) Fetch(ctx context.Context, ref string, maxBytes int64, w io.Writer, progress func(done, total int64)) (int64, string, error) {
	if ref != "allowed-item/Game.iso" {
		return 0, "", errors.New("bad ref")
	}
	n, err := w.Write(f.iso)
	if progress != nil {
		progress(int64(n), int64(len(f.iso)))
	}
	return int64(n), fmt.Sprintf("%x", sha256.Sum256(f.iso)), err
}

func TestConversionISOArchiveDownload(t *testing.T) {
	f := setupConversion(t, nil, nil)
	fake := &fakeISOArchive{iso: convTestPartition(convTestISOOptions{})}
	f.engine.SetISOArchiveResolver(func(ctx context.Context) (ISOArchiveClient, error) {
		return fake, nil
	})
	// Disabled by default.
	if _, err := f.engine.DiscoverISOCandidates(t.Context()); !errors.Is(err, ErrConversionRouteUnavailable) {
		t.Fatalf("discover while disabled: %v", err)
	}
	// GOD without original: catalog has an ISO too, so remove that
	// expectation by checking the helper runs and returns GOD only
	// when no original exists for a different title is covered in
	// NAS tests; here the ISO package counts as original.
	if sources, err := f.engine.GodWithoutOriginal(t.Context()); err != nil || len(sources) != 0 {
		t.Fatalf("god-without-original with iso present: %+v %v", sources, err)
	}
	settings, _ := f.idx.ConversionSettings(t.Context())
	settings.ISOArchiveEnabled = true
	settings.ISOArchiveItems = []string{"allowed-item"}
	if _, err := f.engine.SetConversionSettings(t.Context(), settings, ""); err != nil {
		t.Fatal(err)
	}
	candidates, err := f.engine.DiscoverISOCandidates(t.Context())
	if err != nil || len(candidates) != 1 {
		t.Fatalf("discover: %+v %v", candidates, err)
	}
	if candidates[0].MatchStatus != "matched" {
		t.Fatalf("match status: %+v", candidates[0])
	}
	plan, err := f.engine.PlanISODownload(t.Context(), []int64{candidates[0].ID})
	if err != nil || plan.Items[0].Conflict != "" ||
		!strings.Contains(strings.Join(plan.Warnings, " "), "not authorization") {
		t.Fatalf("iso plan: %+v %v", plan, err)
	}
	if _, err := f.engine.StartISODownload(t.Context(), []int64{candidates[0].ID}, false); !errors.Is(err, ErrConversionInvalid) {
		t.Fatalf("confirm required: %v", err)
	}
	job, err := f.engine.StartISODownload(t.Context(), []int64{candidates[0].ID}, true)
	if err != nil {
		t.Fatal(err)
	}
	if job.Kind != "iso-download" {
		t.Fatalf("job kind: %+v", job)
	}
	if job = f.waitJob(t, job.ID); job.Status != "completed" {
		items, _ := f.engine.JobItems(t.Context(), job.ID)
		t.Fatalf("iso download job: %+v items %+v", job, items)
	}
	outputs, _ := f.engine.SearchOutputs(t.Context(), ConversionOutputQuery{Format: "iso-original"})
	if len(outputs) != 1 || outputs[0].Name != "originals/Game.iso" ||
		outputs[0].Route != "iso-download" || !outputs[0].Verified {
		t.Fatalf("downloaded output: %+v", outputs)
	}
	candidates, _ = f.engine.ISOCandidates(t.Context())
	if candidates[0].MatchStatus != "downloaded" {
		t.Fatalf("candidate after download: %+v", candidates[0])
	}
	// Re-download plan conflicts (already have original).
	plan, err = f.engine.PlanISODownload(t.Context(), []int64{candidates[0].ID})
	if err != nil || plan.Items[0].Conflict == "" {
		t.Fatalf("re-download plan: %+v %v", plan, err)
	}
}

package nas

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestConversionV1Endpoints(t *testing.T) {
	mux, _, _ := conversionFixture(t)

	summary := conversionJSON(t, mux, "GET", "/conversion/summary", "", 200)
	routes := summary["routes"].([]any)
	var xiso, zar map[string]any
	for _, r := range routes {
		route := r.(map[string]any)
		switch route["id"] {
		case "iso-to-xiso":
			xiso = route
		case "iso-to-zar":
			zar = route
		}
	}
	if xiso == nil || len(xiso["providers"].([]any)) != 2 {
		t.Fatalf("xiso providers: %v", xiso)
	}
	if zar == nil || zar["available"] != false || zar["reasonKind"] == "" {
		t.Fatalf("zar route: %v", zar)
	}
	compressatorium := summary["compressatorium"].(map[string]any)
	if compressatorium["state"] != "unsupported" {
		t.Fatalf("compressatorium state: %v", compressatorium)
	}
	settings := summary["settings"].(map[string]any)
	if settings["humanReadableNames"] != false || settings["isoArchiveEnabled"] != false {
		t.Fatalf("settings defaults: %v", settings)
	}

	sources := conversionJSON(t, mux, "GET", "/conversion/sources?format=iso", "", 200)["sources"].([]any)
	packageID := int64(sources[0].(map[string]any)["packageId"].(float64))

	// Explicit compressatorium provider unavailable -> 409, no fallback.
	conversionJSON(t, mux, "POST", "/conversion/plan",
		fmt.Sprintf(`{"packageIds":[%d],"route":"iso-to-xiso","provider":"compressatorium"}`, packageID), 409)
	plan := conversionJSON(t, mux, "POST", "/conversion/plan",
		fmt.Sprintf(`{"packageIds":[%d],"route":"iso-to-god"}`, packageID), 200)
	if plan["provider"] != "native" {
		t.Fatalf("plan provider: %v", plan)
	}

	job := conversionJSON(t, mux, "POST", "/conversion/jobs",
		fmt.Sprintf(`{"packageIds":[%d],"route":"iso-to-god","verify":true}`, packageID), 202)
	jobID := int64(job["id"].(float64))
	deadline := time.Now().Add(15 * time.Second)
	for {
		job = conversionJSON(t, mux, "GET", fmt.Sprintf("/conversion/jobs/%d", jobID), "", 200)
		if job["status"] == "completed" || job["status"] == "failed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("job stuck: %v", job)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if job["status"] != "completed" {
		t.Fatalf("job: %v", job)
	}
	items := conversionJSON(t, mux, "GET", fmt.Sprintf("/conversion/jobs/%d/items", jobID), "", 200)["items"].([]any)
	item := items[0].(map[string]any)
	if item["stage"] != "completed" || item["percent"] != float64(100) || item["provider"] != "native" {
		t.Fatalf("item stage/percent/provider: %v", item)
	}

	outputs := conversionJSON(t, mux, "GET", "/conversion/outputs?format=god&search=4E4D080B", "", 200)["outputs"].([]any)
	if len(outputs) != 1 {
		t.Fatalf("outputs search: %v", outputs)
	}
	output := outputs[0].(map[string]any)
	outputID := int64(output["id"].(float64))
	if output["state"] != "present" || output["verified"] != true ||
		len(output["routes"].([]any)) != 2 {
		t.Fatalf("output: %v", output)
	}

	// Chained plan from output id.
	plan = conversionJSON(t, mux, "POST", "/conversion/plan",
		fmt.Sprintf(`{"outputIds":[%d],"route":"god-to-iso"}`, outputID), 200)
	planItem := plan["items"].([]any)[0].(map[string]any)
	if planItem["outputId"] != float64(outputID) || planItem["sourceFormat"] != "god" ||
		planItem["conflict"] != "" {
		t.Fatalf("chained plan item: %v", planItem)
	}

	// Verify + delete (confirm required).
	verified := conversionJSON(t, mux, "POST", fmt.Sprintf("/conversion/outputs/%d/verify", outputID), `{}`, 200)
	if verified["verified"] != true || verified["state"] != "present" {
		t.Fatalf("verified: %v", verified)
	}
	conversionJSON(t, mux, "POST", fmt.Sprintf("/conversion/outputs/%d/delete", outputID), `{}`, 400)
	removed := conversionJSON(t, mux, "POST", fmt.Sprintf("/conversion/outputs/%d/delete", outputID), `{"confirm":true}`, 200)
	if removed["removed"] != true {
		t.Fatalf("removed: %v", removed)
	}
	outputs = conversionJSON(t, mux, "GET", "/conversion/outputs", "", 200)["outputs"].([]any)
	if len(outputs) != 0 {
		t.Fatalf("outputs after delete: %v", outputs)
	}

	// ISO candidates: list empty, discover disabled -> 409.
	candidates := conversionJSON(t, mux, "GET", "/conversion/iso-candidates", "", 200)["candidates"].([]any)
	if len(candidates) != 0 {
		t.Fatalf("candidates: %v", candidates)
	}
	conversionJSON(t, mux, "POST", "/conversion/iso-candidates/discover", `{}`, 409)
	conversionJSON(t, mux, "POST", "/conversion/iso-candidates/plan", `{"candidateIds":[1]}`, 409)

	// GOD-without-original: no GOD packages in this fixture.
	godSources := conversionJSON(t, mux, "GET", "/conversion/god-without-original", "", 200)["sources"].([]any)
	if len(godSources) != 0 {
		t.Fatalf("god-without-original: %v", godSources)
	}
	godSources = conversionJSON(t, mux, "GET", "/conversion/sources?filter=god-without-original", "", 200)["sources"].([]any)
	if len(godSources) != 0 {
		t.Fatalf("sources filter: %v", godSources)
	}

	// Settings: human names + ISO allowlist round-trip.
	saved := conversionJSON(t, mux, "POST", "/conversion/settings",
		`{"humanReadableNames":true,"isoArchiveEnabled":true,"isoArchiveItems":["allowed-item"]}`, 200)
	savedSettings := saved["settings"].(map[string]any)
	if savedSettings["humanReadableNames"] != true || savedSettings["isoArchiveEnabled"] != true ||
		len(savedSettings["isoArchiveItems"].([]any)) != 1 {
		t.Fatalf("saved settings: %v", savedSettings)
	}
	w := batchDo(t, mux, "POST", "/conversion/settings", `{"isoArchiveItems":["bad item!"]}`, 400)
	if !strings.Contains(w.Body.String(), "invalid_settings") {
		t.Fatalf("bad iso item: %s", w.Body.String())
	}
}

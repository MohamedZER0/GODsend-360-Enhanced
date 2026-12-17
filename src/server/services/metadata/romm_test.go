package metadata

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// Synthetic 32x24 WebP fixtures, generated locally with Pillow from
// gradient/solid pixels (no external artwork); golang.org/x/image has a
// WebP decoder but no encoder. Same fixtures as the library artwork
// cache tests: lossy VP8 still and a two-frame animated WebP.
const (
	rommWebPLossyB64    = "UklGRpoAAABXRUJQVlA4II4AAACwBQCdASogABgAPmUqkEWkIqGb/VQAQAZEtR3DxAn/I6EkSh+cvpqeoAAsXQ9SoWX7xc2kbXAA/v2yrGpK6c5wR6ExDZ//5aNHKsOOt/mbWemIzav06X/6ff8k1/mu0X8lmcnOdaofpvic56FRPi2MrE29G1Q0UZxvOIzJ1NdzyTsSA50B1O0CNnj0tAAA"
	rommWebPAnimatedB64 = "UklGRuQAAABXRUJQVlA4WAoAAAACAAAAHwAAFwAAQU5JTQYAAAAAAAAAAABBTk1GXAAAAAAAAAAAAB8AABcAAGQAAAJWUDggRAAAALADAJ0BKiAAGAA+bTSWR6QjIiEoCACADYllAMkCgH4AAtaQY7UAAP7wm0P/yC5YXXI1//ID/kB/yA//kB/+m9mp84AAQU5NRlQAAAAAAAAAAAAfAAAXAABkAAAAVlA4IDwAAADUAgCdASogABgAPm00lkeCgIAAANiWUAdgAExQ4dowAP75Hdv//kB//kB//kB//ID//iF3shz/9P4AAAA="
)

func rommWebPFixture(t *testing.T, b64 string) []byte {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestRomMFetchArtworkDecodableWebP(t *testing.T) {
	lossy := rommWebPFixture(t, rommWebPLossyB64)
	animated := rommWebPFixture(t, rommWebPAnimatedB64)
	var siblingHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/assets/cover.webp", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(lossy)
	})
	mux.HandleFunc("/assets/cover.png", func(w http.ResponseWriter, r *http.Request) {
		siblingHits.Add(1)
		_, _ = w.Write(testPNG)
	})
	mux.HandleFunc("/assets/anim.webp", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(animated)
	})
	mux.HandleFunc("/assets/anim.png", func(w http.ResponseWriter, r *http.Request) {
		siblingHits.Add(1)
		_, _ = w.Write(testPNG)
	})
	mux.HandleFunc("/assets/only-anim.webp", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(animated)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	provider := &RomM{BaseURL: server.URL, Username: "operator", Secret: "s3cret", Fetcher: testFetcher(server)}

	// A decodable WebP cover is returned as-is for the cache to
	// re-encode; the PNG sibling is not fetched.
	body, err := provider.FetchArtwork(t.Context(),
		ArtworkCandidate{Kind: "cover", URL: server.URL + "/assets/cover.webp"})
	if err != nil || string(body) != string(lossy) {
		t.Fatalf("webp fetch = %d bytes, %v", len(body), err)
	}
	if siblingHits.Load() != 0 {
		t.Fatalf("sibling fetched %d times for decodable WebP", siblingHits.Load())
	}

	// Animated WebP cannot be decoded: PNG sibling fallback applies.
	body, err = provider.FetchArtwork(t.Context(),
		ArtworkCandidate{Kind: "cover", URL: server.URL + "/assets/anim.webp"})
	if err != nil || string(body) != string(testPNG) {
		t.Fatalf("animated webp sibling fetch = %v %v", body, err)
	}

	// Animated WebP with no sibling is unsupported_media, not success.
	if _, err := provider.FetchArtwork(t.Context(),
		ArtworkCandidate{Kind: "cover", URL: server.URL + "/assets/only-anim.webp"}); KindOf(err) != KindUnsupportedMedia {
		t.Fatalf("animated-only err = %v", err)
	}
}

func TestRomMCheckArtworkBytesWebP(t *testing.T) {
	provider := &RomM{}
	lossy := rommWebPFixture(t, rommWebPLossyB64)
	if body, err := provider.checkArtworkBytes(lossy); err != nil || string(body) != string(lossy) {
		t.Fatalf("decodable webp = %v %v", body, err)
	}
	for _, bad := range [][]byte{
		rommWebPFixture(t, rommWebPAnimatedB64),
		testWebP, // header-only, malformed
		[]byte("GIF89a not artwork"),
	} {
		if _, err := provider.checkArtworkBytes(bad); KindOf(err) != KindUnsupportedMedia {
			t.Fatalf("checkArtworkBytes(%q) err = %v", bad[:6], err)
		}
	}
}

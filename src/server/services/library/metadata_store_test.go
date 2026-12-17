package library

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"strings"
	"testing"
)

// Synthetic 32x24 WebP fixtures, generated locally with Pillow from
// gradient/solid pixels (no external artwork): golang.org/x/image has a
// WebP decoder but no encoder, so the bytes are committed as base64.
//   - webpLossyB64:    VP8 lossy gradient, opaque.
//   - webpAlphaB64:    VP8X+ALPH+VP8, left half alpha=128, right opaque.
//   - webpLosslessB64: VP8L lossless gradient, opaque.
//   - webpAnimatedB64: VP8X+ANIM+ANMF, two solid frames.
const (
	webpLossyB64    = "UklGRpoAAABXRUJQVlA4II4AAACwBQCdASogABgAPmUqkEWkIqGb/VQAQAZEtR3DxAn/I6EkSh+cvpqeoAAsXQ9SoWX7xc2kbXAA/v2yrGpK6c5wR6ExDZ//5aNHKsOOt/mbWemIzav06X/6ff8k1/mu0X8lmcnOdaofpvic56FRPi2MrE29G1Q0UZxvOIzJ1NdzyTsSA50B1O0CNnj0tAAA"
	webpAlphaB64    = "UklGRnYAAABXRUJQVlA4WAoAAAAQAAAAHwAAFwAAQUxQSBQAAAABD/DA/4iIIBBI8pdeYICI/kfxBlZQOCA8AAAAEAMAnQEqIAAYAD5tNJZHpCMiISgIAIANiWUAdgAAgK2YAP7tTd//WoRhzOb//64D/5wH/zgP5bvtqQAA"
	webpLosslessB64 = "UklGRjoAAABXRUJQVlA4TC0AAAAvH8AFAAmAIAb8J2uI6H/qAiAI/+EaIvqfCiJtm+L7Nz16NAgDGBNA1QP1fwEA"
	webpAnimatedB64 = "UklGRuQAAABXRUJQVlA4WAoAAAACAAAAHwAAFwAAQU5JTQYAAAAAAAAAAABBTk1GXAAAAAAAAAAAAB8AABcAAGQAAAJWUDggRAAAALADAJ0BKiAAGAA+bTSWR6QjIiEoCACADYllAMkCgH4AAtaQY7UAAP7wm0P/yC5YXXI1//ID/kB/yA//kB/+m9mp84AAQU5NRlQAAAAAAAAAAAAfAAAXAABkAAAAVlA4IDwAAADUAgCdASogABgAPm00lkeCgIAAANiWUAdgAExQ4dowAP75Hdv//kB//kB//kB//ID//iF3shz/9P4AAAA="
)

func webpFixture(t *testing.T, b64 string) []byte {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatal(err)
	}
	if !hasWebPMagic(data) {
		t.Fatalf("fixture is not WebP: %q", data[:12])
	}
	return data
}

func TestValidateArtworkImageWebP(t *testing.T) {
	for _, tc := range []struct {
		name        string
		fixture     string
		contentType string
		format      string
	}{
		{"lossy", webpLossyB64, "image/jpeg", "jpeg"},
		{"lossless", webpLosslessB64, "image/jpeg", "jpeg"},
		{"alpha", webpAlphaB64, "image/png", "png"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			encoded, contentType, width, height, err := ValidateArtworkImage(webpFixture(t, tc.fixture))
			if err != nil {
				t.Fatal(err)
			}
			if contentType != tc.contentType || width != 32 || height != 24 {
				t.Fatalf("re-encode = %s %dx%d, want %s 32x24", contentType, width, height, tc.contentType)
			}
			if hasWebPMagic(encoded) {
				t.Fatal("cache bytes are still WebP")
			}
			cfg, format, err := image.DecodeConfig(bytes.NewReader(encoded))
			if err != nil || format != tc.format || cfg.Width != 32 || cfg.Height != 24 {
				t.Fatalf("encoded config = %+v %q %v", cfg, format, err)
			}
		})
	}

	// Alpha survives the PNG re-encode (left half was alpha=128).
	encoded, _, _, _, err := ValidateArtworkImage(webpFixture(t, webpAlphaB64))
	if err != nil {
		t.Fatal(err)
	}
	img, _, err := image.Decode(bytes.NewReader(encoded))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, a := img.At(0, 0).RGBA(); a>>8 < 100 || a>>8 > 160 {
		t.Fatalf("alpha pixel alpha = %d, want ~128", a>>8)
	}
	if _, _, _, a := img.At(31, 0).RGBA(); a>>8 != 0xff {
		t.Fatalf("opaque pixel alpha = %d, want 255", a>>8)
	}

	// Trailing payloads are stripped by the re-encode.
	dirty := append(webpFixture(t, webpLossyB64), []byte("<script>alert(1)</script>")...)
	encoded, contentType, _, _, err := ValidateArtworkImage(dirty)
	if err != nil || contentType != "image/jpeg" || bytes.Contains(encoded, []byte("<script>")) {
		t.Fatalf("trailing payload: %s %v", contentType, err)
	}
}

func TestValidateArtworkImageWebPRejected(t *testing.T) {
	lossy := webpFixture(t, webpLossyB64)
	for _, tc := range []struct {
		name string
		data []byte
		want string
	}{
		{"header only", []byte("RIFF\x04\x00\x00\x00WEBPVP8 "), "must be JPEG, PNG or WebP"},
		{"truncated", lossy[:len(lossy)/2], "does not decode"},
		{"animated", webpFixture(t, webpAnimatedB64), "does not decode"},
		{"riff not webp", []byte("RIFF\x24\x00\x00\x00WAVEfmt "), "must be JPEG, PNG or WebP"},
		// VP8X canvas dimensions are rejected from the header, before
		// any frame decode is attempted (there is no frame chunk).
		{"oversized width", webpVP8XHeader(5000, 24), "dimensions out of bounds"},
		{"oversized height", webpVP8XHeader(32, 4097), "dimensions out of bounds"},
		{"undersized", webpVP8XHeader(4, 24), "dimensions out of bounds"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, _, _, err := ValidateArtworkImage(tc.data); err == nil ||
				!strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

// webpVP8XHeader builds a RIFF/WEBP/VP8X header declaring a w x h canvas
// with no frame chunk following it.
func webpVP8XHeader(w, h int) []byte {
	data := make([]byte, 0, 30)
	data = append(data, "RIFF"...)
	data = binary.LittleEndian.AppendUint32(data, 22) // file size - 8
	data = append(data, "WEBP"...)
	data = append(data, "VP8X"...)
	data = binary.LittleEndian.AppendUint32(data, 10) // chunk size
	data = append(data, 0, 0, 0, 0)                   // flags + reserved
	for _, v := range []int{w - 1, h - 1} {
		data = append(data, byte(v), byte(v>>8), byte(v>>16))
	}
	return data
}

func TestStoreArtworkWebP(t *testing.T) {
	root := t.TempDir()
	h := syntheticHeader(0xb0000, 0)
	putFixture(t, root, "game/header", h)
	idx := openFixture(t, t.TempDir(), root)
	mustScan(t, idx, Options{})

	art, err := idx.StoreArtwork(t.Context(), "4E4D080B", "cover", "romm", "42",
		webpFixture(t, webpLossyB64))
	if err != nil {
		t.Fatal(err)
	}
	if art.ContentType != "image/jpeg" || art.Width != 32 || art.Height != 24 || !art.Selected {
		t.Fatalf("stored artwork = %+v", art)
	}
	_, data, err := idx.ArtworkData(t.Context(), art.ID)
	if err != nil || hasWebPMagic(data) {
		t.Fatalf("cached bytes: webp=%v err=%v", hasWebPMagic(data), err)
	}
	if _, err := idx.StoreArtwork(t.Context(), "4E4D080B", "banner", "romm", "42",
		webpFixture(t, webpAnimatedB64)); err == nil {
		t.Fatal("animated WebP stored")
	}
}

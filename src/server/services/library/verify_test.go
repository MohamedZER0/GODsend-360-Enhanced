package library

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestVerifyGODManifest(t *testing.T) {
	root := t.TempDir()
	const header = "sub/game"
	const data = header + ".data/Data0000"
	want := map[string]string{}
	for p, b := range map[string][]byte{
		header: syntheticHeader(0x7000, 1),
		data:   bytes.Repeat([]byte("fixture"), 65536),
	} {
		putFixture(t, root, p, b)
		want[p] = fmt.Sprintf("%x", sha256.Sum256(b))
	}
	item := inventory(t, root)[header]
	got, err := Verify(t.Context(), root, item, want)
	if err != nil || got.Validation != "integrity-verified" || item.Validation == got.Validation {
		t.Fatalf("verification: %v, scanned=%s, verified=%s", err, item.Validation, got.Validation)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Verify(ctx, root, item, want); !errors.Is(err, context.Canceled) {
		t.Fatalf("unexpected cancellation result: %v", err)
	}
	for _, hash := range []string{"", "bad", want[header]} {
		if _, err := Verify(t.Context(), root, item, map[string]string{header: want[header], data: hash}); err == nil {
			t.Fatal("accepted missing, malformed or incorrect segment hash")
		}
	}
	putFixture(t, root, header+".data/Data0001", []byte("changed"))
	if _, err := Verify(t.Context(), root, item, want); err == nil {
		t.Fatal("accepted unexpected segment")
	}
}

func TestVerifyRejectsLinksAndTraversal(t *testing.T) {
	root := t.TempDir()
	content := []byte("fixture")
	putFixture(t, root, "dir/file", content)
	for link, dest := range map[string]string{"alias": "dir", "other": "dir/file"} {
		if err := os.Symlink(dest, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{"../dir/file", "alias/file", "other", "dir/../dir/file", "/dir/file", "dir/file"} {
		item := Item{Path: p, Size: int64(len(content)), Kind: "iso", Validation: "discovered"}
		_, err := Verify(t.Context(), root, item, map[string]string{p: fmt.Sprintf("%x", sha256.Sum256(content))})
		if (err == nil) != (p == "dir/file") {
			t.Errorf("unexpected verification result for %q: %v", p, err)
		}
	}
}

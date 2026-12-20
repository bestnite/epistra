package files

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSaveOpenDelete(t *testing.T) {
	dir := t.TempDir()
	st, err := New(filepath.Join(dir, "files"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	payload := []byte("hello private files")
	size, sum, err := st.Save(ctx, "file_abc", bytes.NewReader(payload), 1024)
	if err != nil {
		t.Fatal(err)
	}
	if size != int64(len(payload)) {
		t.Fatalf("size = %d, want %d", size, len(payload))
	}
	wantSum := sha256.Sum256(payload)
	if sum != hex.EncodeToString(wantSum[:]) {
		t.Fatalf("sha mismatch")
	}
	if !st.Exists("file_abc") {
		t.Fatal("expected file to exist")
	}
	rc, err := st.Open("file_abc")
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	if err := rc.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("content mismatch: %q", got)
	}
	// Overwrite atomically.
	size, sum2, err := st.Save(ctx, "file_abc", strings.NewReader("short"), 1024)
	if err != nil || size != 5 {
		t.Fatalf("overwrite failed: size=%d err=%v", size, err)
	}
	if sum2 == sum {
		t.Fatal("expected new hash after overwrite")
	}
	if err := st.Delete("file_abc"); err != nil {
		t.Fatal(err)
	}
	if st.Exists("file_abc") {
		t.Fatal("file still exists after delete")
	}
	if err := st.Delete("file_abc"); err != nil {
		t.Fatalf("delete missing should be idempotent: %v", err)
	}
	if _, err := st.Open("file_abc"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("open missing err = %v, want os.ErrNotExist", err)
	}
}

func TestSaveLimit(t *testing.T) {
	st, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, _, err := st.Save(ctx, "file_over", strings.NewReader("123456789"), 8); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("over limit err = %v, want ErrTooLarge", err)
	}
	if st.Exists("file_over") {
		t.Fatal("oversize file must not be committed")
	}
	if _, _, err := st.Save(ctx, "file_exact", strings.NewReader("12345678"), 8); err != nil {
		t.Fatalf("exact limit should succeed: %v", err)
	}
	if entries, _ := os.ReadDir(st.Root()); len(entries) != 1 {
		t.Fatalf("temp files leaked: %d entries", len(entries))
	}
}

func TestKeyValidationAndSymlinks(t *testing.T) {
	dir := t.TempDir()
	st, err := New(filepath.Join(dir, "root"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, key := range []string{"", "../escape", "a/b", ".hidden", "..", "a\\b", "key with space"} {
		if _, _, err := st.Save(ctx, key, strings.NewReader("x"), 10); !errors.Is(err, ErrInvalidKey) {
			t.Errorf("Save(%q) err = %v, want ErrInvalidKey", key, err)
		}
		if _, err := st.Open(key); !errors.Is(err, ErrInvalidKey) {
			t.Errorf("Open(%q) err = %v, want ErrInvalidKey", key, err)
		}
		if st.Exists(key) {
			t.Errorf("Exists(%q) = true", key)
		}
	}

	// A symlink planted inside the root must never be opened or overwritten.
	outside := filepath.Join(dir, "secret.txt")
	if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(st.Root(), "evil")
	if err := os.Symlink(outside, linkPath); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Open("evil"); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("Open symlink err = %v", err)
	}
	if st.Exists("evil") {
		t.Fatal("Exists must reject symlink")
	}
	if _, _, err := st.Save(ctx, "evil", strings.NewReader("overwrite"), 100); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("Save over symlink err = %v", err)
	}
	if data, _ := os.ReadFile(outside); string(data) != "outside" {
		t.Fatalf("outside file modified: %q", data)
	}
	if err := st.Delete("evil"); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("Delete symlink err = %v", err)
	}
	if data, _ := os.ReadFile(outside); string(data) != "outside" {
		t.Fatalf("outside file deleted/changed: %q", data)
	}
}

func TestSaveContextCancelled(t *testing.T) {
	st, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := st.Save(ctx, "file_ctx", strings.NewReader("body"), 100); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if st.Exists("file_ctx") {
		t.Fatal("cancelled save committed a file")
	}
	if entries, _ := os.ReadDir(st.Root()); len(entries) != 0 {
		t.Fatalf("temp files leaked: %d", len(entries))
	}
}

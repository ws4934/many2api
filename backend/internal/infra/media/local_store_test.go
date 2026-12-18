package media

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLocalStoreWritesAndRejectsTraversal(t *testing.T) {
	store, err := NewLocalStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	key, err := store.SaveImage(context.Background(), "img_abcdefghijklmnopqrstuvwxyz", "image/jpeg", []byte("image"))
	if err != nil {
		t.Fatal(err)
	}
	body, err := store.Open(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(body)
	_ = body.Close()
	if err != nil || string(data) != "image" {
		t.Fatalf("stored image = %q, err=%v", data, err)
	}
	if _, err := store.SaveImage(context.Background(), "img_abcdefghijklmnopqrstuvwxyz", "image/jpeg", []byte("replacement")); err == nil {
		t.Fatal("existing image was overwritten")
	}
	if _, err := store.Open(context.Background(), "../outside.jpg"); err == nil {
		t.Fatal("path traversal was accepted")
	}
	if err := store.Delete(context.Background(), key); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(context.Background(), key); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing object delete error = %v", err)
	}
}

func TestLocalStoreRetriesTemporaryCleanupWithoutDeletingCommittedImage(t *testing.T) {
	root := t.TempDir()
	store, err := NewLocalStore(root)
	if err != nil {
		t.Fatal(err)
	}
	removeTemporary := store.removeTemporary
	removeAttempts := 0
	store.removeTemporary = func(path string) error {
		removeAttempts++
		if removeAttempts == 1 {
			return errors.New("transient cleanup failure")
		}
		return removeTemporary(path)
	}

	key, err := store.SaveImage(context.Background(), "img_cleanup_retry_0000000001", "image/png", []byte("image"))
	if err != nil {
		t.Fatal(err)
	}
	if removeAttempts != 2 {
		t.Fatalf("temporary cleanup attempts = %d, want 2", removeAttempts)
	}
	body, err := store.Open(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	data, readErr := io.ReadAll(body)
	_ = body.Close()
	if readErr != nil || string(data) != "image" {
		t.Fatalf("committed image = %q, err = %v", data, readErr)
	}
	temporaryFiles, err := filepath.Glob(filepath.Join(root, "images", "im", ".image-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(temporaryFiles) != 0 {
		t.Fatalf("temporary files were not cleaned: %#v", temporaryFiles)
	}
}

func TestVideoUploadCommitAndAbortAreConfined(t *testing.T) {
	ctx := t.Context()
	store, err := NewLocalStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	external := filepath.Join(t.TempDir(), ".video-other")
	if err := os.WriteFile(external, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := store.AbortVideoUpload(ctx, external); err == nil {
		t.Fatal("accepted foreign temporary file")
	}
	if err := store.CommitVideoUpload(ctx, external, "videos/vi/vid.mp4"); err == nil {
		t.Fatal("committed foreign temporary file")
	}
	if _, err := os.Stat(external); err != nil {
		t.Fatal(err)
	}
	var paths []string
	for i := range 2 {
		temp, key, err := store.BeginVideoUpload(ctx, "video_test", "video/mp4")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(temp, []byte{byte(i)}, 0600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, temp, key)
	}
	if err := store.CommitVideoUpload(ctx, paths[0], paths[1]); err != nil {
		t.Fatal(err)
	}
	if err := store.CommitVideoUpload(ctx, paths[2], paths[3]); err == nil {
		t.Fatal("overwrote published video")
	}
	if err := store.AbortVideoUpload(ctx, paths[2]); err != nil {
		t.Fatal(err)
	}
	if err := store.AbortVideoUpload(ctx, filepath.Join(store.root, paths[1])); err == nil {
		t.Fatal("removed published video")
	}
	f, err := store.Open(ctx, paths[1])
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if content, err := io.ReadAll(f); err != nil || string(content) != "\x00" {
		t.Fatal(content, err)
	}
}

func TestLocalStoreRejectsEscapingSymlink(t *testing.T) {
	s, err := NewLocalStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(s.root, "images")); err != nil {
		t.Skip(err)
	}
	if _, err := s.SaveImage(t.Context(), "image", "image/png", []byte("data")); err == nil {
		t.Fatal("saved outside media root")
	}
	if err := os.WriteFile(filepath.Join(outside, "existing"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Open(t.Context(), "images/existing"); err == nil {
		t.Fatal("opened outside media root")
	}
	if err := s.Delete(t.Context(), "images/existing"); err == nil {
		t.Fatal("removed outside media root")
	}
}

func TestSweepOnlyRemovesOldStagingFiles(t *testing.T) {
	root := t.TempDir()
	s, err := NewLocalStore(root)
	if err != nil {
		t.Fatal(err)
	}
	old, _, err := s.BeginVideoUpload(t.Context(), "vid_old", "video/mp4")
	if err != nil {
		t.Fatal(err)
	}
	fresh, _, err := s.BeginVideoUpload(t.Context(), "vid_fresh", "video/mp4")
	if err != nil {
		t.Fatal(err)
	}
	live, err := s.SaveVideo(t.Context(), "vid_live", "video/mp4", []byte("video"))
	if err != nil {
		t.Fatal(err)
	}
	live = filepath.Join(root, live)
	past := time.Now().Add(-48 * time.Hour)
	for _, path := range []string{old, live} {
		if err = os.Chtimes(path, past, past); err != nil {
			t.Fatal(err)
		}
	}
	if err = s.SweepTemporary(t.Context(), time.Now().Add(-24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("old file", err)
	}
	for _, path := range []string{fresh, live} {
		if _, err = os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
}

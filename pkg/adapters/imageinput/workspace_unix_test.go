//go:build darwin || linux

package imageinput

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func inlineImage() []Field {
	return []Field{{Name: "image_url", URL: "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes)}}
}

func requireNoFiles(t *testing.T, directory string) {
	t.Helper()
	if found, err := os.ReadDir(directory); err != nil || len(found) != 0 {
		t.Fatalf("%s holds %v: %v", directory, found, err)
	}
}

func TestAttachmentsStayInTheWorkspaceThatWasOpened(t *testing.T) {
	workspace := filepath.Join(t.TempDir(), "workspace")
	moved := workspace + "-moved"
	if err := os.Mkdir(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	opened, err := os.OpenRoot(workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	if err := errors.Join(os.Rename(workspace, moved), os.Mkdir(workspace, 0o700)); err != nil {
		t.Fatal(err)
	}
	fetcher := Fetcher{OpenWorkspace: func() (*os.Root, error) { return opened.OpenRoot(".") }}
	set, err := fetcher.Materialize(context.Background(), workspace, inlineImage())
	if err != nil {
		t.Fatal(err)
	}
	image := set.Images[0]
	if image.Path != filepath.Join(workspace, filepath.FromSlash(image.Relative)) {
		t.Errorf("the client would look for its image in %s", image.Path)
	}
	if raw, err := os.ReadFile(filepath.Join(moved, filepath.FromSlash(image.Relative))); err != nil || string(raw) != string(pngBytes) {
		t.Errorf("the image is not in the workspace that was opened: %v", err)
	}
	requireNoFiles(t, workspace)
	if err := set.Cleanup(); err != nil {
		t.Error(err)
	}
	requireNoFiles(t, workspace)
	assertNoInputFiles(t, moved)
}

func TestAWorkspaceThatCannotBeOpenedIsReported(t *testing.T) {
	gone, workspace := errors.New("the workspace is gone"), t.TempDir()
	fetcher := Fetcher{OpenWorkspace: func() (*os.Root, error) { return nil, gone }}
	if _, err := fetcher.Materialize(context.Background(), workspace, inlineImage()); !errors.Is(err, gone) {
		t.Fatalf("reported %v", err)
	}
	requireNoFiles(t, workspace)
}

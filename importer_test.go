package main

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tus/tusd/v2/pkg/filestore"
	tusd "github.com/tus/tusd/v2/pkg/handler"
)

var mp3 = append([]byte("ID3\x04\x00\x00\x00\x00\x00\x00"), make([]byte, 100)...)

func makeZip(add func(*zip.Writer)) *bytes.Reader {
	var b bytes.Buffer
	zw := zip.NewWriter(&b)
	add(zw)
	zw.Close()
	return bytes.NewReader(b.Bytes())
}

func file(zw *zip.Writer, name string, mode fs.FileMode, body []byte) {
	h := &zip.FileHeader{Name: name, Method: zip.Deflate}
	h.SetMode(mode)
	w, _ := zw.CreateHeader(h)
	w.Write(body)
}

func TestUnzip(t *testing.T) {
	src := makeZip(func(zw *zip.Writer) {
		file(zw, "Album/01 ok.mp3", 0o644, mp3)
		file(zw, "../../escape.mp3", 0o644, mp3)
		file(zw, "/abs.mp3", 0o644, mp3)
		file(zw, `..\win.mp3`, 0o644, mp3)
		file(zw, "Album/link.mp3", fs.ModeSymlink|0o777, []byte("/etc/passwd"))
		file(zw, "Album/fake.mp3", 0o644, []byte("<script>alert(1)</script>"))
		file(zw, "Album/run.sh", 0o755, []byte("#!/bin/sh"))
		file(zw, "Album/cover.jpg", 0o644, []byte{0xFF, 0xD8, 0xFF, 0xE0})
		file(zw, "Album/inner.zip", 0o644, []byte("PK\x03\x04"))
		file(zw, "__MACOSX/Album/._01 ok.mp3", 0o644, mp3)
		file(zw, "Album/ctrl\x01.mp3", 0o644, mp3)
	})
	dst := filepath.Join(t.TempDir(), "out")
	j := &job{}
	budget := int64(1 << 20)
	if err := unzip(j, src, src.Size(), dst, &budget); err != nil {
		t.Fatal(err)
	}
	var got []string
	filepath.WalkDir(filepath.Dir(dst), func(p string, d fs.DirEntry, _ error) error {
		if !d.IsDir() {
			rel, _ := filepath.Rel(dst, p)
			got = append(got, rel)
		}
		return nil
	})
	want := "Album/01 ok.mp3,Album/ctrl.mp3"
	if strings.Join(got, ",") != want {
		t.Errorf("written %v, want %s; skipped %v", got, want, j.Skipped)
	}
	if len(j.Skipped) != 8 {
		t.Errorf("skipped %d, want 8: %v", len(j.Skipped), j.Skipped)
	}
}

func TestUnzipBomb(t *testing.T) {
	src := makeZip(func(zw *zip.Writer) {
		file(zw, "big.flac", 0o644, append([]byte("fLaC"), bytes.Repeat([]byte{0}, 4<<20)...))
	})
	if src.Size() > 64<<10 {
		t.Fatalf("test zip not compressed: %d bytes", src.Size())
	}
	budget := int64(1 << 20)
	err := unzip(&job{}, src, src.Size(), filepath.Join(t.TempDir(), "out"), &budget)
	if err != errBudget {
		t.Fatalf("got %v, want errBudget", err)
	}
	if budget >= 0 {
		t.Errorf("budget %d not exhausted", budget)
	}
}

func TestCleanPath(t *testing.T) {
	for in, want := range map[string]string{
		"Artist/Album/01.mp3":             "Artist/Album/01.mp3",
		"a/./b.mp3":                       "",
		"../x.mp3":                        "",
		"/x.mp3":                          "",
		"null":                            "",
		"a//b.mp3":                        "",
		"a/\x00\x01..\x02/b":              "",
		strings.Repeat("é", 150) + ".mp3": strings.Repeat("é", 98) + ".mp3",
	} {
		got, _ := cleanPath(in)
		if got != want {
			t.Errorf("cleanPath(%q) = %q, want %q", in, got, want)
		}
	}
}

// A line longer than any buffer must not leave the child blocked on its pipe.
func TestLogRunLongLine(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	j := &job{}
	cmd := exec.CommandContext(ctx, "sh", "-c", "head -c 1000000 /dev/zero | tr '\\0' x; echo; echo end")
	if err := logRun(j, cmd, t.TempDir(), 0); err != nil {
		t.Fatal(err)
	}
	if len(j.Log) != 2 || j.Log[1] != "end" {
		t.Errorf("got %d lines", len(j.Log))
	}
}

func TestLogRunStopsGrowth(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", `head -c 2000 /dev/zero > "$0/grown"; exec sleep 60`, dir)
	if err := logRun(&job{}, cmd, dir, 1000); err == nil {
		t.Error("no error for a grown folder")
	}
	if ctx.Err() != nil {
		t.Error("the command was not stopped")
	}
}

func TestUnzipHugeFileList(t *testing.T) {
	name := strings.Repeat("x", 60000)
	src := makeZip(func(zw *zip.Writer) {
		for range maxZipDir/len(name) + 1 {
			file(zw, name, 0o644, nil)
		}
	})
	j := &job{}
	budget := int64(1 << 20)
	if err := unzip(j, src, src.Size(), filepath.Join(t.TempDir(), "a"), &budget); err != nil {
		t.Fatal(err)
	}
	if len(j.Skipped) != 1 || !strings.HasSuffix(j.Skipped[0], "file list too large") {
		t.Errorf("skipped %d, want only the zip", len(j.Skipped))
	}
}

func TestQuotaParallelCreates(t *testing.T) {
	oldUploads, oldJobs := uploadsDir, jobsDir
	defer func() { uploadsDir, jobsDir = oldUploads, oldJobs }()
	uploadsDir, jobsDir = t.TempDir(), t.TempDir()
	store := quotaStore{filestore.New(uploadsDir)}
	var created atomic.Int64
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			if _, err := store.NewUpload(context.Background(), tusd.FileInfo{Size: maxFileSize}); err == nil {
				created.Add(1)
			}
		})
	}
	wg.Wait()
	if n := created.Load(); n != stagingQuota/maxFileSize {
		t.Errorf("created %d uploads, want %d", n, stagingQuota/maxFileSize)
	}
}

func TestStartScanErrorHidesLogin(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	old := navidromeURL
	defer func() { navidromeURL = old }()
	navidromeURL = srv.URL
	got := startScan(&job{scan: url.Values{"u": {"alice"}, "t": {"tokentoken"}, "s": {"saltsalt"}}})
	if !strings.HasPrefix(got, "not started: ") || strings.Contains(got, "tokentoken") || strings.Contains(got, "saltsalt") {
		t.Errorf("got %q", got)
	}
}

func TestReplace(t *testing.T) {
	lib := t.TempDir()
	oldRoot := musicRoot
	defer func() { musicRoot = oldRoot }()
	musicRoot = filepath.Dir(lib) + "/"
	write := func(p, body string) {
		os.MkdirAll(filepath.Dir(p), 0o700)
		os.WriteFile(p, []byte(body), 0o600)
	}
	src, dst := filepath.Join(t.TempDir(), "new.flac"), filepath.Join(lib, "A/B/01 T.flac")
	write(src, "new")
	write(dst, "old")
	if err := moveFile(src, dst, false); !errors.Is(err, os.ErrExist) {
		t.Fatalf("without replace: %v", err)
	}
	if err := moveFile(src, dst, true); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "new" {
		t.Errorf("dst holds %q", b)
	}
	write(filepath.Join(lib, "A/B/01 T.mp3"), "old")
	j := &job{libs: []library{{ID: 1, Path: lib}}}
	j.remove(song{LibraryID: 1, Path: "A/B/01 T.mp3"}, dst)
	j.remove(song{LibraryID: 1, Path: "A/B/01 T.flac"}, dst) // the new file itself
	j.remove(song{LibraryID: 1, Path: "../escape.mp3"}, dst)
	j.remove(song{LibraryID: 2, Path: "A/B/01 T.flac"}, dst)
	if _, err := os.Stat(filepath.Join(lib, "A/B/01 T.mp3")); !errors.Is(err, os.ErrNotExist) {
		t.Error("old file not removed")
	}
	if _, err := os.Stat(dst); err != nil {
		t.Error("new file removed")
	}
	if strings.Join(j.Replaced, ",") != "A/B/01 T.mp3" || strings.Join(j.rescan, ",") != "1:A/B" {
		t.Errorf("replaced %v, rescan %v", j.Replaced, j.rescan)
	}
}

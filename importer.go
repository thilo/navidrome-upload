package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	maxZipEntries = 5000
	maxZipDir     = 8 << 20 // bytes of a zip's file list
	maxLogLines   = 300
	// What beets may add to a job's folder: its database, covers, new tags.
	maxJobGrowth = 512 << 20
)

type job struct {
	ID      string    `json:"id"`
	State   string    `json:"state"` // queued, running, done, failed
	Error   string    `json:"error,omitempty"`
	Log     []string  `json:"log"`
	Skipped []string  `json:"skipped"`
	Targets []string  `json:"targets"` // folders written, relative to the library
	Scan    string    `json:"scan,omitempty"`
	Started time.Time `json:"-"`

	lib     library
	uploads []string
	token   string     // the importing admin's, for the duplicate check
	scan    url.Values // their Subsonic login, for startScan
}

func (j *job) finished() bool { return j.State == "done" || j.State == "failed" }

func (j *job) skip(name, why string) {
	jobsMu.Lock()
	j.Skipped = append(j.Skipped, name+": "+why)
	jobsMu.Unlock()
}

var (
	jobsMu sync.Mutex
	jobs   = map[string]*job{}
	queue  = make(chan *job, 16)
	// tusd's filestore names uploads with 32 hex characters.
	uploadID = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

func handleImport(w http.ResponseWriter, r *http.Request) {
	libs, _, err := auth(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	var req struct {
		Library int      `json:"library"`
		Uploads []string `json:"uploads"`
		// The web UI's Subsonic token: startScan accepts no other login.
		Subsonic struct{ U, T, S string } `json:"subsonic"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil || len(req.Uploads) == 0 {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	j := &job{ID: randomID(), State: "queued", Log: []string{}, Skipped: []string{}, Targets: []string{}, Started: time.Now()}
	for _, l := range libs {
		if l.ID == req.Library {
			j.lib = l
		}
	}
	// Navidrome reports the path it reads; this container mounts the same
	// volume at the same place.
	if j.lib.Path == "" || !strings.HasPrefix(filepath.Clean(j.lib.Path)+"/", musicRoot) {
		http.Error(w, "unknown library", http.StatusBadRequest)
		return
	}
	for _, id := range req.Uploads {
		if !uploadID.MatchString(id) {
			http.Error(w, "bad upload id", http.StatusBadRequest)
			return
		}
	}
	j.uploads = req.Uploads
	j.token = r.Header.Get("X-ND-Authorization")
	j.scan = url.Values{"u": {req.Subsonic.U}, "t": {req.Subsonic.T}, "s": {req.Subsonic.S}}
	select {
	case queue <- j:
	default:
		http.Error(w, "too many imports queued", http.StatusServiceUnavailable)
		return
	}
	jobsMu.Lock()
	jobs[j.ID] = j
	jobsMu.Unlock()
	writeJSON(w, map[string]string{"id": j.ID})
}

func handleJob(w http.ResponseWriter, r *http.Request) {
	jobsMu.Lock()
	defer jobsMu.Unlock()
	j, ok := jobs[r.PathValue("id")]
	if !ok {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, j)
}

// worker runs one import at a time: beets is the heavy part and the library
// lives on one network share.
func worker(log *slog.Logger) {
	for j := range queue {
		setState(j, "running", "")
		err := runJob(j)
		os.RemoveAll(filepath.Join(jobsDir, j.ID))
		if len(j.Targets) > 0 {
			scan := startScan(j)
			jobsMu.Lock()
			j.Scan = scan
			jobsMu.Unlock()
		}
		j.token, j.scan = "", nil
		if err != nil {
			log.Error("import", "job", j.ID, "err", err)
			setState(j, "failed", err.Error())
		} else {
			log.Info("import", "job", j.ID, "folders", len(j.Targets), "skipped", len(j.Skipped))
			setState(j, "done", "")
		}
	}
}

func setState(j *job, state, msg string) {
	jobsMu.Lock()
	j.State, j.Error = state, msg
	jobsMu.Unlock()
}

func runJob(j *job) error {
	dir := filepath.Join(jobsDir, j.ID)
	in := filepath.Join(dir, "in")
	if err := os.MkdirAll(in, 0o700); err != nil {
		return err
	}
	budget := int64(stagingQuota) - stagingUsed()
	for _, id := range j.uploads {
		data := filepath.Join(uploadsDir, id)
		err := stage(j, data, in, &budget)
		os.Remove(data)
		os.Remove(data + ".info")
		os.Remove(data + ".lock")
		if err != nil {
			return err
		}
	}

	// beets tags and files the tracks into out/, still on local disk, with a
	// fresh database that holds only this import. Only tracks that pass the
	// duplicate check then move on into the library.
	out := filepath.Join(dir, "out")
	db := filepath.Join(dir, "library.db")
	limit := dirSize(dir) + maxJobGrowth
	beet := func(args ...string) *exec.Cmd {
		// Tags are parsed here, and a compressed one can unpack to any size, so
		// the kernel caps beets' memory (KiB) and CPU time (seconds). OpenBLAS
		// reserves address space per thread.
		cmd := exec.Command("sh", append([]string{"-c", `ulimit -v 1048576 -t 3600 && exec beet "$@"`, "beet",
			"-c", "/etc/beets/config.yaml", "-l", db, "-d", out}, args...)...)
		cmd.Env = append(os.Environ(), "BEETSDIR="+dir, "HOME="+dir, "OPENBLAS_NUM_THREADS=1")
		return cmd
	}
	run := func(args ...string) error { return logRun(j, beet(args...), dir, limit) }
	if err := run("import", in); err != nil {
		return fmt.Errorf("beets: %w", err)
	}
	// An as-is import changes only beets' database; Navidrome reads the files,
	// so write what fromfolder filled in.
	if err := run("write"); err != nil {
		return fmt.Errorf("beets write: %w", err)
	}
	// Album matching needs an album; tracks that came without one are matched
	// one by one instead, again only where the match is certain. beets 2.14
	// crashes re-importing them in place (-L) once their album empties, so they
	// leave the database (not the disk) and are imported again as singles.
	singles, err := beet("ls", "-f", "$path", "album::^$").Output()
	if err != nil {
		return fmt.Errorf("beets ls: %w", err)
	}
	paths := strings.FieldsFunc(string(singles), func(r rune) bool { return r == '\n' })
	if len(paths) > 0 {
		if err := run("rm", "-f", "album::^$"); err != nil {
			return fmt.Errorf("beets rm: %w", err)
		}
		// As a folder: beets unpacks a file named on its command line if it is
		// also an archive, which a playable mp3 can be, past unzip's limits.
		// The names carry nothing fromfolder would take for a tag.
		dir := filepath.Join(dir, "singles")
		if err := os.Mkdir(dir, 0o700); err != nil {
			return err
		}
		for i, p := range paths {
			if err := os.Rename(p, filepath.Join(dir, fmt.Sprintf("track-%d%s", i, filepath.Ext(p)))); err != nil {
				return err
			}
		}
		if err := run("import", "-s", dir); err != nil {
			return fmt.Errorf("beets single tracks: %w", err)
		}
	}
	// JSON, so that no tag can pass for another field or track.
	listing, err := beet("export", "-l", "-f", "json", "-i", "mb_trackid,albumartist,artist,album,title,path").Output()
	if err != nil {
		return fmt.Errorf("beets export: %w", err)
	}
	var files []struct {
		MBID                                    string `json:"mb_trackid"`
		AlbumArtist, Artist, Album, Title, Path string
	}
	if err := json.Unmarshal(listing, &files); err != nil {
		return fmt.Errorf("beets export: %w", err)
	}

	// beets names a second copy "<name>.1.mp3"; shorter paths first keeps
	// the unsuffixed one.
	sort.SliceStable(files, func(a, b int) bool { return len(files[a].Path) < len(files[b].Path) })
	seen := map[string]bool{}
	albums := map[string]string{} // out/ album folder -> library folder
	for _, f := range files {
		t := track{mbid: f.MBID, albumArtist: f.AlbumArtist, artist: f.Artist, album: f.Album, title: f.Title}
		rel, err := filepath.Rel(out, f.Path)
		if err != nil || !filepath.IsLocal(rel) {
			j.skip(f.Path, "outside the import folder")
			continue
		}
		key := strings.ToLower(t.artist + "\x1f" + t.album + "\x1f" + t.title)
		switch dup, err := inLibrary(j.token, t); {
		case err != nil:
			return fmt.Errorf("duplicate check: %w", err)
		case seen[key] || (t.mbid != "" && seen[t.mbid]):
			j.skip(rel, "duplicate within this upload")
			continue
		case dup:
			j.skip(rel, "already in the library")
			continue
		}
		seen[key], seen[t.mbid] = true, true
		dst := filepath.Join(j.lib.Path, rel)
		if err := moveFile(f.Path, dst); errors.Is(err, os.ErrExist) {
			j.skip(rel, "a file with that name is already in the library")
			continue
		} else if err != nil {
			return err
		}
		if _, ok := albums[filepath.Dir(f.Path)]; !ok {
			albums[filepath.Dir(f.Path)] = filepath.Dir(dst)
			jobsMu.Lock()
			j.Targets = append(j.Targets, filepath.Dir(rel))
			jobsMu.Unlock()
		}
	}
	// fetchart's cover for a MusicBrainz match follows its album, unless the
	// library folder has one already.
	for src, dst := range albums {
		moveFile(filepath.Join(src, "cover.jpg"), filepath.Join(dst, "cover.jpg"))
	}

	// beets moves what it imports; anything still here was not imported.
	filepath.WalkDir(in, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			rel, _ := filepath.Rel(in, p)
			j.skip(rel, "not imported by beets (unreadable tags?)")
		}
		return nil
	})
	return nil
}

// startScan has Navidrome scan just the folders this import wrote. Without
// it they still appear after the scheduled scan.
func startScan(j *job) string {
	q := url.Values{"v": {"1.16.1"}, "c": {"navidrome-upload"}, "f": {"json"}}
	for k, v := range j.scan {
		q[k] = v
	}
	for _, t := range j.Targets {
		q.Add("target", fmt.Sprintf("%d:%s", j.lib.ID, t))
	}
	resp, err := http.Get(navidromeURL + "/rest/startScan?" + q.Encode())
	if err != nil {
		// Unwrapped: the outer error quotes the URL, which carries the login.
		return fmt.Sprintf("not started: %v", errors.Unwrap(err))
	}
	defer resp.Body.Close()
	var body struct {
		R struct {
			Status string
			Error  struct{ Message string }
		} `json:"subsonic-response"`
	}
	if json.NewDecoder(resp.Body).Decode(&body); body.R.Status != "ok" {
		return "not started: " + body.R.Error.Message + "; the scheduled scan picks the folders up"
	}
	return "started"
}

type track struct{ mbid, albumArtist, artist, album, title string }

// inLibrary asks Navidrome, which indexes the whole music folder however the
// files got there, whether t is already in any library: the same MusicBrainz
// recording, or the same title and album by the same artist.
func inLibrary(token string, t track) (bool, error) {
	same := func(a, b string) bool { return a != "" && strings.EqualFold(a, b) }
	queries := []string{t.title + " " + t.album}
	if t.mbid != "" {
		// Navidrome's title filter also matches recording IDs exactly.
		queries = append(queries, t.mbid)
	}
	for _, q := range queries {
		if strings.TrimSpace(q) == "" {
			continue
		}
		// ponytail: one page of 500 matches; a title+album shared by more
		// songs than that could hide a duplicate.
		u := navidromeURL + "/api/song?" + url.Values{"title": {q}, "missing": {"false"}, "_start": {"0"}, "_end": {"500"}}.Encode()
		req, _ := http.NewRequest(http.MethodGet, u, nil)
		req.Header.Set("X-ND-Authorization", token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return false, err
		}
		var songs []struct {
			Title, Album, Artist, AlbumArtist string
			MbzRecordingID                    string `json:"mbzRecordingID"`
		}
		err = json.NewDecoder(resp.Body).Decode(&songs)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || err != nil {
			return false, fmt.Errorf("navidrome answered %s", resp.Status)
		}
		for _, s := range songs {
			if same(t.mbid, s.MbzRecordingID) ||
				(same(t.title, s.Title) && same(t.album, s.Album) &&
					(same(t.artist, s.Artist) || same(t.albumArtist, s.AlbumArtist) || same(t.artist, s.AlbumArtist))) {
				return true, nil
			}
		}
	}
	return false, nil
}

// moveFile moves src to dst across filesystems, creating dst's folder, and
// fails with os.ErrExist rather than replace a file.
func moveFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(dst)
		return err
	}
	return os.Remove(src)
}

// logRun runs cmd with its output in the job's log, and kills it once dir
// holds more than limit bytes: beets writes compressed tags back unpacked, so
// a small file can grow to any size.
func logRun(j *job, cmd *exec.Cmd, dir string, limit int64) error {
	out, _ := cmd.StdoutPipe()
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan struct{})
	go func() {
		for dirSize(dir) <= limit {
			select {
			case <-done:
				return
			case <-time.After(time.Second):
			}
		}
		cmd.Process.Kill()
	}()
	// Read to the end whatever the line length: beets blocks on a full pipe.
	// The log keeps what fits the reader's buffer.
	r := bufio.NewReader(out)
	rest := false
	for line, more, err := r.ReadLine(); err == nil; line, more, err = r.ReadLine() {
		jobsMu.Lock()
		if !rest && len(j.Log) < maxLogLines {
			j.Log = append(j.Log, string(line))
		}
		jobsMu.Unlock()
		rest = more
	}
	err := cmd.Wait()
	close(done)
	if dirSize(dir) > limit {
		return errors.New("the tagged files take too much space")
	}
	return err
}

// stage puts one finished upload into the job's input folder: a zip is
// unpacked, anything else is moved. Only a full staging budget fails the job;
// a bad file is skipped and reported.
func stage(j *job, data, in string, budget *int64) error {
	info, err := readInfo(data + ".info")
	if err != nil {
		j.skip("upload "+filepath.Base(data), "not found")
		return nil
	}
	name := info.MetaData["filename"]
	fi, err := os.Stat(data)
	if err != nil || fi.Size() != info.Size {
		j.skip(name, "upload not finished")
		return nil
	}
	kind := kinds[strings.ToLower(filepath.Ext(name))]
	f, err := os.Open(data)
	if err != nil {
		return err
	}
	defer f.Close()
	head := make([]byte, 12)
	n, _ := io.ReadFull(f, head)
	if sniff(head[:n]) != kind {
		j.skip(name, "content is not "+kind)
		return nil
	}

	// relativePath is set when a folder was dropped.
	rel, ok := cleanPath(info.MetaData["relativePath"])
	if !ok {
		rel, ok = cleanPath(name)
	}
	if !ok {
		j.skip(name, "unusable file name")
		return nil
	}
	if kind == "zip" {
		dst := filepath.Join(in, strings.TrimSuffix(rel, filepath.Ext(rel)))
		return unzip(j, f, fi.Size(), dst, budget)
	}
	dst := filepath.Join(in, rel)
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	if _, err := os.Lstat(dst); err == nil {
		j.skip(name, "a file with that name is already in this import")
		return nil
	}
	// Same disk, so a rename; the upload already counts against the quota.
	return os.Rename(data, dst)
}

var errBudget = errors.New("unpacked archive exceeds the free upload space")

// cappedReader fails once more than left bytes are read.
type cappedReader struct {
	r    io.ReaderAt
	left int64
}

func (c *cappedReader) ReadAt(p []byte, off int64) (int, error) {
	if c.left -= int64(len(p)); c.left < 0 {
		return 0, errors.New("file list too large")
	}
	return c.r.ReadAt(p, off)
}

// unzip writes only regular files with an accepted extension and matching
// content, under dst. Entry names and declared sizes are not trusted: names go
// through cleanPath, and every written byte is counted against the staging
// budget, which stops zip bombs.
func unzip(j *job, src io.ReaderAt, size int64, dst string, budget *int64) error {
	// NewReader loads the whole file list before its entries can be counted,
	// so it gets a limited read; the entries' contents are not limited here.
	capped := &cappedReader{src, maxZipDir}
	zr, err := zip.NewReader(capped, size)
	if err != nil && !errors.Is(err, zip.ErrInsecurePath) {
		j.skip(filepath.Base(dst)+".zip", "not a readable zip: "+err.Error())
		return nil
	}
	capped.left = 1 << 62
	if len(zr.File) > maxZipEntries {
		j.skip(filepath.Base(dst)+".zip", fmt.Sprintf("more than %d entries", maxZipEntries))
		return nil
	}
	for _, f := range zr.File {
		name := strings.ReplaceAll(f.Name, `\`, "/")
		base := path.Base(name)
		if f.FileInfo().IsDir() || strings.HasPrefix(name, "__MACOSX/") || strings.HasPrefix(base, "._") || base == ".DS_Store" {
			continue
		}
		kind := kinds[strings.ToLower(path.Ext(base))]
		rel, ok := cleanPath(name)
		switch {
		case !f.Mode().IsRegular():
			j.skip(name, "not a regular file")
			continue
		case !ok:
			j.skip(name, "unsafe path")
			continue
		case kind == "" || kind == "zip":
			j.skip(name, "not an audio file")
			continue
		}
		err := extract(f, filepath.Join(dst, rel), kind, budget)
		if errors.Is(err, errBudget) {
			return err
		}
		if err != nil {
			j.skip(name, err.Error())
		}
	}
	return nil
}

func extract(f *zip.File, dst, kind string, budget *int64) (err error) {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	head := make([]byte, 12)
	n, _ := io.ReadFull(rc, head)
	if sniff(head[:n]) != kind {
		return errors.New("content is not " + kind)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		out.Close()
		if err != nil {
			os.Remove(dst)
		}
	}()
	limit, tooBig := *budget, errBudget
	if limit > maxFileSize {
		limit, tooBig = maxFileSize, errors.New("larger than 1 GiB")
	}
	written, err := io.Copy(out, io.LimitReader(io.MultiReader(bytes.NewReader(head[:n]), rc), limit+1))
	*budget -= written
	if err != nil {
		return err // includes zip.ErrChecksum
	}
	if written > limit {
		return tooBig
	}
	return nil
}

func sniff(b []byte) string {
	switch {
	case bytes.HasPrefix(b, []byte("ID3")), len(b) > 1 && b[0] == 0xFF && b[1]&0xE0 == 0xE0:
		return "mp3"
	case bytes.HasPrefix(b, []byte("fLaC")):
		return "flac"
	case bytes.HasPrefix(b, []byte("OggS")):
		return "ogg"
	case len(b) >= 8 && string(b[4:8]) == "ftyp":
		return "m4a"
	case bytes.HasPrefix(b, []byte("PK\x03\x04")):
		return "zip"
	}
	return ""
}

// cleanPath turns a client-supplied slash path into a relative local one:
// control characters go, each part is capped at 200 bytes keeping its
// extension, and any empty, "." or ".." part rejects the whole path.
func cleanPath(p string) (string, bool) {
	if p == "" || p == "null" || strings.HasPrefix(p, "/") {
		return "", false
	}
	parts := strings.Split(p, "/")
	for i, part := range parts {
		part = strings.TrimSpace(strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return -1
			}
			return r
		}, part))
		if ext := filepath.Ext(part); len(part) > 200 && len(ext) <= 10 {
			stem := strings.TrimSuffix(part, ext)
			for len(stem)+len(ext) > 200 {
				_, size := utf8.DecodeLastRuneInString(stem)
				stem = stem[:len(stem)-size]
			}
			part = stem + ext
		}
		for len(part) > 200 {
			_, size := utf8.DecodeLastRuneInString(part)
			part = part[:len(part)-size]
		}
		if part == "" || part == "." || part == ".." {
			return "", false
		}
		parts[i] = part
	}
	return filepath.Join(parts...), true
}

func randomID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

package app

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func archiveBytes(t *testing.T, format string) []byte {
	t.Helper()
	var b bytes.Buffer
	if format == "zip" {
		w := zip.NewWriter(&b)
		if _, err := w.Create("repo-sha/"); err != nil {
			t.Fatal(err)
		}
		f, err := w.Create("repo-sha/action.yml")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte("name: fixture\n")); err != nil {
			t.Fatal(err)
		}
		executable := &zip.FileHeader{Name: "repo-sha/run.sh"}
		executable.SetMode(0o755)
		f, err = w.CreateHeader(executable)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte("#!/bin/sh\n")); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
	} else {
		g := gzip.NewWriter(&b)
		w := tar.NewWriter(g)
		if err := w.WriteHeader(&tar.Header{Name: "pax_global_header", Typeflag: tar.TypeXGlobalHeader,
			PAXRecords: map[string]string{"comment": "git archive fixture"}}); err != nil {
			t.Fatal(err)
		}
		if err := w.WriteHeader(&tar.Header{Name: "repo-sha/", Mode: 0o755, Typeflag: tar.TypeDir}); err != nil {
			t.Fatal(err)
		}
		data := "name: fixture\n"
		if err := w.WriteHeader(&tar.Header{Name: "repo-sha/action.yml", Size: int64(len(data)), Mode: 0o644}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, data); err != nil {
			t.Fatal(err)
		}
		script := "#!/bin/sh\n"
		if err := w.WriteHeader(&tar.Header{Name: "repo-sha/run.sh", Size: int64(len(script)), Mode: 0o755}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, script); err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(w.Close(), g.Close()); err != nil {
			t.Fatal(err)
		}
	}
	return b.Bytes()
}

func TestUnpackArchivePreservesExecutableMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no POSIX executable permission bit")
	}
	for _, format := range []string{"zip", "tar.gz"} {
		t.Run(format, func(t *testing.T) {
			root := t.TempDir()
			c := &cache{root: filepath.Join(root, "cache"), data: index{Version: 1}}
			e := entry{Host: "github.com", Repo: "o/r", SHA: strings.Repeat("a", 40), Ref: "v1", Format: format}
			archivePath := filepath.Join(root, "archive")
			writeTestFile(t, archivePath, archiveBytes(t, format))
			if err := c.unpackArchive(context.Background(), e, archivePath); err != nil {
				t.Fatal(err)
			}
			unpacked := unpackedEntry(e)
			destination, err := c.destination(unpacked)
			if err != nil {
				t.Fatal(err)
			}
			for name, executable := range map[string]bool{"action.yml": false, "run.sh": true} {
				info, err := os.Stat(filepath.Join(destination, "repo-sha", name))
				if err != nil {
					t.Fatal(err)
				}
				if got := info.Mode().Perm()&0o111 != 0; got != executable {
					t.Errorf("%s executable=%t, want %t (mode %o)", name, got, executable, info.Mode().Perm())
				}
			}
			if present, err := c.present(unpacked); err != nil || !present {
				t.Fatalf("unpacked tree not recognized: %t %v", present, err)
			}
		})
	}
}

func TestUnpackRejectsTraversalAndSymlinks(t *testing.T) {
	for _, format := range []string{"zip", "tar.gz"} {
		for _, special := range []string{"traversal", "symlink"} {
			t.Run(format+"/"+special, func(t *testing.T) {
				var archive bytes.Buffer
				if format == "zip" {
					writer := zip.NewWriter(&archive)
					if _, err := writer.Create("repo-sha/"); err != nil {
						t.Fatal(err)
					}
					if special == "traversal" {
						file, err := writer.Create("repo-sha/../repo-sha/escape")
						if err != nil {
							t.Fatal(err)
						}
						_, err = io.WriteString(file, "bad")
						if err != nil {
							t.Fatal(err)
						}
					} else {
						header := &zip.FileHeader{Name: "repo-sha/link"}
						header.SetMode(os.ModeSymlink | 0o777)
						file, err := writer.CreateHeader(header)
						if err != nil {
							t.Fatal(err)
						}
						if _, err := io.WriteString(file, "../../outside"); err != nil {
							t.Fatal(err)
						}
					}
					if err := writer.Close(); err != nil {
						t.Fatal(err)
					}
				} else {
					gzipWriter := gzip.NewWriter(&archive)
					writer := tar.NewWriter(gzipWriter)
					if err := writer.WriteHeader(&tar.Header{Name: "repo-sha/", Mode: 0o755, Typeflag: tar.TypeDir}); err != nil {
						t.Fatal(err)
					}
					if special == "traversal" {
						data := []byte("bad")
						if err := writer.WriteHeader(&tar.Header{Name: "repo-sha/../repo-sha/escape", Mode: 0o644, Size: int64(len(data))}); err != nil {
							t.Fatal(err)
						}
						if _, err := writer.Write(data); err != nil {
							t.Fatal(err)
						}
					} else if err := writer.WriteHeader(&tar.Header{Name: "repo-sha/link", Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: "../../outside"}); err != nil {
						t.Fatal(err)
					}
					if err := errors.Join(writer.Close(), gzipWriter.Close()); err != nil {
						t.Fatal(err)
					}
				}
				root := t.TempDir()
				archivePath := filepath.Join(root, "archive")
				writeTestFile(t, archivePath, archive.Bytes())
				c := &cache{root: filepath.Join(root, "cache")}
				e := entry{Repo: "o/r", SHA: strings.Repeat("a", 40), Format: format}
				if err := c.unpackArchive(context.Background(), e, archivePath); err == nil {
					t.Fatal("unsafe archive entry accepted")
				}
				destination, err := c.destination(unpackedEntry(e))
				if err != nil {
					t.Fatal(err)
				}
				if _, err := os.Lstat(destination); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("failed extraction published a tree: %v", err)
				}
			})
		}
	}
}

func TestDownloadCreatesOneUnpackedTreeForBothFormats(t *testing.T) {
	c, release, err := openCache(filepath.Join(t.TempDir(), "cache"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	sha := strings.Repeat("a", 40)
	entries := []entry{
		{Host: "github.com", Repo: "o/r", SHA: sha, Ref: "v1", Format: "zip"},
		{Host: "github.com", Repo: "o/r", SHA: sha, Ref: "v1", Format: "tar.gz"},
	}
	g, _ := newGitHub("github.com")
	g.names["github.com/o/r"] = "o/r"
	calls := 0
	g.clients[g.home] = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		format := "tar.gz"
		if strings.Contains(r.URL.Path, "/zipball/") {
			format = "zip"
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(archiveBytes(t, format))), Header: http.Header{}}, nil
	})}
	var output bytes.Buffer
	c.jsonOutput = true
	if err := c.download(context.Background(), g, entries, false, false, &output, io.Discard); err != nil {
		t.Fatal(err)
	}
	output.Reset()
	if err := c.download(context.Background(), g, entries, false, true, &output, io.Discard); err != nil {
		t.Fatal(err)
	}
	var report downloadReport
	if err := json.Unmarshal(output.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if calls != 2 || report.Downloaded != 0 || report.Cached != 2 || report.Unpacked != 1 || report.Failed != 0 ||
		len(report.Results) != 2 || report.Results[0].UnpackStatus != "unpacked" ||
		report.Results[1].UnpackStatus != "reused" {
		t.Fatalf("calls=%d report=%+v", calls, report)
	}
	if len(c.data.Entries) != 3 {
		t.Fatalf("metadata entries=%d, want two archives and one unpacked tree", len(c.data.Entries))
	}
}

func downloadWithFixtures(t *testing.T, c *cache, entries []entry, dry, unpack bool) downloadReport {
	t.Helper()
	g, _ := newGitHub("github.com")
	g.names["github.com/o/r"] = "o/r"
	g.clients[g.home] = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		format := "tar.gz"
		if strings.Contains(r.URL.Path, "/zipball/") {
			format = "zip"
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(archiveBytes(t, format))), Header: http.Header{}}, nil
	})}
	var output bytes.Buffer
	c.jsonOutput = true
	if err := c.download(context.Background(), g, entries, dry, unpack, &output, io.Discard); err != nil {
		t.Fatal(err)
	}
	var report downloadReport
	if err := json.Unmarshal(output.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	return report
}

func TestDownloadUnpackModes(t *testing.T) {
	c, release, err := openCache(filepath.Join(t.TempDir(), "cache"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	e := entry{Host: "github.com", Repo: "o/r", SHA: strings.Repeat("a", 40), Ref: "v1", Format: "tar.gz"}
	unpackedPath, err := c.destination(unpackedEntry(e))
	if err != nil {
		t.Fatal(err)
	}

	report := downloadWithFixtures(t, c, []entry{e}, false, false)
	if report.Unpacked != 0 || report.Results[0].UnpackStatus != "" {
		t.Fatalf("unpacked without opt-in: %+v", report)
	}
	if _, err := os.Lstat(unpackedPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("default download created unpacked tree: %v", err)
	}

	report = downloadWithFixtures(t, c, []entry{e}, true, true)
	if report.PlannedUnpacked != 1 || report.Results[0].UnpackStatus != "planned" {
		t.Fatalf("dry-run report: %+v", report)
	}
	if _, err := os.Lstat(unpackedPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry run created unpacked tree: %v", err)
	}
	for _, recorded := range c.data.Entries {
		if recorded.Unpacked {
			t.Fatal("dry run recorded unpacked metadata")
		}
	}

	report = downloadWithFixtures(t, c, []entry{e}, false, true)
	if report.Unpacked != 1 || report.Results[0].UnpackStatus != "unpacked" {
		t.Fatalf("unpack report: %+v", report)
	}
	report = downloadWithFixtures(t, c, []entry{e}, false, true)
	if report.Unpacked != 0 || report.CachedUnpacked != 1 || report.Results[0].UnpackStatus != "cached" {
		t.Fatalf("rerun report: %+v", report)
	}
}

func TestExtractedModeNormalizesArchiveModes(t *testing.T) {
	for _, test := range []struct {
		mode      os.FileMode
		directory bool
		want      os.FileMode
	}{
		{0o500, true, 0o755}, {0o000, true, 0o755}, {0o777 | os.ModeSetgid, true, 0o755},
		{0o600, false, 0o644}, {0o000, false, 0o644}, {0o4755, false, 0o755}, {0o100, false, 0o755}, {0o664, false, 0o644},
	} {
		if got := extractedMode(test.mode, test.directory); got != test.want {
			t.Errorf("extractedMode(%o, dir=%t) = %o, want %o", test.mode, test.directory, got, test.want)
		}
	}
}

func TestUnpackedTreeWithRestrictiveDirectoryModesIsRemovable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no POSIX directory modes")
	}
	var archive bytes.Buffer
	gzipWriter := gzip.NewWriter(&archive)
	writer := tar.NewWriter(gzipWriter)
	for _, header := range []*tar.Header{
		{Name: "repo/", Mode: 0o755, Typeflag: tar.TypeDir},
		{Name: "repo/locked/", Mode: 0o000, Typeflag: tar.TypeDir},
		{Name: "repo/locked/file", Mode: 0o000, Size: 1},
	} {
		if err := writer.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if header.Size > 0 {
			if _, err := writer.Write([]byte("x")); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := errors.Join(writer.Close(), gzipWriter.Close()); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	archivePath := filepath.Join(root, "archive")
	writeTestFile(t, archivePath, archive.Bytes())
	c := &cache{root: filepath.Join(root, "cache")}
	e := entry{Repo: "o/r", SHA: strings.Repeat("a", 40), Format: "tar.gz"}
	if err := c.unpackArchive(context.Background(), e, archivePath); err != nil {
		t.Fatal(err)
	}
	destination, err := c.destination(unpackedEntry(e))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := directorySize(context.Background(), destination); err != nil {
		t.Fatalf("tree not traversable: %v", err)
	}
	if err := os.RemoveAll(destination); err != nil {
		t.Fatalf("tree not removable: %v", err)
	}
}

func TestArchiveOutputPathRejectsWindowsUnsafeNames(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"r/nul", "r/NUL.txt", "r/aux.c", "r/Con", "r/com1", "r/LPT9.log", "r/COM¹", "r/file.", "r/file ", "r/CONIN$", "con/x"} {
		if _, err := archiveOutputPathFor("windows", root, name); err == nil {
			t.Errorf("windows accepted %q", name)
		}
		if _, err := archiveOutputPathFor("linux", root, name); err != nil {
			t.Errorf("linux rejected legitimate name %q: %v", name, err)
		}
	}
	for _, name := range []string{"r/console.js", "r/com10", "r/null", "r/auxiliary", "r/lpt.txt", "r/.github/x"} {
		if _, err := archiveOutputPathFor("windows", root, name); err != nil {
			t.Errorf("windows rejected %q: %v", name, err)
		}
	}
}

func TestUnpackRequiresSingleEnclosingDirectory(t *testing.T) {
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	for _, name := range []string{"one/a.txt", "two/b.txt"} {
		file, err := writer.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(file, "x"); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	archivePath := filepath.Join(root, "archive")
	writeTestFile(t, archivePath, archive.Bytes())
	c := &cache{root: filepath.Join(root, "cache")}
	e := entry{Repo: "o/r", SHA: strings.Repeat("a", 40), Format: "zip"}
	if err := c.unpackArchive(context.Background(), e, archivePath); err == nil {
		t.Fatal("archive with multiple roots was unpacked")
	}
	destination, err := c.destination(unpackedEntry(e))
	if err != nil {
		t.Fatal(err)
	}
	leftovers, err := os.ReadDir(filepath.Dir(destination))
	if err != nil || len(leftovers) != 0 {
		t.Fatalf("failed unpack left %d entries (%v)", len(leftovers), err)
	}
}

func TestUnpackedPresenceRejectsInvalidTrees(t *testing.T) {
	e := entry{Repo: "o/r", SHA: strings.Repeat("a", 40), Format: "tar.gz"}
	marker := func(repo, sha string) []byte {
		b, _ := json.Marshal(unpackedMarker{Version: 1, Repo: repo, SHA: sha})
		return b
	}
	for name, setup := range map[string]func(dir string){
		"missing marker": func(dir string) {
			writeTestFile(t, filepath.Join(dir, "repo", "action.yml"), []byte("x"))
		},
		"mismatched marker": func(dir string) {
			writeTestFile(t, filepath.Join(dir, unpackedMarkerName), marker("o/other", e.SHA))
			writeTestFile(t, filepath.Join(dir, "repo", "action.yml"), []byte("x"))
		},
		"extra file": func(dir string) {
			writeTestFile(t, filepath.Join(dir, unpackedMarkerName), marker(e.Repo, e.SHA))
			writeTestFile(t, filepath.Join(dir, "repo", "action.yml"), []byte("x"))
			writeTestFile(t, filepath.Join(dir, "stray.txt"), []byte("x"))
		},
		"two directories": func(dir string) {
			writeTestFile(t, filepath.Join(dir, unpackedMarkerName), marker(e.Repo, e.SHA))
			writeTestFile(t, filepath.Join(dir, "one", "a"), []byte("x"))
			writeTestFile(t, filepath.Join(dir, "two", "b"), []byte("x"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := &cache{root: filepath.Join(t.TempDir(), "cache")}
			destination, err := c.destination(unpackedEntry(e))
			if err != nil {
				t.Fatal(err)
			}
			setup(destination)
			if present, err := c.present(unpackedEntry(e)); present || err == nil {
				t.Fatalf("invalid tree accepted: present=%t err=%v", present, err)
			}
		})
	}
}

func writeTestFile(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestArchiveValidation(t *testing.T) {
	for _, format := range []string{"zip", "tar.gz"} {
		t.Run(format, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "archive")
			data := archiveBytes(t, format)
			writeTestFile(t, p, data)
			if err := validateArchive(p, format); err != nil {
				t.Fatal(err)
			}

			writeTestFile(t, p, data[:len(data)/2])
			if err := validateArchive(p, format); err == nil {
				t.Fatal("truncated archive accepted")
			}
		})
	}
}

func TestArchiveTraversalAndMultipleRootsRejected(t *testing.T) {
	for _, names := range [][]string{{"../outside", "root/file"}, {"a/file", "b/file"}, {"/absolute/file", "root/file"}} {
		var b bytes.Buffer
		z := zip.NewWriter(&b)
		for _, name := range names {
			w, err := z.Create(name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.Write([]byte("data")); err != nil {
				t.Fatal(err)
			}
		}
		if err := z.Close(); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(t.TempDir(), "bad.zip")
		writeTestFile(t, p, b.Bytes())
		if err := validateArchive(p, "zip"); err == nil {
			t.Fatalf("unsafe archive accepted: %v", names)
		}
	}
}

func TestDownloadReuseAndFormatIndependence(t *testing.T) {
	c, release, err := openCache(filepath.Join(t.TempDir(), "cache"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	sha := strings.Repeat("a", 40)
	es := []entry{
		{Host: "github.com", Repo: "o/r", SHA: sha, Ref: "v1", Format: "zip"},
		{Host: "github.com", Repo: "o/r", SHA: sha, Ref: "v1.0", Format: "zip"},
		{Host: "github.com", Repo: "o/r", SHA: sha, Ref: "v1", Format: "tar.gz"},
	}
	g, _ := newGitHub("github.com")
	g.names["github.com/o/r"] = "o/r"
	calls := 0
	g.clients[g.home] = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		format := "tar.gz"
		if strings.Contains(r.URL.Path, "/zipball/") {
			format = "zip"
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(archiveBytes(t, format))), Header: http.Header{}}, nil
	})}
	for range 2 {
		if err := c.download(context.Background(), g, es, false, false, io.Discard, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 2 || len(c.data.Entries) != 3 {
		t.Fatalf("calls=%d records=%d", calls, len(c.data.Entries))
	}
	p, _ := c.destination(es[2])
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err := c.download(context.Background(), g, es, false, false, io.Discard, io.Discard); err != nil || calls != 3 {
		t.Fatalf("format-specific skip failed: %v calls=%d", err, calls)
	}
}

func TestInvalidDownloadLeavesNoArchiveOrMetadataEntry(t *testing.T) {
	c, release, err := openCache(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	e := entry{Host: "github.com", Repo: "o/r", SHA: strings.Repeat("a", 40), Ref: "v1", Format: "zip"}
	g, _ := newGitHub("github.com")
	g.names["github.com/o/r"] = "o/r"
	g.clients[g.home] = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return response(200, "not an archive"), nil
	})}
	if err := c.download(context.Background(), g, []entry{e, e}, false, false, io.Discard, io.Discard); err == nil {
		t.Fatal("invalid download succeeded")
	}
	if len(c.data.Entries) != 0 {
		t.Fatal("failed download recorded")
	}
	p, _ := c.destination(e)
	if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("failed download left final file")
	}
	files, err := os.ReadDir(filepath.Dir(p))
	if err != nil || len(files) != 0 {
		t.Fatalf("temporary files remain: %v %v", files, err)
	}
}

func TestCacheLockAndReadOnlyDryRun(t *testing.T) {
	root := filepath.Join(t.TempDir(), "absent")
	c, release, err := openCache(root, true)
	if err != nil || c.root != root {
		t.Fatalf("dry open: %v", err)
	}
	release()
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("dry run created cache")
	}
	_, release, err = openCache(root, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, dry := range []bool{false, true} {
		if _, _, err := openCache(root, dry); err == nil {
			t.Fatal("concurrent lock allowed")
		}
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
}

func TestCacheRefusesSymlinkAndCorruptDestination(t *testing.T) {
	c := &cache{root: t.TempDir()}
	e := entry{Repo: "o/r", SHA: strings.Repeat("a", 40), Format: "zip"}
	p, _ := c.destination(e)
	writeTestFile(t, p, []byte("bad"))
	if _, err := c.present(e); err == nil {
		t.Fatal("corrupt cached file accepted")
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "outside")
	writeTestFile(t, target, archiveBytes(t, "zip"))
	if err := os.Symlink(target, p); err != nil {
		t.Skipf("symlink privilege unavailable: %v", err)
	}
	if _, err := c.present(e); err == nil {
		t.Fatal("symlink accepted")
	}
}

func TestCanonicalRepositoryDirectory(t *testing.T) {
	c := &cache{root: t.TempDir()}
	e := entry{Repo: "azure/login", Name: "Azure/login", SHA: strings.Repeat("a", 40), Format: "zip"}
	p, err := c.destination(e)
	if err != nil || filepath.Base(filepath.Dir(p)) != "Azure_login" {
		t.Fatalf("canonical path: %q %v", p, err)
	}
	writeTestFile(t, p, archiveBytes(t, "zip"))
	e.Name = ""
	if cached, err := c.present(e); err != nil || !cached {
		t.Fatalf("unindexed canonical archive not found: %t %v", cached, err)
	}
	e.Name = "../outside"
	if _, err := c.destination(e); err == nil {
		t.Fatal("invalid canonical directory accepted")
	}
	e.Name = "Different/repository"
	if _, err := c.destination(e); err == nil {
		t.Fatal("mismatched canonical repository accepted")
	}
}

func TestCleanupProtectionAndWarnings(t *testing.T) {
	c, release, err := openCache(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	latest, old, pinned, exact := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40), strings.Repeat("d", 40)
	g, _ := newGitHub("github.com")
	g.clients[g.home] = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/tags"):
			return response(200, `[{"name":"v2"},{"name":"v2.0"},{"name":"v1"}]`), nil
		case strings.Contains(r.URL.Path, "/commits/v1"):
			return response(200, `{"sha":"`+old+`"}`), nil
		case strings.Contains(r.URL.Path, "/commits/"):
			return response(200, `{"sha":"`+latest+`"}`), nil
		default:
			return response(200, `{"visibility":"public","full_name":"o/r"}`), nil
		}
	})}
	for _, sha := range []string{latest, old, pinned, exact} {
		e := entry{Host: "github.com", Repo: "o/r", SHA: sha, Format: "zip", Ref: "v1", Pinned: sha == pinned, Exact: sha == exact}
		p, _ := c.destination(e)
		archive := archiveBytes(t, "zip")
		writeTestFile(t, p, archive)
		c.record(e)
		if err := c.unpackArchive(context.Background(), e, p); err != nil {
			t.Fatal(err)
		}
		c.record(unpackedEntry(e))
	}
	unknown := filepath.Join(c.root, "o_r", "unknown.txt")
	writeTestFile(t, unknown, []byte("keep"))
	unknownDirectory := filepath.Join(c.root, "o_r", strings.Repeat("e", 40))
	if err := os.MkdirAll(unknownDirectory, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, dry := range []bool{true, false} {
		var out, stderr bytes.Buffer
		if err := c.cleanup(context.Background(), g, "o/r", 1, 1, []string{"zip"}, nil, dry, &out, &stderr); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(stderr.String(), "warning: preserving unidentified file") ||
			!strings.Contains(stderr.String(), "unknown.txt") || !strings.Contains(stderr.String(), "no unpacked cache metadata") {
			t.Fatalf("missing warning: %s", stderr.String())
		}
		if _, err := os.Stat(unknown); err != nil {
			t.Fatal("unknown file deleted")
		}
		for _, sha := range []string{latest, pinned, exact} {
			p, _ := c.destination(entry{Repo: "o/r", SHA: sha, Format: "zip"})
			if _, err := os.Stat(p); err != nil {
				t.Fatalf("protected file deleted: %s", sha)
			}
			unpackedPath, _ := c.destination(entry{Repo: "o/r", SHA: sha, Format: "zip", Unpacked: true})
			if _, err := os.Stat(unpackedPath); err != nil {
				t.Fatalf("protected unpacked tree deleted: %s", sha)
			}
		}
		p, _ := c.destination(entry{Repo: "o/r", SHA: old, Format: "zip"})
		_, err := os.Stat(p)
		if dry && err != nil || !dry && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("cleanup dry=%t file status: %v", dry, err)
		}
		unpackedPath, _ := c.destination(entry{Repo: "o/r", SHA: old, Format: "zip", Unpacked: true})
		_, err = os.Stat(unpackedPath)
		if dry && err != nil || !dry && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("cleanup dry=%t unpacked tree status: %v", dry, err)
		}
	}
	if _, err := os.Stat(unknownDirectory); err != nil {
		t.Fatal("unidentified directory deleted")
	}
}

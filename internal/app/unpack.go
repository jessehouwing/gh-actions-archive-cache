package app

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
)

const unpackedMarkerName = ".gh-actions-archive-cache-unpacked.json"

type unpackedMarker struct {
	Version int    `json:"version"`
	Repo    string `json:"repo"`
	SHA     string `json:"sha"`
}

func unpackedEntry(e entry) entry {
	e.Unpacked = true
	return e
}

func (c *cache) unpackedPresent(e entry) (bool, error) {
	p, err := c.destination(e)
	if err != nil {
		return false, err
	}
	if err := safeDirectory(c.root, false); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if err := safeDirectory(filepath.Dir(p), false); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if err := safeDirectory(p, false); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("unpacked cache destination %q: %w", p, err)
	}
	markerPath := filepath.Join(p, unpackedMarkerName)
	info, err := os.Lstat(markerPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("unpacked cache destination %q is missing its marker", p)
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("unpacked cache marker %q is not a regular file", markerPath)
	}
	b, err := os.ReadFile(markerPath)
	if err != nil {
		return false, err
	}
	var marker unpackedMarker
	if err := json.Unmarshal(b, &marker); err != nil {
		return false, fmt.Errorf("read unpacked cache marker %q: %w", markerPath, err)
	}
	if marker.Version != 1 || marker.Repo != e.Repo || marker.SHA != e.SHA {
		return false, fmt.Errorf("unpacked cache marker %q does not match %s@%s", markerPath, e.Repo, e.SHA)
	}
	contents, err := os.ReadDir(p)
	if err != nil {
		return false, err
	}
	directories := 0
	for _, content := range contents {
		if content.Name() == unpackedMarkerName {
			continue
		}
		info, err := os.Lstat(filepath.Join(p, content.Name()))
		if err != nil {
			return false, err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return false, fmt.Errorf("unpacked cache destination %q contains unexpected entry %q", p, content.Name())
		}
		directories++
	}
	if directories != 1 {
		return false, fmt.Errorf("unpacked cache destination %q contains %d repository directories", p, directories)
	}
	return true, nil
}

var windowsDeviceNames = map[string]bool{"CON": true, "PRN": true, "AUX": true, "NUL": true, "CONIN$": true, "CONOUT$": true}

// windowsUnsafeComponent reports names Windows resolves to devices or rewrites
// (trailing dots/spaces), which would silently drop or alias extracted files.
func windowsUnsafeComponent(component string) bool {
	if component != strings.TrimRight(component, ". ") {
		return true
	}
	base, _, _ := strings.Cut(component, ".")
	base = strings.ToUpper(strings.TrimRight(base, " "))
	if windowsDeviceNames[base] {
		return true
	}
	if len(base) >= 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) {
		switch base[3:] {
		case "1", "2", "3", "4", "5", "6", "7", "8", "9", "¹", "²", "³":
			return true
		}
	}
	return false
}

func archiveOutputPath(root, name string) (string, error) {
	return archiveOutputPathFor(runtime.GOOS, root, name)
}

func archiveOutputPathFor(goos, root, name string) (string, error) {
	entryName := strings.TrimSuffix(name, "/")
	clean := path.Clean(entryName)
	if entryName == "" || strings.ContainsAny(name, "\\\x00:") || path.IsAbs(name) ||
		clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || clean != entryName {
		return "", fmt.Errorf("unsafe archive entry %q", name)
	}
	if goos == "windows" {
		for _, component := range strings.Split(clean, "/") {
			if windowsUnsafeComponent(component) {
				return "", fmt.Errorf("archive entry %q is not representable on Windows", name)
			}
		}
	}
	destination := filepath.Join(root, filepath.FromSlash(clean))
	relative, err := filepath.Rel(root, destination)
	if err != nil || relative == "." || relative == ".." || filepath.IsAbs(relative) ||
		strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("unsafe archive entry %q", name)
	}
	return destination, nil
}

// extractedMode normalizes archive modes like Git does: only the executable
// bit is meaningful. Archive-supplied owner permissions are never kept, so a
// hostile archive cannot create trees the cache owner cannot traverse or delete,
// and setuid/setgid/sticky and group/other write bits are never set.
func extractedMode(mode os.FileMode, directory bool) os.FileMode {
	if directory || mode.Perm()&0o111 != 0 {
		return 0o755
	}
	return 0o644
}

func applyExtractedMode(path string, mode os.FileMode, directory bool) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	return os.Chmod(path, extractedMode(mode, directory))
}

func extractZip(ctx context.Context, archivePath, root string) error {
	archive, err := zip.OpenReader(archivePath)
	if err != nil {
		return err
	}
	defer archive.Close()

	var directories []struct {
		path string
		mode os.FileMode
	}
	var expanded int64
	for _, item := range archive.File {
		if err := ctx.Err(); err != nil {
			return err
		}
		destination, err := archiveOutputPath(root, item.Name)
		if err != nil {
			return err
		}
		mode := item.Mode()
		if mode&os.ModeSymlink != 0 || (mode.Type() != 0 && !mode.IsDir()) {
			return fmt.Errorf("unsupported special archive entry %q", item.Name)
		}
		isDirectory := mode.IsDir() || strings.HasSuffix(item.Name, "/")
		if isDirectory {
			if err := os.MkdirAll(destination, 0o755); err != nil {
				return err
			}
			directories = append(directories, struct {
				path string
				mode os.FileMode
			}{destination, mode})
			continue
		}
		if item.UncompressedSize64 > uint64(maxArchiveSize-expanded) {
			return errors.New("archive exceeds extraction size limit")
		}
		if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
			return err
		}
		source, err := item.Open()
		if err != nil {
			return err
		}
		output, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			source.Close()
			return err
		}
		written, copyErr := io.Copy(output, io.LimitReader(source, maxArchiveSize-expanded+1))
		closeErr := errors.Join(source.Close(), output.Close())
		if err := errors.Join(copyErr, closeErr); err != nil {
			return err
		}
		expanded += written
		if expanded > maxArchiveSize {
			return errors.New("archive exceeds extraction size limit")
		}
		if err := applyExtractedMode(destination, mode, false); err != nil {
			return err
		}
	}
	for i := len(directories) - 1; i >= 0; i-- {
		if err := applyExtractedMode(directories[i].path, directories[i].mode, true); err != nil {
			return err
		}
	}
	return nil
}

func extractTarGz(ctx context.Context, archivePath, root string) error {
	file, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer file.Close()
	gzipReader, err := gzip.NewReader(file)
	if err != nil {
		return err
	}
	defer gzipReader.Close()

	reader := tar.NewReader(gzipReader)
	var directories []struct {
		path string
		mode os.FileMode
	}
	var expanded int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if header.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		destination, err := archiveOutputPath(root, header.Name)
		if err != nil {
			return err
		}
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(destination, 0o755); err != nil {
				return err
			}
			directories = append(directories, struct {
				path string
				mode os.FileMode
			}{destination, os.FileMode(header.Mode)})
		case tar.TypeReg, tar.TypeRegA:
			if header.Size < 0 || header.Size > maxArchiveSize-expanded {
				return errors.New("archive exceeds extraction size limit")
			}
			if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
				return err
			}
			output, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err != nil {
				return err
			}
			written, copyErr := io.CopyN(output, reader, header.Size)
			closeErr := output.Close()
			if err := errors.Join(copyErr, closeErr); err != nil {
				return err
			}
			expanded += written
			if err := applyExtractedMode(destination, os.FileMode(header.Mode), false); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported special archive entry %q (type %d)", header.Name, header.Typeflag)
		}
	}
	for i := len(directories) - 1; i >= 0; i-- {
		if err := applyExtractedMode(directories[i].path, directories[i].mode, true); err != nil {
			return err
		}
	}
	return nil
}

func (c *cache) unpackArchive(ctx context.Context, archiveEntry entry, archivePath string) (err error) {
	e := unpackedEntry(archiveEntry)
	destination, err := c.destination(e)
	if err != nil {
		return err
	}
	if err := safeDirectory(filepath.Dir(destination), true); err != nil {
		return err
	}
	if exists, err := c.unpackedPresent(e); err != nil {
		return err
	} else if exists {
		return nil
	}
	stage, err := os.MkdirTemp(filepath.Dir(destination), ".unpacked-*")
	if err != nil {
		return err
	}
	defer func() {
		if removeErr := os.RemoveAll(stage); removeErr != nil {
			err = errors.Join(err, removeErr)
		}
	}()
	if err := validateArchive(archivePath, archiveEntry.Format); err != nil {
		return fmt.Errorf("invalid archive for unpacking: %w", err)
	}
	switch archiveEntry.Format {
	case "zip":
		err = extractZip(ctx, archivePath, stage)
	case "tar.gz":
		err = extractTarGz(ctx, archivePath, stage)
	}
	if err != nil {
		return err
	}
	contents, err := os.ReadDir(stage)
	if err != nil {
		return err
	}
	if len(contents) != 1 || !contents[0].IsDir() {
		return fmt.Errorf("unpacked archive must contain exactly one enclosing directory, found %d entries", len(contents))
	}
	marker, err := json.Marshal(unpackedMarker{Version: 1, Repo: e.Repo, SHA: e.SHA})
	if err != nil {
		return err
	}
	markerPath := filepath.Join(stage, unpackedMarkerName)
	if err := os.WriteFile(markerPath, append(marker, '\n'), 0o444); err != nil {
		return err
	}
	if err := os.Chmod(stage, 0o755); err != nil {
		return err
	}
	if _, err := os.Lstat(destination); err == nil {
		return fmt.Errorf("unpacked cache destination appeared during extraction: %q", destination)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(stage, destination); err != nil {
		return err
	}
	return nil
}

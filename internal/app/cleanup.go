package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type candidate struct {
	path     string
	info     os.FileInfo
	size     int64
	entry    entry
	unpacked bool
}

func (c *cache) cleanup(ctx context.Context, g *github, repo string, majors, perMajor int, formats []string, pins []entry, dry bool, out, stderr io.Writer) error {
	all, err := g.resolve(ctx, repo, 0, 0, formats)
	if err != nil {
		return err
	}
	if err := c.checkHosts(append(all, pins...)); err != nil {
		return err
	}
	var tags []string
	for _, e := range all {
		tags = append(tags, e.Ref)
	}
	keepTags, err := selectTags(tags, majors, perMajor)
	if err != nil {
		return err
	}
	keepTag := map[string]bool{}
	currentTag := map[string]bool{}
	for _, e := range all {
		currentTag[e.Ref] = true
	}
	for _, t := range keepTags {
		keepTag[t] = true
	}
	known := map[string]bool{}
	keep := map[string]bool{}
	for _, e := range all {
		known[e.key()] = true
		unpacked := unpackedEntry(e)
		if keepTag[e.Ref] {
			keep[e.key()] = true
			keep[unpacked.key()] = true
		}
	}
	unpackedEntries := map[string]entry{}
	for _, e := range c.data.Entries {
		if e.Repo != repo {
			continue
		}
		if e.Unpacked {
			unpackedEntries[e.key()] = e
			if keepTag[e.Ref] || e.Pinned || e.Exact {
				keep[e.key()] = true
			}
			continue
		}
		if _, stable := parseVersion(e.Ref); stable && currentTag[e.Ref] {
			known[e.key()] = true
		}
		if e.Pinned || e.Exact {
			keep[e.key()] = true
			unpacked := unpackedEntry(e)
			keep[unpacked.key()] = true
		}
	}
	for _, e := range pins {
		if e.Repo == repo {
			keep[e.key()] = true
			keep[unpackedEntry(e).key()] = true
		}
	}
	dir, err := c.repositoryDirectory(repo, all[0].Name)
	if err != nil {
		return err
	}
	if err := safeDirectory(c.root, false); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintln(out, "removed=0 retained=0 unidentified=0 bytes=0")
			return nil
		}
		return err
	}
	if err := safeDirectory(dir, false); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintln(out, "removed=0 retained=0 unidentified=0 bytes=0")
			return nil
		}
		return err
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var planned []candidate
	retained, unidentified := 0, 0
	var bytes int64
	for _, f := range files {
		p := filepath.Join(dir, f.Name())
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if info.IsDir() && shaPattern.MatchString(f.Name()) {
			unpackedKey := (entry{Repo: repo, SHA: f.Name(), Unpacked: true}).key()
			e, managed := unpackedEntries[unpackedKey]
			if !managed {
				unidentified++
				fmt.Fprintf(stderr, "warning: preserving unidentified directory %q: no unpacked cache metadata\n", p)
				continue
			}
			present, err := c.present(e)
			if err != nil {
				unidentified++
				fmt.Fprintf(stderr, "warning: preserving unidentified directory %q: invalid unpacked cache tree: %v\n", p, err)
				continue
			}
			if !present {
				unidentified++
				fmt.Fprintf(stderr, "warning: preserving unidentified directory %q: disappeared during cleanup scan\n", p)
				continue
			}
			size, err := directorySize(ctx, p)
			if err != nil {
				unidentified++
				fmt.Fprintf(stderr, "warning: preserving unidentified directory %q: %v\n", p, err)
				continue
			}
			if keep[unpackedKey] {
				retained++
				continue
			}
			planned = append(planned, candidate{path: p, info: info, size: size, entry: e, unpacked: true})
			bytes += size
			fmt.Fprintf(out, "would remove %q bytes=%d\n", p, size)
			continue
		}
		format := ""
		for _, ext := range []string{"tar.gz", "zip"} {
			if strings.HasSuffix(f.Name(), "."+ext) {
				format = ext
				break
			}
		}
		sha := strings.TrimSuffix(f.Name(), "."+format)
		e := entry{Repo: repo, SHA: sha, Format: format}
		if info.Mode().IsRegular() && shaPattern.MatchString(sha) && format != "" && !slices.Contains(formats, format) {
			retained++
			continue
		}
		if !info.Mode().IsRegular() || !shaPattern.MatchString(sha) || format == "" || (!known[e.key()] && !keep[e.key()]) {
			unidentified++
			fmt.Fprintf(stderr, "warning: preserving unidentified file %q: no unambiguous regular version archive identity\n", p)
			continue
		}
		if keep[e.key()] {
			retained++
			continue
		}
		planned = append(planned, candidate{path: p, info: info, size: info.Size(), entry: e})
		bytes += info.Size()
		fmt.Fprintf(out, "would remove %q bytes=%d\n", p, info.Size())
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	removed := 0
	var errs []error
	if !dry {
		for _, item := range planned {
			if err := ctx.Err(); err != nil {
				errs = append(errs, err)
				break
			}
			if err := safeDirectory(dir, false); err != nil {
				errs = append(errs, err)
				break
			}
			if err := safeDirectory(c.root, false); err != nil {
				errs = append(errs, err)
				break
			}
			current, err := os.Lstat(item.path)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if !os.SameFile(item.info, current) || !current.ModTime().Equal(item.info.ModTime()) {
				errs = append(errs, fmt.Errorf("cleanup candidate changed: %q", item.path))
				continue
			}
			if item.unpacked {
				if err := safeDirectory(item.path, false); err != nil {
					errs = append(errs, fmt.Errorf("cleanup unpacked tree %q: %w", item.path, err))
					continue
				}
				present, err := c.present(item.entry)
				if err != nil {
					errs = append(errs, fmt.Errorf("cleanup unpacked tree %q is no longer valid: %w", item.path, err))
					continue
				}
				if !present {
					errs = append(errs, fmt.Errorf("cleanup unpacked tree %q is no longer valid", item.path))
					continue
				}
				size, err := directorySize(ctx, item.path)
				if err != nil {
					errs = append(errs, fmt.Errorf("cleanup unpacked tree %q changed: %w", item.path, err))
					continue
				}
				if size != item.size {
					errs = append(errs, fmt.Errorf("cleanup unpacked tree %q changed size from %d to %d", item.path, item.size, size))
					continue
				}
				err = os.RemoveAll(item.path)
				if err != nil {
					errs = append(errs, fmt.Errorf("remove unpacked tree %q: %w", item.path, err))
					continue
				}
			} else if !current.Mode().IsRegular() || current.Size() != item.info.Size() {
				errs = append(errs, fmt.Errorf("cleanup candidate changed: %q", item.path))
				continue
			} else if err := os.Remove(item.path); err != nil {
				errs = append(errs, fmt.Errorf("remove %q: %w", item.path, err))
				continue
			}
			removed++
			fmt.Fprintf(out, "removed %q\n", item.path)
			c.data.Entries = slices.DeleteFunc(c.data.Entries, func(e entry) bool {
				p, err := c.destination(e)
				return err == nil && p == item.path
			})
		}
		errs = append(errs, c.save())
	}
	fmt.Fprintf(out, "removed=%d planned=%d retained=%d unidentified=%d reclaimable-bytes=%d dry-run=%t\n",
		removed, len(planned), retained, unidentified, bytes, dry)
	return errors.Join(errs...)
}

func directorySize(ctx context.Context, root string) (int64, error) {
	var size int64
	err := filepath.WalkDir(root, func(path string, _ os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported entry %q", path)
		}
		if info.Mode().IsRegular() {
			size += info.Size()
		}
		return nil
	})
	return size, err
}

package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// absPath makes p absolute. Paths recorded by older versions of eget may be
// relative; they are resolved against the current directory.
func absPath(p string) string {
	if p == "" || p == "-" {
		return p
	}
	if a, err := filepath.Abs(p); err == nil {
		return a
	}
	return filepath.Clean(p)
}

// missingDirs returns the ancestor directories of path that do not exist yet,
// deepest first. These are the directories eget will create to write path.
func missingDirs(path string) []string {
	var dirs []string
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		if _, err := os.Lstat(dir); err == nil || !os.IsNotExist(err) {
			break
		}
		dirs = append(dirs, dir)
		if filepath.Dir(dir) == dir {
			break
		}
	}
	return dirs
}

// protectedPath reports whether p must never be deleted by --remove: the
// filesystem root, the home directory, the current directory and $EGET_BIN.
func protectedPath(p string) bool {
	if p == "" || filepath.Dir(p) == p {
		return true
	}
	protected := []string{os.Getenv("EGET_BIN")}
	if h, err := os.UserHomeDir(); err == nil {
		protected = append(protected, h)
	}
	if wd, err := os.Getwd(); err == nil {
		protected = append(protected, wd)
	}
	for _, q := range protected {
		if q != "" && absPath(q) == p {
			return true
		}
	}
	return false
}

// findInstalled looks up the tracked installation that target refers to. The
// target may be a repository (user/repo or URL), the original install target,
// the name of the installed tool, or the path or file name of an installed file.
func findInstalled(cfg *InstalledConfig, target string) (string, bool, error) {
	if _, ok := cfg.Installed[normalizeRepoName(target)]; ok {
		return normalizeRepoName(target), true, nil
	}

	isName := !strings.ContainsRune(target, '/') && !strings.ContainsRune(target, os.PathSeparator)
	abs := absPath(target)

	var matches []string
	for key, e := range cfg.Installed {
		match := e.Target == target || (isName && (e.Tool == target || filepath.Base(key) == target))
		for _, f := range e.ExtractedFiles {
			if absPath(f) == abs || (isName && (filepath.Base(f) == target || containsExecutable(absPath(f), target))) {
				match = true
			}
		}
		if match {
			matches = append(matches, key)
		}
	}
	sort.Strings(matches)

	switch len(matches) {
	case 0:
		return "", false, nil
	case 1:
		return matches[0], true, nil
	}
	return "", false, fmt.Errorf("%q matches several installed packages (%s); specify the repository", target, strings.Join(matches, ", "))
}

// containsExecutable reports whether dir is a directory containing an
// executable file called name, such as bin/nvim in an extracted bundle.
func containsExecutable(dir, name string) bool {
	if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
		return false
	}
	found := false
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || found {
			return filepath.SkipDir
		}
		if d.Name() == name && d.Type().IsRegular() {
			if fi, err := d.Info(); err == nil && (fi.Mode()&0111 != 0 || strings.HasSuffix(name, ".exe")) {
				found = true
				return filepath.SkipAll
			}
		}
		return nil
	})
	return found
}

// removeEntryFiles deletes every file and directory recorded for an
// installation, plus any directories eget created for it that are now empty.
// It returns the recorded files that could not be removed.
func removeEntryFiles(e InstalledEntry, dryRun bool, out io.Writer) []string {
	verb := "Removed"
	if dryRun {
		verb = "Would remove"
	}

	var failed []string
	for _, f := range e.ExtractedFiles {
		p := absPath(f)
		if protectedPath(p) {
			fmt.Fprintf(os.Stderr, "refusing to remove protected path `%s`\n", p)
			failed = append(failed, f)
			continue
		}
		// a temp file left behind by an interrupted write
		if !dryRun {
			os.Remove(p + ".eget-tmp")
		}

		fi, err := os.Lstat(p)
		if os.IsNotExist(err) {
			continue
		} else if err != nil {
			fmt.Fprintln(os.Stderr, err)
			failed = append(failed, f)
			continue
		}
		if !dryRun {
			if fi.IsDir() {
				err = os.RemoveAll(p)
			} else {
				err = os.Remove(p)
			}
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				failed = append(failed, f)
				continue
			}
		}
		fmt.Fprintf(out, "%s `%s`\n", verb, p)
	}

	// directories eget created, deepest first; only removed once empty
	dirs := make([]string, 0, len(e.CreatedDirs))
	for _, d := range e.CreatedDirs {
		dirs = append(dirs, absPath(d))
	}
	sort.Slice(dirs, func(i, j int) bool { return len(dirs[i]) > len(dirs[j]) })
	for _, d := range dirs {
		if protectedPath(d) {
			continue
		}
		if dryRun {
			fmt.Fprintf(out, "Would remove `%s` if empty\n", d)
		} else if err := os.Remove(d); err == nil {
			fmt.Fprintf(out, "%s `%s`\n", verb, d)
		}
	}
	return failed
}

// removeTarget implements --remove. Tracked installations have all of their
// files removed along with their tracking entry; untracked targets fall back
// to deleting target from $EGET_BIN (or the current directory).
func removeTarget(target string, dryRun bool, out io.Writer) error {
	if !dryRun {
		unlock, err := lockInstalled()
		if err != nil {
			return err
		}
		defer unlock()
	}
	cfg, err := loadInstalledConfig()
	if err != nil {
		return err
	}
	key, found, err := findInstalled(cfg, target)
	if err != nil {
		return err
	}

	if !found {
		p := filepath.Join(os.Getenv("EGET_BIN"), target)
		if dryRun {
			if _, err := os.Lstat(p); err != nil {
				return err
			}
			fmt.Fprintf(out, "Would remove `%s`\n", p)
			return nil
		}
		if err := os.Remove(p); err != nil {
			return err
		}
		fmt.Fprintf(out, "Removed `%s`\n", p)
		return nil
	}

	entry := cfg.Installed[key]
	failed := removeEntryFiles(entry, dryRun, out)
	if dryRun {
		fmt.Fprintf(out, "Would stop tracking `%s`\n", key)
		return nil
	}

	if len(failed) > 0 {
		// keep tracking what is left so the removal can be retried
		entry.ExtractedFiles = failed
		cfg.Installed[key] = entry
		if err := saveInstalledConfig(cfg); err != nil {
			return err
		}
		return errors.New("some files could not be removed; run --remove again to retry")
	}

	delete(cfg.Installed, key)
	if err := saveInstalledConfig(cfg); err != nil {
		return fmt.Errorf("failed to remove from installed tracking: %w", err)
	}
	fmt.Fprintf(out, "Stopped tracking `%s`\n", key)
	return nil
}

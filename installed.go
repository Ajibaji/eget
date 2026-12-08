package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/sahilm/fuzzy"
)

type InstalledEntry struct {
	Repo           string                 `toml:"repo"`
	Target         string                 `toml:"target"`
	InstalledAt    time.Time              `toml:"installed_at"`
	URL            string                 `toml:"url"`
	Asset          string                 `toml:"asset"`
	Tool           string                 `toml:"tool,omitempty"`
	ExtractedFiles []string               `toml:"extracted_files"`
	CreatedDirs    []string               `toml:"created_dirs,omitempty"`
	Options        map[string]interface{} `toml:"options"`
	Version        string                 `toml:"version,omitempty"`
	Tag            string                 `toml:"tag,omitempty"`
	ReleaseDate    time.Time              `toml:"release_date,omitempty"`
}

type InstalledConfig struct {
	Installed map[string]InstalledEntry `toml:"installed"`
}

type UpgradeCandidate struct {
	Repo  string
	Entry InstalledEntry
}

// getInstalledConfigPath returns the path to the installed packages config file
func getInstalledConfigPath() string {
	homePath, _ := os.UserHomeDir()

	// Use the same logic as existing config but for installed.toml
	configPath := filepath.Join(homePath, ".eget.installed.toml")

	// Check if it exists, if not try the XDG config directory
	if _, err := os.Stat(configPath); os.IsNotExist(err) {
		var configDir string
		switch runtime.GOOS {
		case "windows":
			configDir = os.Getenv("LOCALAPPDATA")
		default:
			configDir = os.Getenv("XDG_CONFIG_HOME")
		}
		if configDir == "" {
			configDir = filepath.Join(homePath, ".config")
		}
		xdgPath := filepath.Join(configDir, "eget", "installed.toml")
		return xdgPath
	}

	return configPath
}

// loadInstalledConfig loads the installed packages config from file
func loadInstalledConfig() (*InstalledConfig, error) {
	configPath := getInstalledConfigPath()

	var config InstalledConfig
	_, err := toml.DecodeFile(configPath, &config)
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("failed to load installed config: %w", err)
	}

	if config.Installed == nil {
		config.Installed = make(map[string]InstalledEntry)
	}

	return &config, nil
}

// saveInstalledConfig saves the installed packages config to file
func saveInstalledConfig(config *InstalledConfig) error {
	configPath := getInstalledConfigPath()

	// Create directory if it doesn't exist
	dir := filepath.Dir(configPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("failed to create config directory: %w", err)
	}

	// write a temp file and rename it into place, so concurrent readers never
	// see a partially written file
	file, err := os.CreateTemp(dir, ".installed-*.toml")
	if err != nil {
		return fmt.Errorf("failed to create config file: %w", err)
	}
	defer os.Remove(file.Name())

	if err := toml.NewEncoder(file).Encode(config); err != nil {
		file.Close()
		return fmt.Errorf("failed to encode config: %w", err)
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), configPath)
}

// updateInstalled loads the installed packages config, applies fn and saves
// the result, holding a lock so concurrent eget processes (e.g. parallel
// installs) don't overwrite each other's changes.
func updateInstalled(fn func(config *InstalledConfig) error) error {
	unlock, err := lockInstalled()
	if err != nil {
		return err
	}
	defer unlock()

	config, err := loadInstalledConfig()
	if err != nil {
		return err
	}
	if err := fn(config); err != nil {
		return err
	}
	return saveInstalledConfig(config)
}

// lockInstalled takes an exclusive lock on the installed packages config by
// creating a lock file next to it. A lock older than staleLock is assumed to
// have been left behind by a process that died, and is broken.
func lockInstalled() (unlock func(), err error) {
	const staleLock = 30 * time.Second
	path := getInstalledConfigPath() + ".lock"
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(time.Minute)
	for {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err == nil {
			f.Close()
			return func() { os.Remove(path) }, nil
		}
		if !os.IsExist(err) {
			return nil, err
		}
		if fi, err := os.Stat(path); err == nil && time.Since(fi.ModTime()) > staleLock {
			os.Remove(path)
			continue
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("timed out waiting for lock %s", path)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// normalizeRepoName converts various target formats to a consistent repo key
func normalizeRepoName(target string) string {
	// Handle GitHub URLs
	if strings.Contains(target, "github.com/") {
		// Extract user/repo from github.com/user/repo or full URLs
		parts := strings.Split(target, "github.com/")
		if len(parts) > 1 {
			path := parts[1]
			// Remove trailing slashes and .git
			path = strings.TrimSuffix(path, "/")
			path = strings.TrimSuffix(path, ".git")
			// Take only user/repo part
			if parts := strings.SplitN(path, "/", 3); len(parts) >= 2 {
				return parts[0] + "/" + strings.TrimSuffix(parts[1], ".git")
			}
			return path
		}
	}

	// For direct repo names like "user/repo"
	if strings.Count(target, "/") == 1 && !strings.Contains(target, "://") {
		return target
	}

	// For other URLs or local paths, use as-is but clean up
	return strings.TrimSuffix(target, "/")
}

// extractOptionsMap converts Flags struct to a map for TOML storage
func extractOptionsMap(opts Flags) map[string]interface{} {
	options := make(map[string]interface{})

	// Only store meaningful options that affect installation
	if opts.Tag != "" {
		options["tag"] = opts.Tag
	}
	if opts.System != "" {
		options["system"] = opts.System
	}
	if opts.Output != "" {
		options["output"] = opts.Output
	}
	if opts.ExtractFile != "" {
		options["extract_file"] = opts.ExtractFile
	}
	if opts.All {
		options["all"] = opts.All
	}
	if opts.Quiet {
		options["quiet"] = opts.Quiet
	}
	if opts.DLOnly {
		options["download_only"] = opts.DLOnly
	}
	if opts.UpgradeOnly {
		options["upgrade_only"] = opts.UpgradeOnly
	}
	if len(opts.Asset) > 0 {
		options["asset"] = opts.Asset
	}
	if opts.Hash {
		options["hash"] = opts.Hash
	}
	if opts.Verify != "" {
		options["verify"] = opts.Verify
	}
	if opts.DisableSSL {
		options["disable_ssl"] = opts.DisableSSL
	}

	return options
}

// parseReleaseURL extracts the repository and tag from a GitHub release
// asset URL such as https://github.com/user/repo/releases/download/TAG/asset.
func parseReleaseURL(url string) (repo, tag string, ok bool) {
	_, rest, found := strings.Cut(url, "github.com/")
	if !found {
		return "", "", false
	}
	parts := strings.Split(rest, "/")
	if len(parts) < 6 || parts[2] != "releases" || parts[3] != "download" {
		return "", "", false
	}
	return parts[0] + "/" + parts[1], parts[4], true
}

// getReleaseInfo returns the tag and release date of the release that url
// belongs to. The tag is taken from the URL even if the date can't be fetched.
func getReleaseInfo(repo, url string) (string, time.Time, error) {
	repoName, tag, ok := parseReleaseURL(url)
	if !ok {
		return "", time.Time{}, nil
	}

	resp, err := Get(fmt.Sprintf("https://api.github.com/repos/%s/releases/tags/%s", repoName, tag))
	if err != nil {
		return tag, time.Time{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return tag, time.Time{}, nil // Don't fail if we can't get release info
	}

	var release struct {
		TagName     string    `json:"tag_name"`
		PublishedAt time.Time `json:"published_at"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&release); err != nil {
		return tag, time.Time{}, err
	}
	// published_at, as used by GithubAssetFinder when checking for upgrades
	return release.TagName, release.PublishedAt, nil
}

// recordInstallation records a successful installation. Files and directories
// from a previous installation of the same package that are still on disk are
// kept, so --remove also cleans up anything left behind by older versions.
func recordInstallation(target, url, tool string, opts Flags, extractedFiles, createdDirs []string) error {
	repoKey := normalizeRepoName(target)

	// Try to get release information
	tag, releaseDate, _ := getReleaseInfo(repoKey, url)

	return updateInstalled(func(config *InstalledConfig) error {
		files := absPaths(extractedFiles)
		dirs := absPaths(createdDirs)
		if prev, ok := config.Installed[repoKey]; ok {
			files = mergeExisting(files, prev.ExtractedFiles, true)
			dirs = mergeExisting(dirs, prev.CreatedDirs, true)
		}

		config.Installed[repoKey] = InstalledEntry{
			Repo:           repoKey,
			Target:         target,
			InstalledAt:    time.Now(),
			URL:            url,
			Asset:          filepath.Base(url),
			Tool:           tool,
			ExtractedFiles: files,
			CreatedDirs:    dirs,
			Options:        extractOptionsMap(opts),
			Tag:            tag,
			ReleaseDate:    releaseDate,
		}
		return nil
	})
}

// absPaths returns the absolute form of each path, without duplicates.
func absPaths(paths []string) []string {
	return mergeExisting(nil, paths, false)
}

// mergeExisting appends to paths (already absolute) the paths in prev that are
// not yet present, making them absolute. With onlyExisting, paths from prev
// that are no longer on disk are dropped.
func mergeExisting(paths, prev []string, onlyExisting bool) []string {
	seen := make(map[string]bool, len(paths)+len(prev))
	out := make([]string, 0, len(paths)+len(prev))
	for _, p := range paths {
		seen[p] = true
		out = append(out, p)
	}
	for _, p := range prev {
		p = absPath(p)
		if seen[p] {
			continue
		}
		if onlyExisting {
			if _, err := os.Lstat(p); err != nil {
				continue
			}
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

// listInstalled displays all installed packages
func listInstalled() error {
	config, err := loadInstalledConfig()
	if err != nil {
		return err
	}

	if len(config.Installed) == 0 {
		fmt.Println("No packages installed.")
		return nil
	}

	fmt.Println("Installed packages:")
	fmt.Println()

	for _, entry := range config.Installed {
		fmt.Printf("%s\n", entry.Repo)
		fmt.Printf("  Target: %s\n", entry.Target)
		fmt.Printf("  Installed: %s\n", entry.InstalledAt.Format("2006-01-02 15:04:05"))
		if len(entry.ExtractedFiles) == 1 {
			fmt.Printf("  File: %s\n", entry.ExtractedFiles[0])
		} else {
			fmt.Printf("  Files: %s\n", strings.Join(entry.ExtractedFiles, ", "))
		}

		if len(entry.Options) > 0 {
			var opts []string
			for k, v := range entry.Options {
				opts = append(opts, fmt.Sprintf("%s=%v", k, v))
			}
			fmt.Printf("  Options: %s\n", strings.Join(opts, ", "))
		}
		fmt.Println()
	}

	return nil
}

// checkForUpgrade checks if a package has a newer version available
func checkForUpgrade(entry InstalledEntry) (bool, string, error) {
	if !strings.Contains(entry.Repo, "/") {
		return false, "", fmt.Errorf("non-GitHub repos not supported for upgrade checks")
	}

	latestTag, err := getLatestTag(entry.Repo)
	if err != nil {
		return false, "", err
	}
	if entry.Tag != "" {
		return latestTag != entry.Tag, latestTag, nil
	}

	// no recorded tag (older records): compare release dates instead
	finder := &GithubAssetFinder{
		Repo:    entry.Repo,
		Tag:     "latest",
		MinTime: entry.ReleaseDate,
	}
	if _, err := finder.Find(); err == ErrNoUpgrade {
		return false, latestTag, nil
	} else if err != nil {
		return false, "", err
	}
	return true, latestTag, nil
}

// getLatestTag gets the latest stable release tag for a repo
func getLatestTag(repo string) (string, error) {
	url := fmt.Sprintf("https://api.github.com/repos/%s/releases/latest", repo)
	resp, err := Get(url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GitHub API returned status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}

	var release struct {
		TagName    string `json:"tag_name"`
		Prerelease bool   `json:"prerelease"`
	}

	err = json.Unmarshal(body, &release)
	if err != nil {
		return "", err
	}

	if release.Prerelease {
		// If latest is a pre-release, we might need to find the latest stable
		// For simplicity, we'll accept it for now
	}

	return release.TagName, nil
}

// upgradeArgs returns the eget arguments that reinstall entry at newTag with
// the options it was installed with.
func upgradeArgs(entry InstalledEntry, newTag string) []string {
	// Extract options back to command line args
	args := []string{entry.Target}

	// Add stored options
	opts := entry.Options
	if tag, ok := opts["tag"].(string); ok && tag != "" {
		args = append(args, "--tag", newTag) // Use new tag instead of old
	} else {
		args = append(args, "--tag", newTag) // Force the new tag
	}

	if system, ok := opts["system"].(string); ok && system != "" {
		args = append(args, "--system", system)
	}

	if extractFile, ok := opts["extract_file"].(string); ok && extractFile != "" {
		args = append(args, "--file", extractFile)
	}

	if all, ok := opts["all"].(bool); ok && all {
		args = append(args, "--all")
	}

	if quiet, ok := opts["quiet"].(bool); ok && quiet {
		args = append(args, "--quiet")
	}

	// Handle asset filters - support both []interface{} (from memory) and []string (from TOML decode)
	if assetsRaw, ok := opts["asset"]; ok {
		switch assets := assetsRaw.(type) {
		case []interface{}:
			for _, asset := range assets {
				if assetStr, ok := asset.(string); ok {
					args = append(args, "--asset", assetStr)
				}
			}
		case []string:
			for _, assetStr := range assets {
				args = append(args, "--asset", assetStr)
			}
		}
	}

	if output, ok := opts["output"].(string); ok && output != "" {
		args = append(args, "--to", output)
	}

	if dlOnly, ok := opts["download_only"].(bool); ok && dlOnly {
		args = append(args, "--download-only")
	}

	if verify, ok := opts["verify"].(string); ok && verify != "" {
		args = append(args, "--verify-sha256", verify)
	}

	if disableSSL, ok := opts["disable_ssl"].(bool); ok && disableSSL {
		args = append(args, "--disable-ssl")
	}

	if hash, ok := opts["hash"].(bool); ok && hash {
		args = append(args, "--sha256")
	}

	if upgradeOnly, ok := opts["upgrade_only"].(bool); ok && upgradeOnly {
		args = append(args, "--upgrade-only")
	}

	return args
}

// updateInstalledRecord updates the installed record after successful upgrade
func updateInstalledRecord(repo, newTag string) error {
	return updateInstalled(func(config *InstalledConfig) error {
		entry, exists := config.Installed[repo]
		if !exists {
			return fmt.Errorf("package %s not found in installed records", repo)
		}
		entry.Tag = newTag
		entry.InstalledAt = time.Now()
		config.Installed[repo] = entry
		return nil
	})
}

// upgradeAllPackages checks all installed packages for newer releases and
// upgrades them, up to jobs packages at a time.
func upgradeAllPackages(dryRun, interactive bool, jobs int) error {
	config, err := loadInstalledConfig()
	if err != nil {
		return err
	}

	candidates := make([]UpgradeCandidate, 0, len(config.Installed))
	for repo, entry := range config.Installed {
		candidates = append(candidates, UpgradeCandidate{Repo: repo, Entry: entry})
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].Repo < candidates[j].Repo })

	// If interactive mode, let user select which packages to check
	if interactive && len(candidates) > 0 {
		candidates = selectPackagesInteractively(candidates)
	}
	if len(candidates) == 0 {
		fmt.Println("No packages to upgrade.")
		return nil
	}

	p := NewProgress(os.Stderr, false)
	p.Verbs = [3]string{"upgraded", "up to date", "failed"}
	if dryRun {
		p.Verbs[0] = "to upgrade"
	}
	tasks := make([]*Task, len(candidates))
	for i, c := range candidates {
		tasks[i] = p.Add(c.Repo)
	}

	p.Start()
	runPool(jobs, len(candidates), func(i int) {
		c, t := candidates[i], tasks[i]
		current := c.Entry.Tag
		if current == "" {
			current = "unknown"
		}

		t.Phase("checking")
		needsUpgrade, latestTag, err := checkForUpgrade(c.Entry)
		switch {
		case err != nil:
			t.Fail(err)
			return
		case !needsUpgrade:
			t.Skip("up to date (" + current + ")")
			return
		case dryRun:
			t.Done(current + " → " + latestTag)
			return
		}

		res, err := runChild(p, t, upgradeArgs(c.Entry, latestTag))
		if err != nil {
			return
		}
		if res.skipped {
			t.Skip(res.msg)
			return
		}
		if err := updateInstalledRecord(c.Repo, latestTag); err != nil {
			t.Note("upgrade succeeded but record update failed: " + err.Error())
		}
		t.Done(current + " → " + latestTag)
	})
	p.Stop()

	if n := p.Failed(); n > 0 {
		return fmt.Errorf("%d of %d packages failed to upgrade", n, len(candidates))
	}
	return nil
}

// Bubbletea model for interactive package selection
type packageSelectModel struct {
	candidates []UpgradeCandidate
	cursor     int
	selected   map[int]bool
	done       bool

	// fuzzy search related fields
	searchInput textinput.Model
	searching   bool
	filtered    []int
}

func (m *packageSelectModel) Init() tea.Cmd {
	// Initialize search input with placeholder
	m.searchInput = textinput.New()
	m.searchInput.Placeholder = "Search packages..."
	return nil
}

// findOrInitFiltered ensures a filtered list exists and resets cursor
func (m *packageSelectModel) findOrInitFiltered() {
	if m.filtered == nil {
		m.filtered = make([]int, len(m.candidates))
		for i := range m.candidates {
			m.filtered[i] = i
		}
	}
	m.cursor = 0
}

// applySearchFilter updates the filtered list based on searchInput value
func (m *packageSelectModel) applySearchFilter() {
	query := strings.TrimSpace(m.searchInput.Value())
	if query == "" {
		m.filtered = make([]int, len(m.candidates))
		for i := range m.candidates {
			m.filtered[i] = i
		}
		m.cursor = 0
		return
	}
	targets := make([]string, len(m.candidates))
	for i, c := range m.candidates {
		targets[i] = c.Repo
	}
	matches := fuzzy.Find(query, targets)
	m.filtered = make([]int, 0, len(matches))
	for _, mm := range matches {
		m.filtered = append(m.filtered, mm.Index)
	}
	if len(m.filtered) == 0 {
		m.cursor = 0
	} else if m.cursor >= len(m.filtered) {
		m.cursor = len(m.filtered) - 1
	}
}

func (m *packageSelectModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyMsg:
		// Enter search mode with '/'
		if !m.searching && msg.String() == "/" {
			m.findOrInitFiltered()
			m.searching = true
			m.searchInput.Focus()
			return m, nil
		}

		// When searching, check for navigation/exit keys FIRST (before routing to textinput)
		if m.searching {
			switch msg.String() {
			case "esc":
				// Cancel search mode and clear filter
				m.searching = false
				m.searchInput = textinput.New()
				m.searchInput.Placeholder = "Search packages..."
				m.filtered = nil
				m.cursor = 0
				return m, nil
			case "enter":
				// Leave search mode but keep current filter
				m.searching = false
				m.cursor = 0
				return m, nil
			case "up", "k":
				if m.cursor > 0 {
					m.cursor--
				}
				return m, nil
			case "down", "j":
				if m.cursor < len(m.filtered)-1 {
					m.cursor++
				}
				return m, nil
			case " ":
				// Toggle selection on current filtered item
				if len(m.filtered) > 0 {
					idx := m.filtered[m.cursor]
					if m.selected[idx] {
						delete(m.selected, idx)
					} else {
						m.selected[idx] = true
					}
				}
				return m, nil
			case "ctrl+c":
				m.done = true
				return m, tea.Quit
			}
			// For all other keys, route to textinput for typing
			newInput, cmd := m.searchInput.Update(msg)
			m.searchInput = newInput
			m.applySearchFilter()
			return m, cmd
		}

		// Normal navigation/selection (when not searching)
		switch msg.String() {
		case "ctrl+c", "q":
			m.done = true
			return m, tea.Quit
		case "esc":
			m.done = true
			return m, tea.Quit
		case "enter", " ":
			// Toggle selection
			if m.selected[m.cursor] {
				delete(m.selected, m.cursor)
			} else {
				m.selected[m.cursor] = true
			}
		case "up", "k":
			if m.cursor > 0 {
				m.cursor--
			}
		case "down", "j":
			if m.cursor < len(m.candidates)-1 {
				m.cursor++
			}
		case "a", "ctrl+a":
			// Select all
			for i := range m.candidates {
				m.selected[i] = true
			}
		case "n", "ctrl+n":
			// Select none
			m.selected = make(map[int]bool)
		case "ctrl+d":
			// Done
			m.done = true
			return m, tea.Quit
		}
	}
	return m, nil
}

func (m *packageSelectModel) View() string {
	if m.done {
		return ""
	}

	var b strings.Builder
	b.WriteString("Select packages to check for updates:\n\n")

	// Show search input when in search mode
	if m.searching {
		b.WriteString(m.searchInput.View())
		b.WriteString("\n")
	}

	// Determine which indices to display: filtered if in search, otherwise all
	var display []int
	if m.searching {
		display = m.filtered
	} else {
		display = make([]int, len(m.candidates))
		for i := range m.candidates {
			display[i] = i
		}
	}

	for i, candidateIndex := range display {
		candidate := m.candidates[candidateIndex]
		cursor := " "
		if m.cursor == i {
			cursor = ">"
		}

		checkbox := "[ ]"
		if m.selected[candidateIndex] {
			checkbox = "[✓]"
		}

		current := candidate.Entry.Tag
		if current == "" {
			current = "unknown"
		}

		b.WriteString(fmt.Sprintf("%s %s %s (current: %s)\n", cursor, checkbox, candidate.Repo, current))
	}

	b.WriteString("\n")
	if m.searching {
		b.WriteString("↑/↓: navigate items • space/enter: toggle • enter: keep filter • esc: clear filter\n")
	} else {
		b.WriteString("↑/↓ or j/k: navigate • /: search • space/enter: toggle • a: select all • n: select none\n")
		b.WriteString("ctrl+d: confirm • q/esc: quit\n")
	}

	return b.String()
}

// selectPackagesInteractively allows users to select which packages to upgrade using bubbletea
func selectPackagesInteractively(candidates []UpgradeCandidate) []UpgradeCandidate {
	if len(candidates) == 0 {
		return candidates
	}

	// Check if we're in an interactive terminal
	if !isInteractiveTerminal() {
		fmt.Fprintf(os.Stderr, "Warning: not running in interactive terminal, proceeding with all packages\n")
		return candidates
	}

	// Create and run the bubbletea program
	model := &packageSelectModel{
		candidates: candidates,
		selected:   make(map[int]bool),
		done:       false,
	}
	// Initialize internal state
	model.Init()
	model.findOrInitFiltered()
	model.applySearchFilter()

	p := tea.NewProgram(model)
	finalModel, err := p.Run()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: interactive selection failed (%v), proceeding with all packages\n", err)
		return candidates
	}

	m := finalModel.(*packageSelectModel)

	// Collect selected candidates
	selected := make([]UpgradeCandidate, 0, len(m.selected))
	for idx := range m.selected {
		selected = append(selected, candidates[idx])
	}

	return selected
}

// isInteractiveTerminal checks if we're running in an interactive terminal
func isInteractiveTerminal() bool {
	// Check if stdout is a terminal
	fileInfo, err := os.Stdout.Stat()
	if err != nil {
		return false
	}
	return (fileInfo.Mode() & os.ModeCharDevice) != 0
}

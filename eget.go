package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jessevdk/go-flags"
)

// onFatal, if set, runs before fatal prints its error, e.g. to clear the
// progress display.
var onFatal func()

// warnOut receives warnings; it is redirected while a progress display is
// drawn so that warnings do not garble it.
var warnOut io.Writer = os.Stderr

func fatal(a ...interface{}) {
	if onFatal != nil {
		onFatal()
	}
	fmt.Fprintln(os.Stderr, a...)
	os.Exit(1)
}

// IsUrl returns true if s is a valid URL.
func IsUrl(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Scheme != "" && u.Host != ""
}

var ghrgx = regexp.MustCompile(`^(https?://)?github\.com/[\w.-]+/[\w.-]+/?$`)

// IsGithubUrl returns true if s is a URL with github.com as the host.
func IsGithubUrl(s string) bool {
	return ghrgx.MatchString(s)
}

func IsLocalFile(s string) bool {
	fi, err := os.Stat(s)
	return err == nil && fi.Mode().IsRegular()
}

// replaceTagInURL replaces the tag in a GitHub release URL with a new tag
func replaceTagInURL(url, newTag string) string {
	parts := strings.Split(url, "/")
	if len(parts) < 8 || parts[2] != "github.com" {
		return url
	}
	if len(parts) >= 8 && parts[5] == "releases" && parts[6] == "download" {
		parts[7] = newTag
		return strings.Join(parts, "/")
	}
	return url
}

// IsDirectory returns true if the file at 'path' is a directory.
func IsDirectory(path string) bool {
	fileInfo, err := os.Stat(path)
	if err != nil {
		return false
	}
	return fileInfo.IsDir()
}

// searches for an asset thaat has the same name as the requested one but
// ending with .sha256 or .sha256sum
func checksumAsset(asset string, assets []string) string {
	for _, a := range assets {
		if a == asset+".sha256sum" || a == asset+".sha256" {
			return a
		}
	}
	return ""
}

// Determine the appropriate Finder to use. If opts.URL is provided, we use
// a DirectAssetFinder. Otherwise we use a GithubAssetFinder. When a Github
// repo is provided, we assume the repo name is the 'tool' name (for direct
// URLs, the tool name is unknown and remains empty).
func getFinder(project string, opts *Flags) (finder Finder, tool string) {
	if IsLocalFile(project) || (IsUrl(project) && !IsGithubUrl(project)) {
		project = substituteTemplateVars(project, opts.System)

		finder = &DirectAssetFinder{
			URL: project,
		}
		opts.System = "all"
	} else {
		if IsGithubUrl(project) {
			_, after, found := strings.Cut(project, "github.com/")
			if found {
				project = strings.TrimSuffix(strings.Trim(after, "/"), ".git")
			} else {
				fatal(fmt.Sprintf("invalid GitHub repo URL %s", project))
			}
		}

		repo := project
		if strings.Count(repo, "/") != 1 {
			fatal("invalid argument (must be of the form `user/repo`)")
		}
		parts := strings.Split(repo, "/")
		if parts[0] == "" || parts[1] == "" {
			fatal("invalid argument (must be of the form `user/repo`)")
		}
		tool = parts[1]

		if opts.Source {
			tag := "master"
			if opts.Tag != "" {
				tag = opts.Tag
			}
			finder = &GithubSourceFinder{
				Repo: repo,
				Tag:  tag,
				Tool: tool,
			}
		} else {
			tag := "latest"
			if opts.Tag != "" {
				tag = fmt.Sprintf("tags/%s", opts.Tag)
			}

			var mint time.Time
			if opts.UpgradeOnly {
				mint = bintime(tool, opts.Binary)
			}

			finder = &GithubAssetFinder{
				Repo:       repo,
				Tag:        tag,
				Prerelease: opts.Prerelease,
				MinTime:    mint,
			}
		}
	}
	return finder, tool
}

func getVerifier(sumAsset string, opts *Flags) (verifier Verifier, err error) {
	if opts.Verify != "" {
		verifier, err = NewSha256Verifier(opts.Verify)
	} else if sumAsset != "" {
		verifier = &Sha256AssetVerifier{
			AssetURL: sumAsset,
		}
	} else if opts.Hash {
		verifier = &Sha256Printer{}
	} else {
		verifier = &NoVerifier{}
	}
	return verifier, err
}

// Determine the appropriate detector. If the --system is 'all', we use an
// AllDetector, which will just return all assets. Otherwise we use the
// --system pair provided by the user, or the runtime.GOOS/runtime.GOARCH
// pair by default (the host system OS/Arch pair).
func getDetector(opts *Flags) (detector Detector, err error) {
	var system Detector
	if opts.System == "all" {
		system = &AllDetector{}
	} else if opts.System != "" {
		split := strings.Split(opts.System, "/")
		if len(split) < 2 {
			fatal("system descriptor must be os/arch")
		}
		system, err = NewSystemDetector(split[0], split[1])
	} else {
		system, err = NewSystemDetector(runtime.GOOS, runtime.GOARCH)
	}

	if len(opts.Asset) >= 1 {
		detectors := make([]Detector, len(opts.Asset))
		for i, a := range opts.Asset {
			anti := strings.HasPrefix(a, "^")
			if anti {
				a = a[1:]
			}
			detectors[i] = &SingleAssetDetector{
				Asset: a,
				Anti:  anti,
			}
		}
		detector = &DetectorChain{
			detectors: detectors,
			system:    system,
		}
	} else {
		detector = system
	}
	return detector, err
}

// assetName returns the file name of a URL or local path, without any ?query.
func assetName(s string) string {
	if u, err := url.Parse(s); err == nil && u.Scheme != "" && u.Host != "" {
		return path.Base(u.Path)
	}
	return filepath.Base(s)
}

// Determine which extractor to use. If --download-only is provided, we
// just "extract" the downloaded archive to itself. Otherwise we try to
// extract the literal file provided by --file, or by default we just
// extract a binary with the tool name that was possibly auto-detected
// above.
func getExtractor(asset, tool string, opts *Flags) (Extractor, error) {
	name := assetName(asset)
	if opts.DLOnly {
		return &SingleFileExtractor{Name: name, Rename: name, Decompress: nodecomp}, nil
	}
	if opts.ExtractFile != "" {
		gc, err := NewGlobChooser(opts.ExtractFile)
		if err != nil {
			return nil, err
		}
		return NewExtractor(name, tool, gc), nil
	}
	return NewExtractor(name, tool, &BinaryChooser{Tool: tool}), nil
}

// Write an extracted file to disk with a new name.
func writeFile(data []byte, rename string, mode fs.FileMode) error {
	if rename[0] == '-' {
		// if the output is '-', just print it to stdout
		_, err := os.Stdout.Write(data)
		return err
	}

	// make parent directories if necessary
	os.MkdirAll(filepath.Dir(rename), 0755)

	// write to a temp file and rename it over the target, so a failed write
	// never destroys the existing file (and a running binary can be replaced)
	tmp := rename + ".eget-tmp"
	os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, rename)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

// tildePath abbreviates the home directory in p to ~ for display.
func tildePath(p string) string {
	h, err := os.UserHomeDir()
	if err != nil || h == "" {
		return p
	}
	if p == h {
		return "~"
	}
	if strings.HasPrefix(p, h+string(os.PathSeparator)) {
		return "~" + p[len(h):]
	}
	return p
}

// ui is the progress display of a standalone install (nil in child mode).
var ui *Progress

// userSelect asks the user to pick one of choices and returns its 1-based
// index. In child mode the question is forwarded to the parent eget.
func userSelect(prompt string, choices []string) int {
	if childMode() {
		(&childReporter{w: os.Stderr}).emit(event{E: "select", V: prompt, Choices: choices})
		line, err := stdinReader.ReadString('\n')
		choice, aerr := strconv.Atoi(strings.TrimSpace(line))
		if (line == "" && err != nil) || aerr != nil || choice <= 0 || choice > len(choices) {
			fatal("error reading selection")
		}
		return choice
	}

	if ui != nil {
		ui.Pause()
		defer ui.Resume()
	}
	fmt.Fprintf(os.Stderr, "%s\n", prompt)
	choice, err := askChoice(os.Stderr, stdinReader, choices)
	if err != nil {
		fatal(err)
	}
	return choice
}

// shared so a second prompt in the same run sees input the first one buffered
var stdinReader = bufio.NewReader(os.Stdin)

func bintime(bin string, to string) (t time.Time) {
	file := ""
	dir := "."
	if ebin := os.Getenv("EGET_BIN"); ebin != "" {
		dir = ebin
	}

	if to != "" && IsDirectory(to) {
		// direct directory
		dir = to
	} else if to != "" && !strings.ContainsRune(to, os.PathSeparator) {
		// path joined possible with eget bin
		bin = to
	} else if to != "" {
		// direct path
		file = to
	}

	if file == "" {
		file = filepath.Join(dir, bin)
	}
	fi, err := os.Stat(file)
	if err != nil {
		return
	}
	return fi.ModTime()
}

// downloadConfigRepositories installs every repository in the config file,
// up to jobs at a time, each in a child eget process.
func downloadConfigRepositories(config *Config, jobs int) error {
	names := make([]string, 0, len(config.Repositories))
	for name := range config.Repositories {
		names = append(names, name)
	}
	sort.Strings(names)

	p := NewProgress(os.Stderr, opts.Quiet)
	p.Verbs = [3]string{"installed", "up to date", "failed"}
	tasks := make([]*Task, len(names))
	for i, name := range names {
		tasks[i] = p.Add(name)
	}
	p.Start()
	runPool(jobs, len(names), func(i int) {
		// the child gets our flags too; the env var stops it from running -D again
		res, err := runChild(p, tasks[i], append(os.Args[1:], names[i]), "EGET_DOWNLOAD_ALL_CHILD=1")
		if err == nil {
			res.finish(tasks[i])
		}
	})
	p.Stop()

	if n := p.Failed(); n > 0 {
		return fmt.Errorf("%d of %d repositories failed", n, len(names))
	}
	return nil
}

var opts Flags

func main() {
	var cli CliFlags

	flagparser := flags.NewParser(&cli, flags.PassDoubleDash|flags.PrintErrors)
	flagparser.Usage = "[OPTIONS] TARGET"
	args, err := flagparser.Parse()

	if err != nil {
		os.Exit(1)
	}

	if cli.Version {
		fmt.Println("eget version", Version)
		os.Exit(0)
	}

	if cli.Help {
		flagparser.WriteHelp(os.Stdout)
		os.Exit(0)
	}

	config, err := InitializeConfig()
	if err != nil {
		fatal(err)
	}

	err = SetGlobalOptionsFromConfig(config, &opts, cli)
	if err != nil {
		fatal(err)
	}

	if cli.Rate {
		rdat, err := GetRateLimit()
		if err != nil {
			fatal(err)
		}
		fmt.Println(rdat)
		os.Exit(0)
	}

	if cli.ListInstalled {
		err := listInstalled()
		if err != nil {
			fatal(err)
		}
		os.Exit(0)
	}

	if cli.UpgradeAll {
		if err := upgradeAllPackages(cli.DryRun, cli.Interactive, opts.Jobs); err != nil {
			fatal(err)
		}
		os.Exit(0)
	}

	target := ""

	if len(args) > 0 {
		target = args[0]
	}

	err = SetProjectOptionsFromConfig(config, &opts, cli, target)
	if err != nil {
		fatal(err)
	}

	if cli.DownloadAll && os.Getenv("EGET_DOWNLOAD_ALL_CHILD") == "" {
		err = downloadConfigRepositories(config, opts.Jobs)

		if err != nil {
			fatal(err)
		}

		os.Exit(0)
	}

	if len(args) <= 0 {
		fmt.Println("no target given")
		flagparser.WriteHelp(os.Stdout)
		os.Exit(0)
	}

	if opts.DisableSSL {
		fmt.Fprintln(os.Stderr, "warning: SSL verification is disabled")
	}

	if opts.Remove {
		if err := removeTarget(target, cli.DryRun, os.Stdout); err != nil {
			fatal(err)
		}
		os.Exit(0)
	}

	// Progress goes to the parent eget in child mode, or to a display of our
	// own. Informational output (output) and warnings (warnOut) are printed
	// above the display; --quiet discards informational output.
	var rep reporter
	var output io.Writer = io.Discard
	if childMode() {
		rep = &childReporter{w: os.Stderr}
	} else {
		ui = NewProgress(os.Stderr, opts.Quiet)
		rep = ui.Add(target)
		ui.Start()
		onFatal = ui.Abort
		warnOut = ui.LogWriter()
		if !opts.Quiet {
			output = warnOut
		}
	}
	finish := func() {
		if ui != nil {
			ui.Stop()
		}
	}

	rep.Phase("resolving")
	finder, tool := getFinder(target, &opts)
	assets, err := finder.Find()
	if err != nil {
		if errors.Is(err, ErrNoUpgrade) {
			rep.Skip(err.Error())
			finish()
			os.Exit(0)
		}
		fatal(err)
	}

	detector, err := getDetector(&opts)
	if err != nil {
		fatal(err)
	}

	// get the url and candidates from the detector
	url, candidates, err := detector.Detect(assets)
	if len(candidates) != 0 && err != nil {
		// if multiple candidates are returned, the user must select manually which one to download
		choices := make([]string, len(candidates))
		for i := range candidates {
			choices[i] = path.Base(candidates[i])
		}
		// Try to use previous selection as fallback
		choice := 0
		repoKey := normalizeRepoName(target)
		if config, loadErr := loadInstalledConfig(); loadErr == nil {
			if entry, exists := config.Installed[repoKey]; exists {
				previousAsset := entry.Asset
				for i, cand := range candidates {
					if path.Base(cand) == previousAsset {
						choice = i + 1
						fmt.Fprintf(warnOut, "\033[33mUsing previous selection '%s' as fallback\033[0m\n", choices[i])
						break
					}
				}
			}
		}
		if choice == 0 {
			choice = userSelect(fmt.Sprintf("%v: please select manually", err), choices)
		}
		url = candidates[choice-1]
	} else if len(candidates) == 0 && err != nil {
		// Try fallback to previous asset
		config, loadErr := loadInstalledConfig()
		if loadErr == nil {
			repoKey := normalizeRepoName(target)
			if entry, exists := config.Installed[repoKey]; exists && entry.URL != "" {
				currentTag := opts.Tag
				if currentTag == "" {
					currentTag = "latest"
				}
				fallbackURL := replaceTagInURL(entry.URL, currentTag)
				url = fallbackURL
				fmt.Fprintf(warnOut, "\033[33mWarning: no assets matched current filters, using fallback asset '%s' from previous installation\033[0m\n", path.Base(fallbackURL))
				err = nil
			} else {
				fatal(err)
			}
		} else {
			fatal(err)
		}
	} else if err != nil {
		fatal(err)
	}

	// print the URL
	fmt.Fprintf(output, "%s\n", url)

	rep.Phase("downloading")
	buf := &bytes.Buffer{}
	err = Download(url, buf, rep)
	if err != nil {
		fatal(fmt.Sprintf("%s (URL: %s)", err, url))
	}

	body := buf.Bytes()

	rep.Phase("verifying")
	sumAsset := checksumAsset(url, assets)
	verifier, err := getVerifier(sumAsset, &opts)
	if err != nil {
		fatal(err)
	}
	err = verifier.Verify(body)
	if err != nil {
		fatal(err)
	} else if opts.Verify == "" && sumAsset != "" {
		fmt.Fprintf(output, "Checksum verified with %s\n", path.Base(sumAsset))
	} else if opts.Verify != "" {
		fmt.Fprintf(output, "Checksum verified\n")
	}

	extractor, err := getExtractor(url, tool, &opts)
	if err != nil {
		fatal(err)
	}

	// get extraction candidates
	rep.Phase("extracting")
	bin, bins, err := extractor.Extract(body, opts.All)
	if len(bins) != 0 && err != nil && !opts.All {
		// if there are multiple candidates, have the user select manually
		choices := make([]string, len(bins)+1)
		for i := range bins {
			choices[i] = bins[i].String()
		}
		choices[len(bins)] = "all"
		choice := userSelect(fmt.Sprintf("%v: please select manually", err), choices)
		if choice == len(bins)+1 {
			opts.All = true
		} else {
			bin = bins[choice-1]
		}
	} else if err != nil && len(bins) == 0 {
		fatal(err)
	}
	if len(bins) == 0 {
		bins = []ExtractedFile{bin}
	}

	extractedFiles := make([]string, 0, len(bins))
	var createdDirs, notes []string

	extract := func(bin ExtractedFile) string {
		mode := bin.Mode()

		// write the extracted file to a file on disk, in the --to directory if
		// requested
		out := filepath.Base(bin.Name)
		if opts.Output == "-" {
			out = "-"
		} else if opts.Output != "" && IsDirectory(opts.Output) {
			out = filepath.Join(opts.Output, out)
		} else if opts.Output != "" && (opts.All || os.IsPathSeparator(opts.Output[len(opts.Output)-1])) {
			// --all, or a path ending in a separator, means a directory
			// record the --to directory itself (and its parents) if eget creates it
			createdDirs = append(createdDirs, missingDirs(filepath.Join(absPath(opts.Output), "x"))...)
			os.MkdirAll(opts.Output, 0755)
			out = filepath.Join(opts.Output, out)
		} else {
			if opts.Output != "" {
				out = opts.Output
			}
			// only use $EGET_BIN if all of the following are true
			// 1. $EGET_BIN is non-empty
			// 2. --to is not a path (not a path if no path separator is found)
			// 3. The extracted file is executable
			if os.Getenv("EGET_BIN") != "" && !strings.ContainsRune(out, os.PathSeparator) && mode&0111 != 0 && !bin.Dir {
				out = filepath.Join(os.Getenv("EGET_BIN"), out)
			}
		}

		if out != "-" {
			createdDirs = append(createdDirs, missingDirs(absPath(out))...)
		}
		err = bin.Extract(out)
		if err != nil {
			fatal(err)
		}

		if out != "-" {
			notes = append(notes, fmt.Sprintf("%s → %s", bin.ArchiveName, out))
		}
		return out
	}

	if opts.All {
		for _, bin := range bins {
			outPath := extract(bin)
			if outPath != "-" { // Don't track stdout output
				extractedFiles = append(extractedFiles, outPath)
			}
		}
	} else {
		outPath := extract(bin)
		if outPath != "-" { // Don't track stdout output
			extractedFiles = append(extractedFiles, outPath)
		}
	}

	// Record successful installation
	if !opts.DLOnly && len(extractedFiles) > 0 {
		err = recordInstallation(target, url, tool, opts, extractedFiles, createdDirs)
		if err != nil {
			// Log warning but don't fail the installation
			fmt.Fprintf(warnOut, "Warning: failed to record installation: %v\n", err)
		}
	}

	switch {
	case len(extractedFiles) == 1:
		rep.Done("→ " + tildePath(extractedFiles[0]))
	case len(extractedFiles) > 1:
		for _, n := range notes {
			rep.Note(n)
		}
		rep.Done(fmt.Sprintf("%d files extracted", len(extractedFiles)))
	default:
		rep.Done("written to stdout")
	}
	finish()
}

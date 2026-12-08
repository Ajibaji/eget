package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/zyedidia/eget/home"
)

type ConfigGlobal struct {
	All          bool   `toml:"all"`
	DownloadOnly bool   `toml:"download_only"`
	File         string `toml:"file"`
	GithubToken  string `toml:"github_token"`
	Quiet        bool   `toml:"quiet"`
	ShowHash     bool   `toml:"show_hash"`
	Source       bool   `toml:"download_source"`
	System       string `toml:"system"`
	Target       string `toml:"target"`
	UpgradeOnly  bool   `toml:"upgrade_only"`
	Jobs         int    `toml:"jobs"`
}

type ConfigRepository struct {
	All          bool     `toml:"all"`
	AssetFilters []string `toml:"asset_filters"`
	DownloadOnly bool     `toml:"download_only"`
	File         string   `toml:"file"`
	Quiet        bool     `toml:"quiet"`
	ShowHash     bool     `toml:"show_hash"`
	Source       bool     `toml:"download_source"`
	System       string   `toml:"system"`
	Tag          string   `toml:"tag"`
	Target       string   `toml:"target"`
	UpgradeOnly  bool     `toml:"upgrade_only"`
	Verify       string   `toml:"verify_sha256"`
	DisableSSL   bool     `toml:"disable_ssl"`
	Binary       string   `toml:"binary"`
}

type Config struct {
	Meta struct {
		MetaData *toml.MetaData
	}
	Global       ConfigGlobal `toml:"global"`
	Repositories map[string]ConfigRepository
}

func LoadConfigurationFile(path string) (Config, error) {
	var conf Config
	meta, err := toml.DecodeFile(path, &conf)

	if err != nil {
		return conf, err
	}

	meta, err = toml.DecodeFile(path, &conf.Repositories)

	conf.Meta.MetaData = &meta

	return conf, err
}

func GetOSConfigPath(homePath string) string {
	configDir := os.Getenv("XDG_CONFIG_HOME")
	fallback := ".config"
	if runtime.GOOS == "windows" {
		configDir = os.Getenv("LOCALAPPDATA")
		fallback = "LocalAppData"
	}
	if configDir == "" {
		configDir = filepath.Join(homePath, fallback)
	}
	return filepath.Join(configDir, "eget", "eget.toml")
}

func InitializeConfig() (*Config, error) {
	homePath, _ := os.UserHomeDir()
	first := filepath.Join(homePath, ".eget.toml")
	if p, ok := os.LookupEnv("EGET_CONFIG"); ok {
		first = p
	}

	// the first config file that exists wins
	var config Config
	found := false
	for _, p := range []string{first, "eget.toml", GetOSConfigPath(homePath)} {
		c, err := LoadConfigurationFile(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		config, found = c, true
		break
	}
	if !found {
		return &Config{Repositories: map[string]ConfigRepository{}}, nil
	}

	delete(config.Repositories, "global")

	// the global target is always a directory, even before it exists
	if t := config.Global.Target; t != "" && !os.IsPathSeparator(t[len(t)-1]) {
		config.Global.Target = t + string(filepath.Separator)
	}

	// set default repository values
	for name, repo := range config.Repositories {

		if !config.Meta.MetaData.IsDefined(name, "all") {
			repo.All = config.Global.All
		}

		if !config.Meta.MetaData.IsDefined(name, "asset_filters") {
			repo.AssetFilters = []string{}
		}

		if !config.Meta.MetaData.IsDefined(name, "download_only") {
			repo.DownloadOnly = config.Global.DownloadOnly
		}

		if !config.Meta.MetaData.IsDefined(name, "quiet") {
			repo.Quiet = config.Global.Quiet
		}

		if !config.Meta.MetaData.IsDefined(name, "show_hash") {
			repo.ShowHash = config.Global.ShowHash
		}

		if !config.Meta.MetaData.IsDefined(name, "target") && config.Global.Target != "" {
			repo.Target = config.Global.Target
		}

		if !config.Meta.MetaData.IsDefined(name, "upgrade_only") {
			repo.UpgradeOnly = config.Global.UpgradeOnly
		}

		if !config.Meta.MetaData.IsDefined(name, "download_source") {
			repo.Source = config.Global.Source
		}

		if !config.Meta.MetaData.IsDefined(name, "system") {
			repo.System = config.Global.System
		}

		if !config.Meta.MetaData.IsDefined(name, "file") {
			repo.File = config.Global.File
		}

		config.Repositories[name] = repo
	}

	return &config, nil
}

func update[T any](config T, cli *T) T {
	if cli == nil {
		return config
	}
	return *cli
}

// substituteTemplateVars replaces {{.OS}} and {{.Arch}} in asset filter strings
// with the actual OS and architecture values based on the system parameter.
func substituteTemplateVars(filter string, system string) string {
	goos := runtime.GOOS
	goarch := runtime.GOARCH

	// If system is specified, parse it to extract OS and Arch
	if system != "" && system != "all" {
		parts := strings.Split(system, "/")
		if len(parts) >= 2 {
			goos = parts[0]
			goarch = parts[1]
		}
	}

	result := strings.ReplaceAll(filter, "{{.OS}}", goos)
	result = strings.ReplaceAll(result, "{{.Arch}}", goarch)
	return result
}

// Move the loaded configuration file global options into the opts variable
func SetGlobalOptionsFromConfig(config *Config, opts *Flags, cli CliFlags) error {
	if config.Global.GithubToken != "" && os.Getenv("EGET_GITHUB_TOKEN") == "" {
		os.Setenv("EGET_GITHUB_TOKEN", config.Global.GithubToken)
	}

	opts.Tag = update("", cli.Tag)
	opts.Prerelease = update(false, cli.Prerelease)
	opts.Source = update(config.Global.Source, cli.Source)
	targ := update(config.Global.Target, cli.Output)
	expanded, err := home.Expand(targ)
	if err != nil {
		return err
	}
	opts.Output = expanded
	opts.System = update(config.Global.System, cli.System)
	opts.ExtractFile = update(config.Global.File, cli.ExtractFile)
	opts.All = update(config.Global.All, cli.All)
	opts.Quiet = update(config.Global.Quiet, cli.Quiet)
	opts.DLOnly = update(config.Global.DownloadOnly, cli.DLOnly)
	opts.UpgradeOnly = update(config.Global.UpgradeOnly, cli.UpgradeOnly)
	opts.Asset = update([]string{}, cli.Asset)
	opts.Hash = update(config.Global.ShowHash, cli.Hash)
	opts.Verify = update("", cli.Verify)
	opts.Remove = update(false, cli.Remove)
	opts.DisableSSL = update(false, cli.DisableSSL)
	opts.Jobs = update(config.Global.Jobs, cli.Jobs)
	if opts.Jobs <= 0 {
		opts.Jobs = 4
	}
	bin, err := home.Expand(update("", cli.Binary))
	if err != nil {
		return err
	}
	opts.Binary = bin
	if opts.Binary == "" {
		opts.Binary = opts.Output
	}
	return nil
}

// Move the loaded configuration file project options into the opts variable
func SetProjectOptionsFromConfig(config *Config, opts *Flags, cli CliFlags, projectName string) error {
	repo, ok := config.Repositories[projectName]
	if !ok {
		return nil
	}
	opts.All = update(repo.All, cli.All)
	opts.DLOnly = update(repo.DownloadOnly, cli.DLOnly)
	opts.ExtractFile = update(repo.File, cli.ExtractFile)
	opts.Hash = update(repo.ShowHash, cli.Hash)
	targ, err := home.Expand(update(repo.Target, cli.Output))
	if err != nil {
		return err
	}
	opts.Output = targ
	opts.Quiet = update(repo.Quiet, cli.Quiet)
	opts.Source = update(repo.Source, cli.Source)
	opts.System = update(repo.System, cli.System)
	opts.Tag = update(repo.Tag, cli.Tag)
	opts.UpgradeOnly = update(repo.UpgradeOnly, cli.UpgradeOnly)
	opts.Verify = update(repo.Verify, cli.Verify)
	opts.DisableSSL = update(repo.DisableSSL, cli.DisableSSL)
	bin, err := home.Expand(update(repo.Binary, cli.Binary))
	if err != nil {
		return err
	}
	opts.Binary = bin
	if opts.Binary == "" {
		opts.Binary = opts.Output
	}

	if cli.Asset == nil && len(repo.AssetFilters) > 0 {
		// only config asset_filters get {{.OS}}/{{.Arch}} substitution
		opts.Asset = make([]string, len(repo.AssetFilters))
		for i, filter := range repo.AssetFilters {
			opts.Asset[i] = substituteTemplateVars(filter, opts.System)
		}
	} else {
		opts.Asset = update(repo.AssetFilters, cli.Asset)
	}
	return nil
}
